package enroll

import (
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestKeychainCompatibilityAndBackendFailureClassification(t *testing.T) {
	multiline := "fixture\nsecond line\t\n"
	legacy := hex.EncodeToString([]byte(multiline))
	for _, tc := range []struct {
		raw, want string
		ok        bool
	}{
		{legacy, multiline, true},
		{"123", "", false},
		{"ff0a", "", false},
		{"aabb", "", false},
		{hex.EncodeToString([]byte("plain")), "", false},
		{hex.EncodeToString([]byte("line\n\x00")), "", false},
	} {
		if text, ok := DecodeLegacyHex(tc.raw); text != tc.want || ok != tc.ok {
			t.Fatalf("legacy decoding did not distinguish valid older values: accepted=%t", ok)
		}
	}
	if !NeedsMarker(legacy) || !NeedsMarker(B64Marker+"fixture") || NeedsMarker("fixture-plain") {
		t.Fatal("printable and legacy keychain values collide")
	}

	fail := errors.New("fixture helper could not start")
	next := CommandResult{}
	var calls []string
	var stdin string
	k := NewKeychainStore("fixture account", func(args []string, input string) CommandResult {
		calls = slices.Clone(args)
		stdin = input
		return next
	})
	if !strings.HasPrefix(k.Account, "encoded:") || strings.Contains(k.Account, " ") {
		t.Fatal("unsupported account label was passed through to the helper")
	}
	const key = "fixture/value"
	for _, tc := range []struct {
		response CommandResult
		expected bool
		fail     bool
	}{
		{CommandResult{Status: 44}, false, false},
		{CommandResult{Status: 1}, false, true},
		{CommandResult{Status: -1, Err: fail}, false, true},
		{CommandResult{Stdout: legacy + "\r\n"}, true, false},
	} {
		next = tc.response
		value, found, err := k.Get(key)
		if found != tc.expected || (err != nil) != tc.fail || found && value != multiline {
			t.Fatalf("incorrect fixture retrieval: found=%v err=%v", found, err)
		}
	}
	for _, status := range []int{0, 44, 1} {
		next = CommandResult{Status: status}
		err := k.Delete(key)
		if status == 1 && !buserr.HasCode(err, "store_failed") || status != 1 && err != nil {
			t.Fatalf("deletion exit %d returned %v", status, err)
		}
		if len(calls) == 0 || calls[0] != "delete-generic-password" || stdin != "" {
			t.Fatal("delete exposed a value to the helper")
		}
	}
	if err := k.Delete("invalid key"); !buserr.HasCode(err, "bad_key") {
		t.Fatalf("invalid service name: %v", err)
	}
	next = CommandResult{Status: 0}
	if health := k.Health(); health["ok"] != true {
		t.Fatalf("healthy fixture helper marked unavailable: %v", health)
	}
	next = CommandResult{Err: fail}
	if health := k.Health(); health["ok"] != false || health["code"] != "store_failed" {
		t.Fatalf("helper spawn failure not surfaced: %v", health)
	}
	if err := k.Set(key, multiline); !buserr.HasCode(err, "store_failed") {
		t.Fatalf("failed helper write was reported as success: %v", err)
	}
	if len(calls) != 1 || calls[0] != "-i" || strings.Contains(strings.Join(calls, " "), multiline) {
		t.Fatal("private write payload was sent as command-line arguments")
	}
}
