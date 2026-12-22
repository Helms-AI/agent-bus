package spi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// OpHandlerFunc handles one strongly-typed SPI operation.
type OpHandlerFunc[TParams any, TResult any] func(ctx context.Context, params TParams, reqCtx WireRequestContext) (TResult, *WireError)

type rawOpHandler func(ctx context.Context, rawParams json.RawMessage, reqCtx WireRequestContext) (json.RawMessage, *WireError)

// ProviderServer dispatches SPI v0.2 wire envelopes over stdio exec or Unix domain socket IPC.
type ProviderServer struct {
	guard           *sessionGuard
	contract        string
	contractVersion string
	providerID      string
	handlers        map[string]rawOpHandler
}

// NewProviderServer constructs a typed SPI v0.2 ProviderServer with built-in spi.ping support.
func NewProviderServer(contract, contractVersion, providerID string) *ProviderServer {
	s := &ProviderServer{
		contract:        contract,
		contractVersion: contractVersion,
		providerID:      providerID,
		handlers:        make(map[string]rawOpHandler),
	}
	RegisterOp(s, "spi.ping", func(_ context.Context, _ PingParams, _ WireRequestContext) (PingResult, *WireError) {
		return PingResult{Pong: true}, nil
	})
	return s
}

// RegisterOp registers a strongly-typed operation handler on s (GoF Adapter/Command).
func RegisterOp[TParams any, TResult any](s *ProviderServer, op string, fn OpHandlerFunc[TParams, TResult]) {
	if s == nil || op == "" || fn == nil {
		return
	}
	s.handlers[op] = func(ctx context.Context, rawParams json.RawMessage, reqCtx WireRequestContext) (json.RawMessage, *WireError) {
		var params TParams
		if len(rawParams) > 0 && string(rawParams) != "null" {
			if err := json.Unmarshal(rawParams, &params); err != nil {
				return nil, &WireError{Code: ErrInvalidParams, Message: err.Error(), Retryable: false}
			}
		}
		res, wErr := fn(ctx, params, reqCtx)
		if wErr != nil {
			return nil, wErr
		}
		encoded, err := json.Marshal(res)
		if err != nil {
			return nil, &WireError{Code: ErrInternal, Message: err.Error(), Retryable: false}
		}
		return encoded, nil
	}
}

// HandleEnvelope dispatches a single decoded WireRequestEnvelope to the matching operation handler.
func (s *ProviderServer) HandleEnvelope(ctx context.Context, req WireRequestEnvelope) RawWireResponse {
	reqID := req.ID
	if reqID == "" {
		reqID = "req"
	}
	if s.guard != nil {
		if req.Contract != s.contract || req.SPI != SPIVersion {
			return RawWireResponse{SPI: SPIVersion, ID: reqID, Provider: s.providerID, Error: &WireError{Code: ErrInvalidRequest, Message: "contract or wire version mismatch"}}
		}
		if err := s.guard.check(req, time.Now().UnixMilli()); err != nil {
			return RawWireResponse{SPI: SPIVersion, ID: reqID, Provider: s.providerID, Error: err}
		}
	}
	if req.Op == "" {
		return RawWireResponse{
			SPI:      SPIVersion,
			ID:       reqID,
			OK:       false,
			Provider: s.providerID,
			Error:    &WireError{Code: ErrInvalidRequest, Message: "missing required field \"op\""},
		}
	}
	handler, ok := s.handlers[req.Op]
	if !ok {
		return RawWireResponse{
			SPI:      SPIVersion,
			ID:       reqID,
			OK:       false,
			Provider: s.providerID,
			Error:    &WireError{Code: ErrUnsupportedOp, Message: fmt.Sprintf("unsupported op %q", req.Op)},
		}
	}
	res, wErr := handler(ctx, req.Params, req.Context)
	if wErr != nil {
		return RawWireResponse{
			SPI:      SPIVersion,
			ID:       reqID,
			OK:       false,
			Provider: s.providerID,
			Error:    wErr,
		}
	}
	return RawWireResponse{
		SPI:      SPIVersion,
		ID:       reqID,
		OK:       true,
		Provider: s.providerID,
		Result:   res,
	}
}

