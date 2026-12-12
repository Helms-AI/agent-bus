package spi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Stand in for policy stages while exercising real descriptor resolution,
// permission gates, response validation and pipeline error handling.
type scannerFixture struct {
	responses map[string]RawWireResponse
	called    []string
}

func (f *scannerFixture) Kind() string                    { return "exec" }
func (f *scannerFixture) RequiresStrictPermissions() bool { return true }
func (f *scannerFixture) Invoke(_ context.Context, in TransportInvokeInput) RawWireResponse {
	f.called = append(f.called, in.Descriptor.ID)
	return f.responses[in.Descriptor.ID]
}

type dlpFixture struct {
	env      map[string]string
	driver   *scannerFixture
	consumer *PolicyGuardConsumer
}

func newDLPFixture(t *testing.T) dlpFixture {
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir()}
	driver := &scannerFixture{responses: make(map[string]RawWireResponse)}
	c := NewContainer(ContainerOptions{Env: env, WorkspaceRoot: t.TempDir()})
	c.UseTransport(driver)
	return dlpFixture{env: env, driver: driver, consumer: NewPolicyGuardConsumer(c)}
}

func (f dlpFixture) stage(t *testing.T, id string, response RawWireResponse) {
	t.Helper()
	desc := BuildDLPSanitizerDescriptor(DescriptorOptions{Command: "external-scanner"})
	desc.ID = id
	if _, err := RegisterProvider(desc, f.env); err != nil {
		t.Fatal(err)
	}
	f.driver.responses[id] = response
}

func (f dlpFixture) bind(t *testing.T, b ContractBinding) {
	t.Helper()
	if err := WriteJSONAtomic(BindingsPath(f.env), BindingsFile{
		SPIVersion: SPIVersion, Contracts: map[string]ContractBinding{ContractDLPSanitizer: b},
	}); err != nil {
		t.Fatal(err)
	}
}

func (f dlpFixture) expect(t *testing.T, rule string) {
	t.Helper()
	msg := MessageFields{Subject: "Review", Body: "Can you check that this is ready?"}
	if got := f.consumer.MatchMessage(t.Context(), msg); got != rule {
		t.Fatalf("got verdict %q, want %q", got, rule)
	}
}

func TestBuiltinDLPPrecedesProvidersAndOnlySkipsItself(t *testing.T) {
	f := newDLPFixture(t)
	f.expect(t, "")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	local := BuildDLPSanitizerDescriptor(DescriptorOptions{Command: exe, Args: []string{"spi", "exec"}})
	if _, err := RegisterProvider(local, f.env); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "")
	if len(f.driver.called) != 0 {
		t.Fatal("started own executable after running the local scan")
	}
	f.stage(t, local.ID, RawWireResponse{Error: &WireError{Code: ErrUnavailable}})
	for _, msg := range []MessageFields{
		{Body: "Authorization: Bearer " + strings.Repeat("a", 23)},
		{Refs: []string{"https://example.org", "https://user" + ":example@example.org"}},
	} {
		if rule := f.consumer.MatchMessage(t.Context(), msg); rule == "" {
			t.Fatal("built-in check failed")
		}
		if len(f.driver.called) != 0 {
			t.Fatal("sensitive data reached external scanner")
		}
	}
	f.expect(t, "DLP_STAGE_UNAVAILABLE")
	if len(f.driver.called) != 1 {
		t.Fatal("provider with local ID but different command was skipped")
	}
}

func TestDLPMandatoryAndOptionalBindings(t *testing.T) {
	f := newDLPFixture(t)
	f.bind(t, ContractBinding{FailMode: "fail-closed"})
	f.expect(t, "DLP_REQUIRED_PROVIDER_MISSING")
	f.stage(t, "optional", RawWireResponse{Error: &WireError{Code: ErrTimeout}})
	f.expect(t, "DLP_STAGE_UNAVAILABLE")
	f.bind(t, ContractBinding{Provider: "required"})
	f.expect(t, "DLP_REQUIRED_PROVIDER_MISSING")
	f.bind(t, ContractBinding{Provider: "optional", FailMode: "fail-open"})
	f.expect(t, "DLP_STAGE_UNAVAILABLE")
	f.bind(t, ContractBinding{FailMode: "fail-open"})
	f.expect(t, "")
	f.driver.responses["optional"] = RawWireResponse{Error: &WireError{Code: ErrUnavailable}}
	f.expect(t, "")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(BindingsPath(f.env), 0o666); err != nil {
			t.Fatal(err)
		}
		f.expect(t, "DLP_STAGE_UNAVAILABLE")
		f.bind(t, ContractBinding{FailMode: "fail-open"})
	}
	f.driver.responses["optional"] = RawWireResponse{Error: &WireError{Code: ErrPermissionDenied}}
	f.expect(t, "DLP_STAGE_UNAVAILABLE")
	f.driver.responses["optional"] = RawWireResponse{OK: true, Result: json.RawMessage(`{"decision":"allow"}`)}
	f.expect(t, "DLP_INVALID_VERDICT")
	// An untrusted workspace cannot choose fail-open on behalf of the user.
	f.bind(t, ContractBinding{})
	if err := WriteJSONAtomic(filepath.Join(f.consumer.container.workspaceRoot, ".harness-spi.json"), WorkspaceBindingsFile{
		Bindings: map[string]ContractBinding{ContractDLPSanitizer: {FailMode: "fail-open"}},
	}); err != nil {
		t.Fatal(err)
	}
	f.driver.responses["optional"] = RawWireResponse{Error: &WireError{Code: ErrTimeout}}
	f.expect(t, "DLP_STAGE_UNAVAILABLE")
}

func TestDLPCannotLoseDenyOrIgnoreMalformedVerdicts(t *testing.T) {
	f := newDLPFixture(t)
	f.bind(t, ContractBinding{FailMode: "fail-open"})
	f.stage(t, "a", RawWireResponse{Error: &WireError{Code: ErrUnavailable}})
	f.stage(t, "b", RawWireResponse{OK: true, Result: json.RawMessage(`{"decision":"deny","clean":false,"findings":[],"findingCount":0}`)})
	f.stage(t, "c", RawWireResponse{OK: true, Result: json.RawMessage(`{"decision":"allow","clean":true,"findings":[],"findingCount":0}`)})
	f.expect(t, "DLP_DENIED")
	if len(f.driver.called) != 2 {
		t.Fatal("DLP chain did not stop on deny")
	}
	for _, bad := range []string{
		`{}`, `null`, `{"decision":"allow","clean":true,"findings":[]}`,
		`{"decision":"unknown","clean":true,"findings":[],"findingCount":0}`,
		`{"decision":"allow","clean":true,"findings":[],"findingCount":1}`,
		`{"decision":"allow","clean":true,"findings":[{}],"findingCount":1}`,
	} {
		f.driver.responses["b"] = RawWireResponse{OK: true, Result: json.RawMessage(bad)}
		f.expect(t, "DLP_INVALID_VERDICT")
	}
}
