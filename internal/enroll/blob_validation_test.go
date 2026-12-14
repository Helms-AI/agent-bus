package enroll

import (
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestEnrollmentRequestRejectsMalformedFieldsBeforeReview(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"id", false},
		{"id", "unusable id"},
		{"agent", nil},
		{"agent", "unusable agent"},
		{"public_key", 1},
		{"public_key", "abcdef"},
		{"public_key", strings.Repeat("z", 64)},
		{"fingerprint", 1},
		{"fingerprint", strings.Repeat("a", 201)},
		{"to", nil},
		{"to", "bad recipient"},
		{"adapters", "nats"},
		{"adapters", make([]string, 17)},
		{"adapters", []bool{true}},
		{"adapters", []string{"mixed case"}},
		{"at", 0},
		{"at", "unparseable"},
		{strings.Repeat("unknown", 8), true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			request := map[string]any{
				"id": "fixture", "agent": "worker", "public_key": strings.Repeat("a", 64),
				"fingerprint": "fixture words", "to": "operator", "adapters": []string{"nats"}, "at": "2026-06-01",
			}
			request[tc.field] = tc.value
			encoded, err := EncodeBlob("request", request)
			if err != nil {
				t.Fatal(err)
			}
			if decoded, err := DecodeRequest(encoded); decoded != nil || !buserr.HasCode(err, "blob_malformed") {
				t.Fatalf("request with invalid %s reached a reviewable state: %v", tc.field, err)
			}
		})
	}
}

func TestEnrollmentGrantRejectsMalformedEnvelopeBeforeInstall(t *testing.T) {
	for _, tc := range []struct {
		field string
		value any
	}{
		{"v", "2"},
		{"v", 2.5},
		{"v", 1},
		{"h", nil},
		{"h", strings.Repeat("x", 2049)},
		{"epk", 5},
		{"epk", strings.Repeat("x", 64)},
		{"epk", "a1"},
		{"nonce", false},
		{"nonce", "a1"},
		{"ct", nil},
		{"ct", "a"},
		{"ct", strings.Repeat("ab", maxCTHex/2+1)},
		{"tag", 1},
		{"tag", "a1"},
		{"sig", false},
		{"sig", "a1"},
		{"unknown", true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			// The fields are syntactic placeholders. No test here grants authority
			// or proceeds to the signature checks exercised by enrollment tests.
			grant := map[string]any{
				"v": BlobVersion, "h": "fixture header", "epk": strings.Repeat("a", 64),
				"nonce": strings.Repeat("a", 24), "ct": "aabb", "tag": strings.Repeat("a", 32),
				"sig": strings.Repeat("a", 128),
			}
			grant[tc.field] = tc.value
			encoded, err := EncodeBlob("grant", grant)
			if err != nil {
				t.Fatal(err)
			}
			if decoded, err := DecodeGrant(encoded); decoded != nil || !buserr.HasCode(err, "blob_malformed") {
				t.Fatalf("grant with invalid %s passed structural validation: %v", tc.field, err)
			}
		})
	}
	for _, tc := range []struct {
		input string
		code  string
	}{
		{"", "blob_none"},
		{strings.Repeat("x", MaxInputBytes+1), "blob_too_large"},
		{"agent-bus-enroll-request/1 {}", "blob_version"},
		{"agent-bus-enroll-request/2 incomplete", "blob_malformed"},
		{"agent-bus-enroll-request/2 {null}", "blob_malformed"},
	} {
		if _, err := DecodeRequest(tc.input); !buserr.HasCode(err, tc.code) {
			t.Fatalf("invalid pasted request returned %v, want %s", err, tc.code)
		}
	}
}