func (s *ProviderServer) handleNDJSONLine(ctx context.Context, line []byte) []byte {
	var req WireRequestEnvelope
	if err := json.Unmarshal(line, &req); err != nil {
		resp := RawWireResponse{
			SPI:      SPIVersion,
			ID:       "parse-error",
			OK:       false,
			Provider: s.providerID,
			Error:    &WireError{Code: ErrInvalidRequest, Message: err.Error()},
		}
		b, _ := json.Marshal(resp)
		return append(b, '\n')
	}
	resp := s.HandleEnvelope(ctx, req)
	b, _ := json.Marshal(resp)
	return append(b, '\n')
}

// ServeStdio processes NDJSON WireRequestEnvelopes from in and writes RawWireResponses to out.
func (s *ProviderServer) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line := scanner.Bytes()
		if len(bytesTrimSpace(line)) == 0 {
			continue
		}
		respBytes := s.handleNDJSONLine(ctx, line)
		if _, err := out.Write(respBytes); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// ServeUnixSocket starts a 0600 POSIX Unix domain socket NDJSON IPC server until ctx is canceled.
func (s *ProviderServer) ServeUnixSocket(ctx context.Context, socketPath string) error {
	if socketPath == "" {
		return fmt.Errorf("socket path is required")
	}
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	if info, statErr := os.Lstat(socketPath); statErr == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return fmt.Errorf("refusing to replace a non-socket path")
		}
		if conn, dialErr := net.DialTimeout("unix", socketPath, 250*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			return fmt.Errorf("session socket already in use")
		} else if !errors.Is(dialErr, syscall.ECONNREFUSED) {
			return dialErr
		}
		if err := os.Remove(socketPath); err != nil {
			return err
		}
	}

	ln, err := net.Listen("unix", socketPath)
	if err != nil {
		return err
	}
	_ = os.Chmod(socketPath, 0o600)

	var wg sync.WaitGroup
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	defer func() {
		_ = ln.Close()
		wg.Wait()
	}()

	for {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			if ctx.Err() != nil || errors.Is(acceptErr, net.ErrClosed) {
				return nil
			}
			return acceptErr
		}
		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() { _ = c.Close() }()
			stop := context.AfterFunc(ctx, func() { _ = c.Close() })
			defer stop()
			scanner := bufio.NewScanner(c)
			scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
			for scanner.Scan() {
				if ctx.Err() != nil {
					return
				}
				line := scanner.Bytes()
				if len(bytesTrimSpace(line)) == 0 {
					continue
				}
				respBytes := s.handleNDJSONLine(ctx, line)
				if _, wErr := c.Write(respBytes); wErr != nil {
					return
				}
			}
		}(conn)
	}
}

func bytesTrimSpace(b []byte) []byte {
	start := 0
	for start < len(b) && (b[start] == ' ' || b[start] == '\t' || b[start] == '\r' || b[start] == '\n') {
		start++
	}
	end := len(b)
	for end > start && (b[end-1] == ' ' || b[end-1] == '\t' || b[end-1] == '\r' || b[end-1] == '\n') {
		end--
	}
	return b[start:end]
}

// AgentMessagingDescriptorOptions parameterizes BuildAgentMessagingDescriptor.
type AgentMessagingDescriptorOptions struct {
	Version    string
	SocketPath string
	Command    string
	Args       []string
	HealthPath string
}

