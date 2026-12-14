package enroll

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestRevokePreservesOtherAgentsAndExplainsUnmanagedRegistryEntries(t *testing.T) {
	approver, requester, _, _, _, _ := newTestEnrollerPair(t, func() time.Time {
		return time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	})
	reg := approver.router.RawConfig["registry"].(map[string]any)
	agents := reg["agents"].(map[string]any)
	agents["manual"] = map[string]any{"may_send": []string{"ACK"}}
	agents["second"] = map[string]any{"may_send": "*", "kind": "person"}
	reg["roles"] = map[string]any{"review": []string{"manual", "second"}}
	reg["approvers"] = []string{"owner", "second"}

	for _, tc := range []struct{ name, code string }{
		{"malformed agent", "bad_agent"},
		{"owner", "self_revoke"},
		{"missing", "unknown_agent"},
		{"second", "is_approver"},
	} {
		if value, err := approver.Revoke(tc.name); value != nil || !buserr.HasCode(err, tc.code) {
			t.Fatalf("expected %s, got %v", tc.code, err)
		}
	}
	if _, err := requester.Revoke("manual"); !buserr.HasCode(err, "not_approver") {
		t.Fatalf("non-approver revocation returned %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(approver.registryPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(approver.registryPath, []byte(`{"agents":{"second":{"kind":"person"}},"roles":{"review":["manual","second"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	result, err := approver.Revoke("manual")
	if err != nil {
		t.Fatal(err)
	}
	remediation := result["notes"].([]string)
	if len(remediation) != 1 || len(result["adapters"].(map[string]any)) != 1 {
		t.Fatalf("missing guidance for unmanaged entry: %v", result)
	}
	if _, present := agents["manual"]; present || agents["second"] == nil {
		t.Fatal("revocation removed a different agent or kept the targeted entry")
	}
	data, err := os.ReadFile(approver.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	var saved struct {
		Roles map[string][]string `json:"roles"`
	}
	if err := json.Unmarshal(data, &saved); err != nil || !slices.Equal(saved.Roles["review"], []string{"second"}) {
		t.Fatalf("unrelated role membership did not survive: %+v, %v", saved, err)
	}
}
