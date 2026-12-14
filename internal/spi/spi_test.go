package spi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHybridColdExecOrderAndUnsupportedOp(t *testing.T) {
	if mode := os.Getenv("GO_WANT_SPI_HELPER"); mode != "" {
		var req WireRequestEnvelope
		if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
			os.Exit(2)
		}
		resp := RawWireResponse{SPI: SPIVersion, ID: req.ID, Provider: "agent-bus", Error: &WireError{Code: ErrUnsupportedOp, Message: "unsupported test op"}}
		if mode == "stale" {
			resp = RawWireResponse{SPI: SPIVersion, ID: "previous", Provider: "agent-bus", OK: true, Result: json.RawMessage(`{"delivered":true}`)}
		}
		_ = json.NewEncoder(os.Stdout).Encode(resp)
		os.Exit(0)
	}

	desc := BuildAgentMessagingDescriptor(AgentMessagingDescriptorOptions{
		Version:    "2.9.0",
		SocketPath: "/tmp/nonexistent-abspi-cold.sock",
		Command:    "/usr/bin/true",
	})
	raw, err := json.Marshal(desc)
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	ipcIdx := strings.Index(s, `"ipc":{`)
	execIdx := strings.Index(s, `"exec":{`)
	if ipcIdx < 0 || execIdx < 0 || ipcIdx > execIdx {
		t.Fatalf("expected \"ipc\" before \"exec\" in serialized transports, got: %s", s)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	spiHome := t.TempDir()
	env := map[string]string{
		"HARNESS_SPI_HOME":   spiHome,
		"HOME":               t.TempDir(),
		"GO_WANT_SPI_HELPER": "1",
	}
	missingSock := filepath.Join(t.TempDir(), "missing.sock")
	coldDesc := BuildAgentMessagingDescriptor(AgentMessagingDescriptorOptions{
		Version:    "2.9.0",
		SocketPath: missingSock,
		Command:    exe,
		Args:       []string{"-test.run=^TestHybridColdExecOrderAndUnsupportedOp$"},
		HealthPath: exe,
	})
	if _, err := RegisterProvider(coldDesc, env); err != nil {
		t.Fatal(err)
	}

	c := NewContainer(ContainerOptions{Env: env})
	res, err := InvokeSingleton[PingParams, PingResult](
		context.Background(), c, ContractAgentMessaging, "__tck_nonexistent_op__", PingParams{}, InvokeOptions{ContractRange: "^1.0.0"},
	)
	if err != nil {
		t.Fatalf("unexpected container error: %v", err)
	}
	if res.OK || res.Error == nil {
		t.Fatalf("expected error response, got %+v", res)
	}
	if res.Error.Code != ErrUnsupportedOp {
		t.Fatalf("expected %s for unknown op on cold hybrid provider, got %s (%s)", ErrUnsupportedOp, res.Error.Code, res.Error.Message)
	}
	env["GO_WANT_SPI_HELPER"] = "stale"
	sent, err := InvokeSingleton[MessagingSendParams, MessagingSendResult](
		t.Context(), c, ContractAgentMessaging, "send", MessagingSendParams{To: "beta", Body: "Check"}, InvokeOptions{},
	)
	if err != nil || sent.OK || sent.Error == nil || sent.Error.Code != ErrSchemaMismatch || sent.Error.Retryable {
		t.Fatalf("accepted or retried unrelated delivery response: %+v %v", sent, err)
	}
}

