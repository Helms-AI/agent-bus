package protocol

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestSignedActivationMustMatchChainDigestAndRuntimeCapabilities(t *testing.T) {
	builtin := BuiltinProtocol()
	genesis, err := BuiltinGenesis(builtin)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	digest, err := builtin.Digest()
	if err != nil {
		t.Fatal(err)
	}
	makeActivation := func() map[string]any {
		return map[string]any{
			"v": 1, "namespace": "fixture", "sequence": 1, "previous": genesis.Revision, "action": "publish",
			"digest": digest, "bundle": builtin.CanonicalMap(), "fences": []string{"peer"},
		}
	}
	rowFor := func(act map[string]any) map[string]any {
		t.Helper()
		sig, err := crypto.SignDomain(ActivationSignDomain, act, private, "base64", true)
		if err != nil {
			t.Fatal(err)
		}
		return map[string]any{"activation": act, "signature": sig}
	}
	for _, tc := range []struct {
		name, code string
		edit       func(map[string]any)
		attach     bool
	}{
		{"wrong namespace", "protocol_invalid", func(act map[string]any) { act["namespace"] = "different" }, false},
		{"sequence discontinuity", "protocol_rewind", func(act map[string]any) { act["sequence"] = 3 }, false},
		{"noninteger sequence", "protocol_rewind", func(act map[string]any) { act["sequence"] = "one" }, false},
		{"different previous", "protocol_rewind", func(act map[string]any) { act["previous"] = "different" }, false},
		{"missing previous", "protocol_rewind", func(act map[string]any) { delete(act, "previous") }, false},
		{"wrong digest", "protocol_invalid", func(act map[string]any) { act["digest"] = "different" }, false},
		{"invalid bundle", "invalid_protocol", func(act map[string]any) { act["bundle"] = "bad value" }, true},
		{"unsupported capability", "unsupported_protocol", func(act map[string]any) {
			bundle := builtin.Clone()
			bundle.Capabilities = append(bundle.Capabilities, "fixture-unsupported")
			act["bundle"] = bundle.CanonicalMap()
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			act := makeActivation()
			tc.edit(act)
			row := rowFor(act)
			got, err := VerifyActivationRow(row, genesis, public, nil, "fixture")
			if got != nil || !buserr.HasCode(err, tc.code) {
				t.Fatalf("VerifyActivationRow = %+v, %v, want %s", got, err, tc.code)
			}
			if tc.attach {
				typed, _ := buserr.AsBusError(err)
				details, ok := typed.Details.(map[string]any)
				want, hashErr := Hash(row)
				if !ok || hashErr != nil || details["revision"] != want || details["sequence"] != 1 {
					t.Fatalf("validation lost revision correlation: %+v, %v", details, hashErr)
				}
			}
		})
	}
	act := makeActivation()
	row := rowFor(act)
	validated, err := VerifyActivationRow(row, genesis, public, nil)
	if err != nil || validated.Previous == nil || *validated.Previous != genesis.Revision ||
		validated.Actor != nil || validated.At != nil || len(validated.Fences) != 1 {
		t.Fatalf("verified activation did not preserve optional fields: %+v, %v", validated, err)
	}
	if _, err := VerifyActivationRow(row, genesis, nil, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("verification without key returned %v", err)
	}
	// A namespace also binds to the previous signed row when no namespace is passed externally.
	previous := *genesis
	previous.Namespace = "different"
	if _, err := VerifyActivationRow(row, &previous, public, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("previous namespace was ignored: %v", err)
	}
	act["actor"] = "changed after signing"
	if _, err := VerifyActivationRow(row, genesis, public, nil); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("modified signed row was accepted: %v", err)
	}
}
