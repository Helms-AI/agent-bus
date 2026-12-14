package bus

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestADEProviderRegistryRemoval(t *testing.T) {
	root := t.TempDir()
	registry := filepath.Join(root, "registry")
	t.Setenv("HOME", root)
	t.Setenv("HARNESS_SPI_HOME", registry)
	t.Setenv("HARNESS_SPI_NO_REGISTER", "1")
	if files, err := RegisterDefaultSPIProviders(nil, "", nil, ""); err != nil || len(files) > 0 {
		t.Fatal("process opt-out ignored", files, err)
	}
	if _, err := os.Stat(registry); !os.IsNotExist(err) {
		t.Fatal("unexpected registry after opt-out", err)
	}
	env := map[string]string{"HOME": root, "HARNESS_SPI_HOME": registry}
	files, err := RegisterDefaultSPIProviders(env, "fixture", []string{"spi", "exec"}, "fixture")
	if err != nil || len(files) != 4 {
		t.Fatal(files, err)
	}
	other := filepath.Join(filepath.Dir(files[0]), "other.json")
	if err := os.WriteFile(other, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := UnregisterDefaultSPIProviders(env)
	want := []string{spi.ContractAgentMessaging + "/agent-bus", spi.ContractContextProvider + "/agent-bus", spi.ContractPolicyGuard + "/agent-bus-guard", spi.ContractDLPSanitizer + "/agent-bus-dlp"}
	if err != nil || !got.OK || !slices.Equal(got.Removed, want) {
		t.Fatal(got, err)
	}
	for _, p := range files {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatal("descriptor remains", p, err)
		}
	}
	if got, err := UnregisterDefaultSPIProviders(env); err != nil || !got.OK || len(got.Removed) != 0 {
		t.Fatal("repeat removal should be a no-op", got, err)
	}
	if err := os.Mkdir(files[0], 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(files[0], "child"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := UnregisterDefaultSPIProviders(env); err == nil || got.OK {
		t.Fatal("invalid descriptor path removal should fail", got, err)
	}
	if raw, err := os.ReadFile(other); err != nil || string(raw) != "{}" {
		t.Fatal("unrelated provider modified", err)
	}
}

func TestADEProviderRootFindingPaths(t *testing.T) {
	obj, present, err := parsePayloadJSONObject(json.RawMessage(fmt.Sprintf(`{"privateKey":"sample",%q:"  ",%q:"[redacted]","note":"ok"}`, "private_key", "credentials")))
	if err != nil || !present {
		t.Fatal("invalid fixture", err)
	}
	scan := scanPayloadValue(nil, "", obj)
	value, changed, findings := redactPayloadValue("", obj, "[masked]", nil)
	if !changed {
		t.Fatal("expected a change")
	}
	for _, group := range [][]spi.DLPFinding{scan, findings} {
		if len(group) != 1 || group[0].Path == nil || *group[0].Path != "privateKey" {
			t.Fatalf("unexpected root path %+v", group)
		}
	}
	data, marshalErr := json.Marshal(value)
	if marshalErr != nil || string(data) != fmt.Sprintf(`{%q:"[redacted]","note":"ok","privateKey":"[masked]",%q:"  "}`, "credentials", "private_key") {
		t.Fatal("unexpected redacted payload", marshalErr)
	}
	if obj["privateKey"] != "sample" {
		t.Fatal("input mutated")
	}
}
