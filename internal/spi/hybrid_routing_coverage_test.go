package spi

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"
)

type routingCaptureDriver struct {
	kind     string
	strict   bool
	inputs   []TransportInvokeInput
	response RawWireResponse
}

func (d *routingCaptureDriver) Kind() string                    { return d.kind }
func (d *routingCaptureDriver) RequiresStrictPermissions() bool { return d.strict }
func (d *routingCaptureDriver) Invoke(_ context.Context, in TransportInvokeInput) RawWireResponse {
	d.inputs = append(d.inputs, in)
	return d.response
}

func TestHybridRoutingUsesExplicitContextAndFallsThroughReadOnlyTransportFailures(t *testing.T) {
	container := NewContainer(ContainerOptions{Env: map[string]string{"HARNESS_SPI_HOME": t.TempDir()}, DefaultTimout: time.Second})
	state := &routingCaptureDriver{kind: "state", response: RawWireResponse{Error: &WireError{Code: ErrUnavailable}}}
	static := &routingCaptureDriver{kind: "static", response: RawWireResponse{OK: true}}
	container.UseTransport(state)
	container.UseTransport(static)
	selection := SelectedProvider{Descriptor: ProviderDescriptor{
		Contract: ContractContextProvider, ID: "hybrid", Transport: "hybrid",
		Transports: &ProviderTransports{State: &StateTransportConfig{RegistryFile: "fixture"}, Static: json.RawMessage(`{}`)},
	}}
	options := InvokeOptions{Timeout: 35 * time.Millisecond, WorkspaceRoot: t.TempDir(), Caller: "fixture-caller", Harness: "fixture"}
	selection.Descriptor.OpRouting = map[string][]string{"collect": {"future-transport", "state", "static"}}
	response, transport := container.invokeSelected(t.Context(), selection, "collect", json.RawMessage(`{}`), options)
	if !response.OK || transport != "static" || len(state.inputs) != 1 || len(static.inputs) != 1 {
		t.Fatalf("read fallback = %+v, %q, attempts %d/%d", response, transport, len(state.inputs), len(static.inputs))
	}
	for _, in := range []TransportInvokeInput{state.inputs[0], static.inputs[0]} {
		if in.Timeout != options.Timeout || in.Context.DeadlineMs != 35 || in.Context.Workspace != options.WorkspaceRoot ||
			in.Context.Caller != options.Caller || in.Context.Harness != options.Harness || in.Context.TraceID == "" {
			t.Fatalf("transport did not receive per-call context: %+v", in.Context)
		}
	}
	selection.Descriptor.OpRouting = nil
	state.response = RawWireResponse{Error: &WireError{Code: ErrInvalidParams}}
	response, transport = container.invokeSelected(t.Context(), selection, "collect", nil, options)
	if response.OK || transport != "" || response.Error == nil || response.Error.Code != ErrInvalidParams || len(static.inputs) != 1 {
		t.Fatalf("invalid input was retried through another transport: %+v", response)
	}
	selection.Descriptor.Contract = ContractAgentMessaging
	state.response = RawWireResponse{}
	selection.Descriptor.OpRouting = map[string][]string{"send": {"state", "static"}}
	response, _ = container.invokeSelected(t.Context(), selection, "send", nil, options)
	if response.OK || response.Error == nil || response.Error.Retryable || len(static.inputs) != 1 {
		t.Fatalf("unknown write outcome retried: %+v", response)
	}
	state.strict = true
	selection.File = filepath.Join(t.TempDir(), "missing.json")
	response, _ = container.invokeSelected(t.Context(), selection, "send", nil, options)
	if response.OK || response.Error == nil || response.Error.Code != ErrPermissionDenied || len(state.inputs) != 3 {
		t.Fatalf("strict transport was invoked without descriptor permission: %+v", response)
	}
	selection.File = ""
	selection.Descriptor.OpRouting, selection.Descriptor.Transports = nil, nil
	response, transport = container.invokeSelected(t.Context(), selection, "send", nil, options)
	if response.OK || transport != "" || response.Error == nil || response.Error.Code != ErrUnavailable {
		t.Fatalf("unconfigured hybrid transport = %+v", response)
	}
}
