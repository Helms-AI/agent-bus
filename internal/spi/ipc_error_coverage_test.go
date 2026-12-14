package spi

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shortFixtureSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "spi-ipc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "fixture.sock")
}

func TestBoundIPCRejectsUnexpectedAndMissingResponses(t *testing.T) {
	for _, tc := range []struct {
		name string
		send func(net.Conn, WireRequestEnvelope) error
		want WireErrorCode
	}{
		{"bad JSON", func(conn net.Conn, _ WireRequestEnvelope) error {
			_, err := io.WriteString(conn, "bad frame\n")
			return err
		}, ErrSchemaMismatch},
		{"wrong ID", func(conn net.Conn, req WireRequestEnvelope) error {
			return json.NewEncoder(conn).Encode(RawWireResponse{ID: req.ID + "-other", SPI: SPIVersion, OK: true})
		}, ErrSchemaMismatch},
		{"wrong version", func(conn net.Conn, req WireRequestEnvelope) error {
			return json.NewEncoder(conn).Encode(RawWireResponse{ID: req.ID, SPI: "0.1", OK: true})
		}, ErrSchemaMismatch},
		{"missing response", func(net.Conn, WireRequestEnvelope) error { return nil }, ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := shortFixtureSocket(t)
			env := map[string]string{bindingEnv: strings.Repeat("de", 32)}
			path, err := SessionSocket(base, env)
			if err != nil {
				t.Fatal(err)
			}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			if err := listener.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() {
				conn, err := listener.AcceptUnix()
				if err != nil {
					served <- err
					return
				}
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(time.Second))
				var req WireRequestEnvelope
				if err := json.NewDecoder(bufio.NewReader(conn)).Decode(&req); err != nil {
					served <- err
					return
				}
				served <- tc.send(conn, req)
			}()
			out := (&UnixIPCTransportDriver{}).Invoke(t.Context(), TransportInvokeInput{
				Descriptor: ProviderDescriptor{Contract: ContractAgentMessaging, ID: "fixture-ipc", Transport: "hybrid",
					Transports: &ProviderTransports{IPC: &IPCTransportConfig{Protocol: "unix", SocketPath: base, SessionBound: true, TimeoutMs: 1000}}},
				Op: "spi.ping", Params: json.RawMessage(`{}`), Env: env,
			})
			if err := <-served; err != nil {
				t.Fatal(err)
			}
			if out.OK || out.Error == nil || out.Error.Code != tc.want || out.beforeDispatch {
				t.Fatalf("post-dispatch response = %+v, want %s", out, tc.want)
			}
		})
	}
}

func TestUnixServerDoesNotReplaceExistingFileOrListener(t *testing.T) {
	server := NewProviderServer(ContractAgentMessaging, ContractAgentMessagingVersion, "fixture-ipc")
	path := shortFixtureSocket(t)
	if err := os.WriteFile(path, []byte("existing data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := server.ServeUnixSocket(t.Context(), path); err == nil || !strings.Contains(err.Error(), "non-socket") {
		t.Fatalf("server accepted occupied file path: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "existing data" {
		t.Fatalf("server altered existing file: %q, %v", got, err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := server.ServeUnixSocket(t.Context(), path); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Fatalf("server displaced active listener: %v", err)
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("active listener socket was removed: %v", err)
	}
}