func TestSemverAndChannelMatching(t *testing.T) {
	if !SatisfiesRange("1.1.0", "^1.0.0") {
		t.Fatal("1.1.0 must satisfy ^1.0.0")
	}
	if SatisfiesRange("2.0.0", "^1.0.0") {
		t.Fatal("2.0.0 must not satisfy ^1.0.0")
	}
	if !SatisfiesRange("0.1.3", "^0.1.0") {
		t.Fatal("0.1.3 must satisfy ^0.1.0")
	}
	if SatisfiesRange("0.2.0", "^0.1.0") {
		t.Fatal("0.2.0 must not satisfy ^0.1.0")
	}
	if !SatisfiesRange("1.2.0", ">=1.0.0 <2.0.0 || ^3.0.0") {
		t.Fatal("1.2.0 must satisfy multi-branch range")
	}
	sv, ok := ParseSemver("1.1.0")
	if !ok || !MatchesContractEpoch("agent-messaging@1", sv) {
		t.Fatal("1.1.0 must match agent-messaging@1")
	}
	if ContractBindEnvVar("voice-profile@0.1") != "HARNESS_SPI_BIND_VOICE_PROFILE_V0_1" {
		t.Fatalf("unexpected bind env var: %s", ContractBindEnvVar("voice-profile@0.1"))
	}
}

func TestTestRegistryIsolationGuard(t *testing.T) {
	if CanWriteGlobalSPIRegistry(map[string]string{}) {
		t.Fatal("expected go test binary with empty env to refuse writing global SPI registry")
	}
	if CanReadGlobalSPIRegistry(map[string]string{}) {
		t.Fatal("expected go test binary with empty env to refuse reading global SPI registry")
	}
	isoEnv := map[string]string{"HARNESS_SPI_HOME": t.TempDir()}
	if !CanWriteGlobalSPIRegistry(isoEnv) || !CanReadGlobalSPIRegistry(isoEnv) {
		t.Fatal("expected explicit HARNESS_SPI_HOME to allow SPI registry read/write")
	}
}

