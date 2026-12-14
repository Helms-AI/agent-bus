package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

func TestCLISPIRegistryLifecycleUsesSelectedRegistry(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	f.Env["HARNESS_SPI_HOME"] = filepath.Join(f.Root, "spi-test")
	const unrelated = "neighbor"
	desc := spi.BuildContextProviderDescriptor(spi.DescriptorOptions{Command: "/bin/false"})
	desc.ID = unrelated
	unrelatedPath, err := spi.RegisterProvider(desc, f.Env)
	if err != nil {
		t.Fatal(err)
	}

	reg := adminJSON[spi.Registration](t, f, "spi", "register")
	if !reg.OK || len(reg.Files) != 4 {
		t.Fatalf("default registration result = %+v", reg)
	}
	for _, file := range reg.Files {
		if !strings.HasPrefix(file, f.Env["HARNESS_SPI_HOME"]+string(os.PathSeparator)) {
			t.Fatalf("provider file escaped the selected SPI home: %s", file)
		}
	}
	custom := adminJSON[spi.Registration](t, f, "spi", "register", "--command", "/bin/false", "--arg", "fixture", "--arg", "arg two")
	if !custom.OK || !slices.Equal(reg.Files, custom.Files) {
		t.Fatalf("explicit registration should replace only the defaults: %+v", custom)
	}
	var execFileFound bool
	for _, file := range custom.Files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var descriptor spi.ProviderDescriptor
		if err := json.Unmarshal(raw, &descriptor); err != nil {
			t.Fatal(err)
		}
		if descriptor.Contract == spi.ContractContextProvider {
			execFileFound = true
			if descriptor.Exec == nil || descriptor.Exec.Command != "/bin/false" ||
				!slices.Equal(descriptor.Exec.Args, []string{"fixture", "arg two"}) {
				t.Fatalf("explicit launch args were altered: %+v", descriptor.Exec)
			}
		}
	}
	if !execFileFound {
		t.Fatal("expected an explicit context provider descriptor")
	}
	status := adminJSON[spi.RegistryStatus](t, f, "spi", "status")
	if status.SPIHome != f.Env["HARNESS_SPI_HOME"] || len(status.Contracts[spi.ContractContextProvider].Candidates) < 2 {
		t.Fatalf("inspection missed registered peers: %+v", status)
	}
	removed := adminJSON[spi.Removal](t, f, "spi", "unregister")
	if !removed.OK || len(removed.Removed) != len(reg.Files) {
		t.Fatalf("unregister result = %+v", removed)
	}
	for _, file := range reg.Files {
		if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unregister left a default descriptor: %s (%v)", file, err)
		}
	}
	if _, err := os.Stat(unrelatedPath); err != nil {
		t.Fatalf("unregister modified unrelated descriptor: %v", err)
	}
}

func TestCLISPIExecContinuesAfterMalformedFrame(t *testing.T) {
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	const request = `{"spi":"0.2","contract":"agent-messaging@1","id":"good","op":"status","params":{}}`
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "\n{\n"+request+"\n", "spi", "exec")
	if code != ExitOK || stderr != "" {
		t.Fatalf("framing failure broke the process: exit=%d stderr=%q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("unexpected response count: %d", len(lines))
	}
	var parsed spi.RawWireResponse
	if err := json.Unmarshal([]byte(lines[0]), &parsed); err != nil || parsed.ID != "parse-error" || parsed.OK ||
		parsed.Error == nil || parsed.Error.Code != spi.ErrInvalidRequest {
		t.Fatalf("invalid parse error envelope: %s", lines[0])
	}
	var status spi.WireResponse[spi.MessagingStatusResult]
	if err := json.Unmarshal([]byte(lines[1]), &status); err != nil || !status.OK || status.ID != "good" || !status.Result.Connected || status.Result.Transport != "exec" {
		t.Fatalf("valid request after parse error failed: %s", lines[1])
	}

	const limit = 4 * 1024 * 1024
	code, stdout, stderr = runCLITest(t, f.Root, f.Env, strings.Repeat("x", limit+1)+"\n", "spi", "exec")
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "token too long") {
		t.Fatalf("oversized frame was not rejected: exit=%d stderr=%q", code, stderr)
	}
}
