package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/spi"
)

// The hybrid descriptor launches this test binary as a fresh spi exec
// process, so the real exec driver checks response framing and correlation.
func TestSPIDeliveryExecHelper(t *testing.T) {
	if os.Getenv("AGENT_BUS_TEST_SPI_EXEC") != "1" {
		return
	}
	if os.Getenv("HARNESS_SPI_SESSION_BINDING") != "" {
		t.Fatal("IPC binding leaked to exec")
	}
	os.Exit(Run(t.Context(), []string{"spi", "exec"}, Runtime{CWD: os.Getenv("HOME")}))
}

type deliveryPeer struct {
	ipc  *spi.Container
	exec *spi.Container
}

func newDeliveryPeer(t *testing.T, root, socket, agent string) deliveryPeer {
	t.Helper()
	home := t.TempDir()
	config := filepath.Join(home, "config.json")
	if err := os.WriteFile(config, []byte(`{"routes":["local"],"adapters":{"local":{"type":"local"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var key [32]byte
	rand.Read(key[:])
	env := map[string]string{
		"HOME": home, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": config,
		"AGENT_BUS_AGENT": agent, "AGENT_BUS_SESSION_ID": "session-" + agent, "AGENT_BUS_HOST": "cli",
		"HARNESS_SPI_HOME": filepath.Join(home, "spi"), "HARNESS_SPI_SESSION_BINDING": hex.EncodeToString(key[:]),
	}
	if code, _, stderr := runCLITest(t, home, env, "", "inbox", "--peek", "--json"); code != ExitOK {
		t.Fatalf("register %s: %s", agent, stderr)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	desc := spi.BuildAgentMessagingDescriptor(spi.AgentMessagingDescriptorOptions{
		SocketPath: socket, Command: exe, HealthPath: exe, Args: []string{"-test.run=^TestSPIDeliveryExecHelper$"},
	})
	desc.Transports.Exec.Env = map[string]string{"AGENT_BUS_TEST_SPI_EXEC": "1"}
	if _, err := spi.RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	bound, err := spi.SessionSocket(socket, env)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	var stderr bytes.Buffer
	go func() {
		defer close(done)
		rt := Runtime{CWD: home, Env: env, Stdout: io.Discard, Stderr: &stderr}
		if Run(ctx, []string{"spi", "serve", "--socket", socket}, rt) != ExitOK {
			t.Errorf("serve %s: %s", agent, stderr.String())
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(3 * time.Second)
	for {
		conn, err := net.DialTimeout("unix", bound, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("waiting for %s socket: %v", agent, err)
		}
		select {
		case <-done:
			t.Fatalf("server exited for %s", agent)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// A new harness binding has no listening socket. The hybrid driver must
	// fall back before dispatch and strip this binding from the child.
	fallback := maps.Clone(env)
	rand.Read(key[:])
	fallback["HARNESS_SPI_SESSION_BINDING"] = hex.EncodeToString(key[:])
	return deliveryPeer{ipc: spi.NewContainer(spi.ContainerOptions{Env: env}), exec: spi.NewContainer(spi.ContainerOptions{Env: fallback})}
}

type deliveryInput interface {
	spi.MessagingSendParams | spi.MessagingInboxParams | spi.MessagingAckParams
}

type deliveryOutput interface {
	spi.MessagingSendResult | spi.MessagingInboxResult | spi.MessagingAckResult
}

func deliveryCall[R deliveryOutput, P deliveryInput](t *testing.T, c *spi.Container, transport, op string, params P) R {
	t.Helper()
	res, err := spi.InvokeSingleton[P, R](t.Context(), c, spi.ContractAgentMessaging, op, params, spi.InvokeOptions{ContractRange: "^1.0.0"})
	if err != nil || !res.OK || res.Transport != transport || res.Provider != "agent-bus" {
		t.Fatalf("%s over %s: got %q via %q, %v %+v", op, transport, res.Provider, res.Transport, err, res.Error)
	}
	return res.Result
}

func TestSPIMessagingDeliveryAcrossIPCAndExec(t *testing.T) {
	// Both providers share a base path. Only the session binding selects
	// the right socket. Use a short path for the macOS Unix socket limit.
	dir, err := os.MkdirTemp("/tmp", "abspi-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	root, socket := t.TempDir(), filepath.Join(dir, "bus.sock")
	alpha := newDeliveryPeer(t, root, socket, "alpha")
	beta := newDeliveryPeer(t, root, socket, "beta")

	first := spi.MessagingSendParams{To: "beta", Body: "Ready for review & feedback.", SubmissionID: "review.1"}
	second := spi.MessagingSendParams{To: "beta", Body: "The review is complete.", SubmissionID: "review.2"}
	sent := deliveryCall[spi.MessagingSendResult](t, alpha.ipc, "ipc", "send", first)
	next := deliveryCall[spi.MessagingSendResult](t, alpha.exec, "exec", "send", second)
	for _, receipt := range []spi.MessagingSendResult{sent, next} {
		if !receipt.Delivered || receipt.MessageID == nil || *receipt.MessageID == "" || !slices.Equal(receipt.Receipts, []string{"local"}) {
			t.Fatalf("missing local delivery: %+v", receipt)
		}
	}
	if *sent.MessageID == *next.MessageID {
		t.Fatal("distinct submissions returned the same message ID")
	}
	page := deliveryCall[spi.MessagingInboxResult](t, beta.ipc, "ipc", "inbox", spi.MessagingInboxParams{Limit: 1})
	if len(page.Messages) != 1 || page.Messages[0].ID != *sent.MessageID || page.Messages[0].Body != first.Body || page.NextCursor == "" {
		t.Fatalf("first page: %+v", page)
	}
	resume := spi.MessagingInboxParams{Cursor: page.NextCursor}
	more := deliveryCall[spi.MessagingInboxResult](t, beta.exec, "exec", "inbox", resume)
	if len(more.Messages) != 1 || more.Messages[0].ID != *next.MessageID || more.Messages[0].Body != second.Body || more.NextCursor == "" || more.NextCursor == page.NextCursor {
		t.Fatalf("resumed page: %+v", more)
	}
	foreign, err := spi.InvokeSingleton[spi.MessagingInboxParams, spi.MessagingInboxResult](t.Context(), alpha.ipc, spi.ContractAgentMessaging, "inbox", resume, spi.InvokeOptions{})
	if err != nil || foreign.OK || foreign.Error == nil || foreign.Error.Code != spi.ErrInvalidParams {
		t.Fatalf("foreign cursor: %v %+v", err, foreign)
	}

	wrong, owner := "alpha", "beta"
	ack := spi.MessagingAckParams{MessageID: *sent.MessageID, Identity: &wrong}
	rejected, err := spi.InvokeSingleton[spi.MessagingAckParams, spi.MessagingAckResult](t.Context(), beta.ipc, spi.ContractAgentMessaging, "ack", ack, spi.InvokeOptions{})
	if err != nil || rejected.OK || rejected.Error == nil || rejected.Error.Code != spi.ErrInvalidParams {
		t.Fatalf("mismatched acknowledgment: %v %+v", err, rejected)
	}
	pending := deliveryCall[spi.MessagingInboxResult](t, beta.ipc, "ipc", "inbox", spi.MessagingInboxParams{})
	if len(pending.Messages) != 2 {
		t.Fatalf("read or refused acknowledgment consumed a message: %+v", pending)
	}
	ack.Identity = &owner
	handled := deliveryCall[spi.MessagingAckResult](t, beta.exec, "exec", "ack", ack)
	if !handled.Acknowledged || handled.Status != spi.DispositionHandled || handled.MessageID != ack.MessageID {
		t.Fatalf("acknowledgment: %+v", handled)
	}
	remaining := deliveryCall[spi.MessagingInboxResult](t, beta.ipc, "ipc", "inbox", spi.MessagingInboxParams{})
	if len(remaining.Messages) != 1 || remaining.Messages[0].ID != *next.MessageID {
		t.Fatalf("IPC did not observe exec acknowledgment: %+v", remaining)
	}
	ack.MessageID = *next.MessageID
	handled = deliveryCall[spi.MessagingAckResult](t, beta.ipc, "ipc", "ack", ack)
	if !handled.Acknowledged || handled.Status != spi.DispositionHandled || handled.MessageID != ack.MessageID {
		t.Fatalf("IPC acknowledgment: %+v", handled)
	}
	drained := deliveryCall[spi.MessagingInboxResult](t, beta.exec, "exec", "inbox", spi.MessagingInboxParams{})
	if len(drained.Messages) != 0 {
		t.Fatalf("exec did not observe IPC acknowledgment: %+v", drained)
	}
}
