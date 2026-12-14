package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestCLINatsServeRespondsAndStopsWithContext(t *testing.T) {
	for _, supervise := range []bool{false, true} {
		mode := "authority-only"
		if supervise {
			mode = "with-supervisor"
		}
		t.Run(mode, func(t *testing.T) {
			broker, stop := startEmbeddedTestNats(t)
			t.Cleanup(stop)
			// Keep the local route so the CLI can start an authority before the
			// first client needs it. Its NATS adapter is a separate control plane.
			f := newAdminFixture(t, map[string]map[string]any{
				"local": {"type": "local"},
				"nats":  {"type": "nats", "servers": []string{broker}, "namespace": "configured", "provision": true},
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			const namespace = "isolated-serve"
			args := []string{"nats", "serve", "nats", "--namespace", namespace}
			if !supervise {
				args = append(args, "--no-extensions")
			}

			var stderr bytes.Buffer
			done := make(chan int, 1)
			go func() {
				done <- Run(ctx, args, Runtime{
					CWD: f.Root, Env: f.Env, Stderr: &stderr,
					Stdout: &bytes.Buffer{}, Stdin: strings.NewReader(""),
				})
			}()
			awaitExit := true
			defer func() {
				cancel()
				if awaitExit {
					select {
					case <-done:
					case <-time.After(5 * time.Second):
						t.Error("authority did not drain")
					}
				}
			}()

			js, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{broker}, Namespace: namespace}, f.Env)
			if err != nil {
				t.Fatal(err)
			}
			defer js.Close()
			ready := false
			for !ready {
				select {
				case code := <-done:
					awaitExit = false
					t.Fatalf("authority exited before accepting requests: %d (%s)", code, stderr.String())
				case <-ctx.Done():
					t.Fatal("authority did not accept requests before its deadline")
				default:
				}
				probe, stopProbe := context.WithTimeout(ctx, 200*time.Millisecond)
				subject := namespace + ".rpc." + natsutil.AgentToken("reviewer")
				reply, err := js.Conn.RequestWithContext(probe, subject, []byte(`{"v":1,"op":"health","input":{}}`))
				stopProbe()
				if err != nil {
					select {
					case <-ctx.Done():
					case <-time.After(20 * time.Millisecond):
					}
					continue
				}
				var frame struct {
					Result struct {
						OK        bool   `json:"ok"`
						Namespace string `json:"namespace"`
					} `json:"result"`
				}
				if err := json.Unmarshal(reply.Data, &frame); err != nil || !frame.Result.OK || frame.Result.Namespace != namespace {
					t.Fatalf("invalid health reply from local authority: %s (%v)", reply.Data, err)
				}
				ready = true
			}
			cancel()
			select {
			case code := <-done:
				awaitExit = false
				if code != ExitOK {
					t.Fatalf("authority did not exit cleanly after cancel: %d (%s)", code, stderr.String())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("authority did not finish draining")
			}
		})
	}
}
