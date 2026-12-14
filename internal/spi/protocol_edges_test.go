package spi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
)

func TestSemverUsesSemverPrecedenceAndContractEpochs(t *testing.T) {
	for _, pair := range [][2]string{
		{"0.1.1", "1.0.0"},
		{"1.1.1", "1.2.0"},
		{"1.1.1", "1.1.2"},
		{"1.1.1-dev", "1.1.1"},
		{"1.1.1-alpha", "1.1.1-alpha.1"},
		{"1.1.1-alpha.2", "1.1.1-alpha.11"},
		{"1.1.1-8", "1.1.1-alpha"},
		{"1.1.1-alpha", "1.1.1-beta"},
	} {
		low, lowOK := ParseSemver(pair[0])
		high, highOK := ParseSemver(pair[1])
		if !lowOK || !highOK || CompareSemver(low, high) != -1 || CompareSemver(high, low) != 1 {
			t.Fatalf("invalid precedence for %q", pair)
		}
	}
	production, _ := ParseSemver(" 1.1.1+build ")
	bare, _ := ParseSemver("1.1.1")
	pre, _ := ParseSemver("1.1.1-a.1")
	if CompareSemver(bare, production) != 0 || CompareSemver(pre, pre) != 0 {
		t.Fatal("metadata or identical prerelease affects precedence")
	}
	if _, valid := ParseSemver(strings.Repeat("9", 32) + ".1.0"); valid {
		t.Fatal("overflowed version was accepted")
	}

	for _, test := range []struct {
		version, constraint string
		want                bool
	}{
		{"1.2.3", "~1.2.0", true}, {"1.3.0", "~1.2.0", false}, {"1.1.0", "~1.2.0", false},
		{"0.0.3", "^0.0.3", true}, {"0.0.4", "^0.0.3", false},
		{"1.2.3", "1.2.3", true}, {"1.2.3", "=1.2.4", false},
		{"1.2.3", ">1.2.2 <=1.2.3", true}, {"1.2.3", ">1.2.3", false},
		{"1.2.3", "<=1.2.2", false}, {"1.2.3", ">=1.2.4", false},
		{"1.2.3-alpha.2", ">=1.2.3-alpha.1 <1.2.3", true},
		{"1.2.3-alpha.2", ">=1.2.2 <1.2.3", false},
		{"1.2.3-alpha.2", ">=1.2.2-alpha.1", false},
		{"1.2.3", "invalid || X", true}, {"1.2.3", " || bogus", false},
		{"bad-version", ">=1.2.3", false}, {"1.2.3", "", true},
	} {
		if got := SatisfiesRange(test.version, test.constraint); got != test.want {
			t.Errorf("SatisfiesRange(%q, %q) = %v, want %v", test.version, test.constraint, got, test.want)
		}
	}
	for id, want := range map[string]string{"bare": "1.0.0", "feature@0.4": "0.4.0", "feature@4": "4.0.0"} {
		if got := DefaultContractVersion(id); got != want {
			t.Errorf("default for %s = %s, want %s", id, got, want)
		}
	}
	if MatchesContractEpoch("feature", bare) || MatchesContractEpoch("feature@0.bad", bare) ||
		MatchesContractEpoch("feature@bad", bare) || !MatchesContractEpoch("feature@1", bare) {
		t.Fatal("invalid contract epoch resolution")
	}
}

type stdioFailureWriter struct{ err error }

func (w stdioFailureWriter) Write(_ []byte) (int, error) { return 0, w.err }

func TestServeStdioKeepsNDJSONRequestsIndependent(t *testing.T) {
	server := NewProviderServer(ContractAgentMessaging, ContractAgentMessagingVersion, "stdio-fixture")
	request := `{"spi":"0.2","id":"request","op":"spi.ping","params":{}}`
	var output bytes.Buffer
	if err := server.ServeStdio(t.Context(), strings.NewReader(" \r\n{malformed}\n"+request+"\n"), &output); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(&output)
	var malformed, successful RawWireResponse
	if err := decoder.Decode(&malformed); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&successful); err != nil {
		t.Fatal(err)
	}
	if malformed.ID != "parse-error" || malformed.OK || malformed.Error == nil || malformed.Error.Code != ErrInvalidRequest ||
		successful.ID != "request" || !successful.OK || string(successful.Result) != `{"pong":true}` {
		t.Fatalf("incorrect independent responses: %+v, %+v", malformed, successful)
	}
	if err := decoder.Decode(&successful); !errors.Is(err, io.EOF) {
		t.Fatalf("blank line produced an extra response: %v", err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := server.ServeStdio(cancelled, strings.NewReader(request), io.Discard); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled processing returned %v", err)
	}
	if err := server.ServeStdio(t.Context(), strings.NewReader(request), stdioFailureWriter{err: io.ErrClosedPipe}); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("output transport error was swallowed: %v", err)
	}
}
