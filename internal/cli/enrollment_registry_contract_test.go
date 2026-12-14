package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestCLIEnrollmentRevokeOnlyChangesSelectedRegistry(t *testing.T) {
	f := enrollmentCLI(t)
	target := filepath.Join(f.Root, "chosen-registry.json")
	unrelated := filepath.Join(f.Root, "registry.json")
	const initial = `{
	  "agents":{"departing":{"kind":"agent"},"remaining":{"kind":"agent"},"second-approver":{"kind":"person"}},
	  "roles":{"worker":["departing","remaining"],"operator":["second-approver"]}
	}`
	profileFixture(t, target, initial)
	profileFixture(t, unrelated, initial)
	owner := adminJSON[cliThreadIdentity](t, f, "identity", "ensure")
	config := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],"registry_file":%q,
	  "registry":{"approvers":["reviewer",%q,"second-approver"]}}`, f.Root, target, owner.Address)
	profileFixture(t, f.Env["AGENT_BUS_CONFIG"], config)

	status := adminJSON[json.RawMessage](t, f, "enroll", "pending")
	if len(status) == 0 || strings.Contains(string(status), "chosen-registry") {
		t.Fatalf("pending status exposed internal registry data: %s", status)
	}
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "enroll", "revoke", "second-approver", "--json")
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "is_approver") {
		t.Fatalf("revoke of another approver should require a registry policy change: %d %q %q", code, stdout, stderr)
	}
	assertProfileContents(t, target, initial)

	type revokeReceipt struct {
		Agent    string                     `json:"agent"`
		Adapters map[string]json.RawMessage `json:"adapters"`
		Notes    []string                   `json:"notes"`
	}
	receipt := adminJSON[revokeReceipt](t, f, "enroll", "revoke", "departing")
	if receipt.Agent != "departing" || receipt.Adapters["local"] == nil {
		t.Fatalf("revocation did not identify its local adapter: %+v", receipt)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	var updated struct {
		Agents map[string]json.RawMessage `json:"agents"`
		Roles  map[string][]string        `json:"roles"`
	}
	if err := json.Unmarshal(data, &updated); err != nil || updated.Agents["departing"] != nil ||
		updated.Agents["remaining"] == nil || updated.Agents["second-approver"] == nil ||
		!slices.Equal(updated.Roles["worker"], []string{"remaining"}) ||
		!slices.Equal(updated.Roles["operator"], []string{"second-approver"}) {
		t.Fatalf("revoke changed other agents or roles: %+v (%v)", updated, err)
	}
	assertProfileContents(t, f.Env["AGENT_BUS_CONFIG"], config)
	assertProfileContents(t, unrelated, initial)
	remainingSource := adminJSON[revokeReceipt](t, f, "enroll", "revoke", "departing")
	if !strings.Contains(strings.Join(remainingSource.Notes, " "), "another config file") {
		t.Fatalf("revocation did not report the separately defined entry: %+v", remainingSource)
	}
	assertProfileContents(t, target, string(data))
	assertProfileContents(t, unrelated, initial)
	code, stdout, stderr = runCLITest(t, f.Root, f.Env, "", "enroll", "revoke", "absent-agent", "--json")
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "unknown_agent") {
		t.Fatalf("revocation accepted an absent agent: %d %q %q", code, stdout, stderr)
	}
}

func TestCLIEnrollmentRefusesRegistryThatAliasesConfig(t *testing.T) {
	f := enrollmentCLI(t)
	path := f.Env["AGENT_BUS_CONFIG"]
	doc := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],"registry_file":%q}`, f.Root, path)
	profileFixture(t, path, doc)
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "enroll", "key", "--json")
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "registry must be separate from the configuration") {
		t.Fatalf("enrollment accepted a registry that aliases its config: %d %q %q", code, stdout, stderr)
	}
	assertProfileContents(t, path, doc)
}
