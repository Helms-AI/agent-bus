package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestCLINatsServeKeepsAuthorityAvailableWhenStaticExtensionIsInvalid(t *testing.T) {
	broker, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	const namespace = "static-fault-fixture"
	document := fmt.Sprintf(`{
	  "agent":"reviewer","root":%q,"routes":["local"],"rooms":{"admins":["reviewer"]},
	  "adapters":{"local":{"type":"local"},"nats":{"servers":[%q],"namespace":%q,"provision":true}},
	  "extensions":{"healthy":{"type":"fake","mode":"replicate"},"invalid":{"type":"missing-fixture-driver"}}
	}`, f.Root, broker, namespace)
	if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(document), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var logs bytes.Buffer
	exit := make(chan int, 1)
	go func() {
		exit <- Run(ctx, []string{"nats", "serve", "nats"}, Runtime{
			CWD: f.Root, Env: f.Env, Stdin: strings.NewReader(""), Stdout: &bytes.Buffer{}, Stderr: &logs,
		})
	}()
	reaped := false
	defer func() {
		cancel()
		if !reaped {
			select {
			case <-exit:
			case <-time.After(5 * time.Second):
				t.Error("authority cleanup did not exit")
			}
		}
	}()

	js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{broker}, Namespace: namespace}, f.Env)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	subjects, err := natsutil.Subjects(namespace)
	if err != nil {
		t.Fatal(err)
	}
	for {
		select {
		case code := <-exit:
			reaped = true
			t.Fatalf("one extension prevented authority readiness: code=%d logs=%q", code, logs.String())
		case <-ctx.Done():
			t.Fatal("authority did not begin serving before timeout")
		default:
		}
		request, stopProbe := context.WithTimeout(ctx, 150*time.Millisecond)
		result, err := js.Conn.RequestWithContext(request, subjects.RPC+natsutil.AgentToken("reviewer"),
			[]byte(`{"v":1,"op":"health","input":{}}`))
		stopProbe()
		if err == nil {
			if !strings.Contains(string(result.Data), `"ok":true`) ||
				!strings.Contains(string(result.Data), `"namespace":"`+namespace+`"`) {
				t.Fatalf("authority health response was not live and scoped: %s", result.Data)
			}
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(20 * time.Millisecond):
		}
	}
	cancel()
	select {
	case code := <-exit:
		reaped = true
		if code != ExitOK || !strings.Contains(logs.String(), "skipped extension invalid") ||
			!strings.Contains(logs.String(), "missing-fixture-driver") || strings.Contains(logs.String(), "skipped extension healthy") {
			t.Fatalf("static extension isolation or shutdown failed: code=%d logs=%q", code, logs.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not stop after its context was canceled")
	}
}