func TestContainerBindingsOrderAndPermissions(t *testing.T) {
	spiHome := t.TempDir()
	env := map[string]string{"HARNESS_SPI_HOME": spiHome, "HOME": t.TempDir()}

	descA := ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractHarnessDiscovery,
		ContractVersion: "1.0.0",
		ID:              "provider-a",
		Name:            "Provider A",
		Version:         "1.0.0",
		Priority:        50,
		Features:        []string{"detect", "resolve-homes"},
		Transport:       "static",
		Static:          json.RawMessage(`{"detect":{"detectedIds":["alpha"],"harnesses":{"alpha":{"id":"alpha","detected":true}}}}`),
	}
	descB := ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractHarnessDiscovery,
		ContractVersion: "1.1.0",
		ID:              "provider-b",
		Name:            "Provider B",
		Version:         "1.1.0",
		Priority:        120,
		Features:        []string{"detect", "resolve-homes"},
		Transport:       "static",
		Static:          json.RawMessage(`{"detect":{"detectedIds":["beta"],"harnesses":{"beta":{"id":"beta","detected":true}}}}`),
	}
	if _, err := RegisterProvider(descA, env); err != nil {
		t.Fatal(err)
	}
	if _, err := RegisterProvider(descB, env); err != nil {
		t.Fatal(err)
	}

	c := NewContainer(ContainerOptions{Env: env})
	// Highest priority wins by default (provider-b: 120 > provider-a: 50)
	res, err := InvokeSingleton[DiscoveryDetectParams, DiscoveryDetectResult](
		context.Background(), c, ContractHarnessDiscovery, "detect",
		DiscoveryDetectParams{Scope: "global"},
		InvokeOptions{ContractRange: "^1.0.0", RequiredFeatures: []string{"detect", "resolve-homes"}},
	)
	if err != nil || !res.OK || res.Provider != "provider-b" {
		t.Fatalf("expected provider-b via auto-priority, got ok=%v prov=%s err=%v", res.OK, res.Provider, err)
	}

	// User bindings.json swaps active provider to provider-a
	if err := WriteJSONAtomic(BindingsPath(env), BindingsFile{
		SPIVersion: SPIVersion,
		Contracts: map[string]ContractBinding{
			ContractHarnessDiscovery: {Provider: "provider-a"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	res2, err := InvokeSingleton[DiscoveryDetectParams, DiscoveryDetectResult](
		context.Background(), c, ContractHarnessDiscovery, "detect",
		DiscoveryDetectParams{Scope: "global"},
		InvokeOptions{ContractRange: "^1.0.0"},
	)
	if err != nil || !res2.OK || res2.Provider != "provider-a" || res2.Tier != TierUserBinding {
		t.Fatalf("expected provider-a via user-binding, got %+v err=%v", res2, err)
	}

	// Group-writable exec descriptor is rejected by CheckDescriptorPermissions
	execFile := filepath.Join(ContractProvidersDir(ContractPolicyGuard, env), "unsafe-exec.json")
	if err := WriteJSONAtomic(execFile, ProviderDescriptor{
		SPIVersion: SPIVersion, Contract: ContractPolicyGuard, ContractVersion: "1.0.0",
		ID: "unsafe-exec", Name: "Unsafe", Version: "1.0.0", Transport: "exec",
		Exec: &ExecTransportConfig{Command: "echo"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(execFile, 0o666); err != nil {
		t.Fatal(err)
	}
	plan := c.ResolveCandidates(ContractPolicyGuard, ResolveOptions{})
	if len(plan.Selected) != 0 {
		t.Fatalf("expected group/world writable descriptor to be skipped, got %+v", plan.Selected)
	}
}

func TestUnixIPCSocketAndHybridFallback(t *testing.T) {
	// Use /tmp short directory on macOS to avoid 104-byte AF_UNIX path limit
	sockDir, err := os.MkdirTemp("/tmp", "abspi-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(sockDir) }()
	sockPath := filepath.Join(sockDir, "m.sock")

	spiHome := t.TempDir()
	env := map[string]string{"HARNESS_SPI_HOME": spiHome, "HOME": t.TempDir()}

	env[bindingEnv] = strings.Repeat("af", 32)
	boundPath, err := SessionSocket(sockPath, env)
	if err != nil {
		t.Fatal(err)
	}
	srv := NewProviderServer(ContractAgentMessaging, ContractAgentMessagingVersion, "agent-bus")
	RegisterOp(srv, "status", func(_ context.Context, _ MessagingStatusParams, _ WireRequestContext) (MessagingStatusResult, *WireError) {
		id := "agent-ipc"
		return MessagingStatusResult{Connected: true, Identity: &id, Transport: "ipc"}, nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ServeSessionSocket(ctx, sockPath, env)
	}()

	// The pathname becomes visible before the listener finishes securing it.
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		if info, statErr := os.Stat(boundPath); statErr == nil && info.Mode()&os.ModeSocket != 0 && info.Mode().Perm() == 0o600 {
			break
		}
		select {
		case serveErr := <-errCh:
			t.Fatalf("session socket closed before becoming ready: %v", serveErr)
		case <-deadline.C:
			t.Fatal("timed out waiting for the secured session socket")
		case <-poll.C:
		}
	}

	desc := BuildAgentMessagingDescriptor(AgentMessagingDescriptorOptions{
		Version:    "2.9.0",
		SocketPath: sockPath,
		Command:    "/nonexistent-exec",
	})
	if _, err := RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}

	c := NewContainer(ContainerOptions{Env: env})
	pingRes, err := InvokeSingleton[PingParams, PingResult](
		ctx, c, ContractAgentMessaging, "spi.ping", PingParams{}, InvokeOptions{ContractRange: "^1.0.0"},
	)
	if err != nil || !pingRes.OK || !pingRes.Result.Pong || pingRes.Transport != "ipc" {
		t.Fatalf("expected ipc spi.ping pong=true, got %+v err=%v", pingRes, err)
	}
	stRes, err := InvokeSingleton[MessagingStatusParams, MessagingStatusResult](
		ctx, c, ContractAgentMessaging, "status", MessagingStatusParams{}, InvokeOptions{ContractRange: "^1.0.0"},
	)
	if err != nil || !stRes.OK || !stRes.Result.Connected || stRes.Transport != "ipc" {
		t.Fatalf("expected ipc status connected=true, got %+v err=%v", stRes, err)
	}

	cancel()
	if sErr := <-errCh; sErr != nil {
		t.Fatalf("ServeUnixSocket returned error: %v", sErr)
	}
}