// BuildAgentMessagingDescriptor builds the hybrid (Unix IPC + exec fallback) agent-messaging@1 (1.3.0) descriptor.
func BuildAgentMessagingDescriptor(opts AgentMessagingDescriptorOptions) ProviderDescriptor {
	enabled := true
	ver := opts.Version
	if ver == "" {
		ver = "2.17.1"
	}
	healthPath := opts.HealthPath
	if healthPath == "" && len(opts.Args) > 0 {
		healthPath = opts.Args[0]
	}
	if healthPath == "" {
		healthPath = opts.Command
	}
	var health *ProviderHealthConfig
	if healthPath != "" {
		health = &ProviderHealthConfig{Mode: "file-exists", Path: healthPath}
	}
	return ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractAgentMessaging,
		ContractVersion: ContractAgentMessagingVersion,
		ID:              "agent-bus",
		Name:            "Agent Bus",
		Version:         ver,
		Enabled:         &enabled,
		Priority:        100,
		Stage:           "default",
		Features: []string{
			"status",
			"send",
			"inbox",
			"rooms",
			"peers",
			"ack",
			"webhook-verify",
			"conversations", "cursor", "dispositions", "watch-events", "mentions",
		},
		Transport: "hybrid",
		Transports: &ProviderTransports{
			IPC: &IPCTransportConfig{
				Protocol:     "unix",
				SessionBound: true,
				SocketPath:   opts.SocketPath,
				TimeoutMs:    1500,
			},
			Exec: &ExecTransportConfig{
				Command:   opts.Command,
				Args:      opts.Args,
				TimeoutMs: 5000,
			},
		},
		OpRouting: map[string][]string{
			"status":         {"ipc", "exec"},
			"send":           {"ipc", "exec"},
			"ask":            {"ipc", "exec"},
			"reply":          {"ipc", "exec"},
			"outstanding":    {"ipc", "exec"},
			"inbox":          {"ipc", "exec"},
			"rooms":          {"ipc", "exec"},
			"peers":          {"ipc", "exec"},
			"ack":            {"ipc", "exec"},
			"webhook-verify": {"ipc", "exec"},
		},
		Health: health,
		Metadata: &ProviderMetadata{
			RegisteredBy: "Helms-AI/agent-bus@" + ver,
			RegisteredAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
}

// DescriptorOptions configures context-provider@1 and policy-guard@1 descriptor builders.
type DescriptorOptions struct {
	Version    string
	Command    string
	Args       []string
	HealthPath string
}

// BuildContextProviderDescriptor builds the context-provider@1 descriptor for agent-bus.
func BuildContextProviderDescriptor(opts DescriptorOptions) ProviderDescriptor {
	enabled := true
	ver := opts.Version
	if ver == "" {
		ver = "2.17.1"
	}
	healthPath := opts.HealthPath
	if healthPath == "" && len(opts.Args) > 0 {
		healthPath = opts.Args[0]
	}
	if healthPath == "" {
		healthPath = opts.Command
	}
	var health *ProviderHealthConfig
	if healthPath != "" {
		health = &ProviderHealthConfig{Mode: "file-exists", Path: healthPath}
	}
	return ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractContextProvider,
		ContractVersion: ContractContextProviderVer,
		ID:              "agent-bus",
		Name:            "Agent Bus Session Context",
		Version:         ver,
		Enabled:         &enabled,
		Priority:        90,
		Stage:           "default",
		Features:        []string{"collect", "budget-aware"},
		Transport:       "exec",
		Exec: &ExecTransportConfig{
			Command:   opts.Command,
			Args:      opts.Args,
			TimeoutMs: 3000,
		},
		Health: health,
		Metadata: &ProviderMetadata{
			RegisteredBy: "Helms-AI/agent-bus@" + ver,
			RegisteredAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
}

// scannerTimeoutMs allows for process start-up on a busy machine. Scanners fail
// closed, so a deadline that is too short blocks every message.
const scannerTimeoutMs = 10_000

// BuildPolicyGuardDescriptor builds the policy-guard@1 DLP secret guard descriptor for agent-bus.
func BuildPolicyGuardDescriptor(opts DescriptorOptions) ProviderDescriptor {
	enabled := true
	ver := opts.Version
	if ver == "" {
		ver = "2.17.1"
	}
	healthPath := opts.HealthPath
	if healthPath == "" && len(opts.Args) > 0 {
		healthPath = opts.Args[0]
	}
	if healthPath == "" {
		healthPath = opts.Command
	}
	var health *ProviderHealthConfig
	if healthPath != "" {
		health = &ProviderHealthConfig{Mode: "file-exists", Path: healthPath}
	}
	return ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractPolicyGuard,
		ContractVersion: ContractPolicyGuardVersion,
		ID:              "agent-bus-guard",
		Name:            "Agent Bus Secret DLP Policy Guard",
		Version:         ver,
		Enabled:         &enabled,
		Priority:        90,
		Stage:           "dlp",
		Features:        []string{"evaluate-command", "evaluate-network", "evaluate-file-write"},
		Transport:       "exec",
		Exec: &ExecTransportConfig{
			Command:   opts.Command,
			Args:      opts.Args,
			TimeoutMs: scannerTimeoutMs,
		},
		Health: health,
		Metadata: &ProviderMetadata{
			RegisteredBy: "Helms-AI/agent-bus@" + ver,
			RegisteredAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
}

// BuildDLPSanitizerDescriptor builds the dlp-sanitizer@0.1 pipeline descriptor for agent-bus.
func BuildDLPSanitizerDescriptor(opts DescriptorOptions) ProviderDescriptor {
	enabled := true
	ver := opts.Version
	if ver == "" {
		ver = "2.17.1"
	}
	healthPath := opts.HealthPath
	if healthPath == "" && len(opts.Args) > 0 {
		healthPath = opts.Args[0]
	}
	if healthPath == "" {
		healthPath = opts.Command
	}
	var health *ProviderHealthConfig
	if healthPath != "" {
		health = &ProviderHealthConfig{Mode: "file-exists", Path: healthPath}
	}
	return ProviderDescriptor{
		SPIVersion:      SPIVersion,
		Contract:        ContractDLPSanitizer,
		ContractVersion: "0.1.0",
		ID:              "agent-bus-dlp",
		Name:            "Agent Bus Secret DLP Sanitizer",
		Version:         ver,
		Enabled:         &enabled,
		Priority:        100,
		Stage:           "dlp",
		Features:        []string{"scan-payload", "redact-payload"},
		Transport:       "exec",
		Exec: &ExecTransportConfig{
			Command:   opts.Command,
			Args:      opts.Args,
			TimeoutMs: scannerTimeoutMs,
		},
		Health: health,
		Metadata: &ProviderMetadata{
			RegisteredBy: "Helms-AI/agent-bus@" + ver,
			RegisteredAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
	}
}

// RegisterProvider writes a validated descriptor atomically into ~/.config/harness-spi/contracts/<contract>/providers/<id>.json.
// Never writes to global user SPI home when running under go test without isolated HARNESS_SPI_HOME / HOME.
func RegisterProvider(desc ProviderDescriptor, env map[string]string) (string, error) {
	if (desc.Exec != nil && desc.Exec.Env[bindingEnv] != "") ||
		(desc.Transports != nil && desc.Transports.Exec != nil && desc.Transports.Exec.Env[bindingEnv] != "") {
		return "", fmt.Errorf("session binding must never be persisted in an SPI descriptor")
	}
	if !IsValidContractID(desc.Contract) {
		return "", fmt.Errorf("invalid SPI contract ID %q", desc.Contract)
	}
	if !IsValidProviderID(desc.ID) {
		return "", fmt.Errorf("invalid SPI provider ID %q", desc.ID)
	}
	if !CanWriteGlobalSPIRegistry(env) {
		return "", fmt.Errorf("refusing to write global SPI registry from isolated/test environment without HARNESS_SPI_HOME or isolated HOME")
	}
	if desc.SPIVersion == "" {
		desc.SPIVersion = SPIVersion
	}
	if desc.ContractVersion == "" {
		desc.ContractVersion = DefaultContractVersion(desc.Contract)
	}
	if desc.Metadata == nil {
		desc.Metadata = &ProviderMetadata{}
	}
	if desc.Metadata.RegisteredAt == "" {
		desc.Metadata.RegisteredAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	file := filepath.Join(ContractProvidersDir(desc.Contract, env), desc.ID+".json")
	if err := WriteJSONAtomic(file, desc); err != nil {
		return "", err
	}
	return file, nil
}

// UnregisterProvider removes a provider descriptor if present.
func UnregisterProvider(contractID, providerID string, env map[string]string) (bool, error) {
	if !IsValidContractID(contractID) || !IsValidProviderID(providerID) {
		return false, fmt.Errorf("invalid contract or provider ID")
	}
	if !CanWriteGlobalSPIRegistry(env) {
		return false, nil
	}
	file := filepath.Join(ContractProvidersDir(contractID, env), providerID+".json")
	if err := os.Remove(file); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
