package spi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestSessionProofMatchesTypeScriptEscaping(t *testing.T) {
	key := strings.Repeat("d4", 32)
	trace := "2000000000000_" + strings.Repeat("a", 32)
	const content = "A & B < C > D \u2028\u2029 https://example.org/query?a=1&b=2"
	const compact = `{"to":"beta","body":"A \u0026 B \u003c C \u003e D \u2028\u2029 https://example.org/query?a=1\u0026b=2"}`
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(ContractAgentMessaging + "\nsend\n" + trace + "\n" + compact))
	want := hex.EncodeToString(mac.Sum(nil))
	request := WireRequestEnvelope{
		Contract: ContractAgentMessaging, Op: "send",
		Context: WireRequestContext{TraceID: trace, SessionBinding: want},
		Params:  json.RawMessage(`{"to":"beta","body":"` + content + `"}`),
	}
	guard := sessionGuard{key: key, seen: make(map[string]int64)}
	if err := guard.check(request, 2000000000000); err != nil {
		t.Fatal(err)
	}
	var params MessagingSendParams
	if err := json.Unmarshal(request.Params, &params); err != nil || params.Body != content {
		t.Fatal("proof verification changed the message")
	}
	encoded, err := json.Marshal(params)
	if err != nil || string(encoded) != compact || hex.EncodeToString(proof(key, request.Contract, request.Op, trace, encoded)) != want {
		t.Fatal("Go sender did not match the TypeScript proof")
	}
}

func TestSessionBindingIsPrivateFreshAndSingleUse(t *testing.T) {
	env := map[string]string{bindingEnv: strings.Repeat("d5", 32), "HARNESS_SPI_HOME": t.TempDir()}
	desc := BuildAgentMessagingDescriptor(AgentMessagingDescriptorOptions{SocketPath: "base", Command: "test"})
	in := TransportInvokeInput{Descriptor: desc, Op: "send", Params: json.RawMessage(`{"to":"peer","body":"hello"}`), Env: env}
	signSessionRequest(&in)
	guard := sessionGuard{key: env[bindingEnv], seen: make(map[string]int64)}
	req := WireRequestEnvelope{Contract: desc.Contract, Op: in.Op, Params: in.Params, Context: in.Context}
	now := time.Now().UnixMilli()
	bad := req
	bad.Params = json.RawMessage(`{"to":"peer","body":"changed"}`)
	if guard.check(bad, now) == nil || guard.check(req, now+2*sessionSkew) == nil {
		t.Fatal("accepted wrong payload or stale request")
	}
	if err := guard.check(req, now); err != nil {
		t.Fatal(err)
	}
	if err := guard.check(req, now); err == nil || err.Code != ErrPermissionDenied {
		t.Fatal("accepted replay")
	}
	path, err := SessionSocket("base", env)
	if err != nil || strings.Contains(path, env[bindingEnv]) {
		t.Fatal("invalid socket path")
	}
	if _, err := SessionSocket("base", nil); err == nil {
		t.Fatal("accepted unbound socket")
	}
	raw, _ := json.Marshal(req)
	if strings.Contains(string(raw), env[bindingEnv]) {
		t.Fatal("exposed binding on wire")
	}
	desc.Transports.Exec.Env = env
	if _, err := RegisterProvider(desc, env); err == nil {
		t.Fatal("wrote session key into provider registry")
	}
}

type sessionTestDriver struct {
	kind  string
	out   RawWireResponse
	calls int
}

func (d *sessionTestDriver) Kind() string                    { return d.kind }
func (d *sessionTestDriver) RequiresStrictPermissions() bool { return false }
func (d *sessionTestDriver) Invoke(context.Context, TransportInvokeInput) RawWireResponse {
	d.calls++
	return d.out
}

func TestMessagingFallbackStopsAtDispatch(t *testing.T) {
	desc := BuildAgentMessagingDescriptor(AgentMessagingDescriptorOptions{SocketPath: "base", Command: "test"})
	c := NewContainer(ContainerOptions{Env: map[string]string{"HOME": t.TempDir()}})
	first := &sessionTestDriver{kind: "ipc", out: RawWireResponse{Error: &WireError{Code: ErrTimeout, Retryable: true}}}
	second := &sessionTestDriver{kind: "exec", out: RawWireResponse{OK: true}}
	c.UseTransport(first)
	c.UseTransport(second)
	run := func(op string) RawWireResponse {
		out, _ := c.invokeSelected(t.Context(), SelectedProvider{Descriptor: desc}, op, json.RawMessage("{}"), InvokeOptions{})
		return out
	}
	for _, op := range []string{"send", "ack", "ask", "reply", "future-write"} {
		r := run(op)
		if r.OK || r.Error == nil || r.Error.Retryable || second.calls != 0 {
			t.Fatalf("ambiguous %s retried", op)
		}
	}
	if !first.out.Error.Retryable {
		t.Fatal("mutated the driver's original error")
	}
	first.out = RawWireResponse{Error: &WireError{Code: ErrPermissionDenied}}
	if run("inbox").OK || second.calls != 0 {
		t.Fatal("read bypassed permission denial")
	}
	first.out = RawWireResponse{Error: &WireError{Code: ErrTimeout, Retryable: true}}
	if !run("inbox").OK {
		t.Fatal("read did not retry")
	}
	first.out.beforeDispatch = true
	if !run("send").OK {
		t.Fatal("pre-connect fallback blocked")
	}
	first.out = RawWireResponse{Error: &WireError{Code: errSessionMismatch}}
	if !run("send").OK || second.calls != 3 {
		t.Fatal("safe failure did not fall back")
	}
}
