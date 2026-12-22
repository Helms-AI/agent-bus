package authority

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

// registerSlowScanner installs a DLP provider that never answers within its own deadline.
func registerSlowScanner(t *testing.T) map[string]string {
	t.Helper()
	env := map[string]string{"HARNESS_SPI_HOME": t.TempDir(), "PATH": "/usr/bin:/bin"}
	desc := spi.BuildDLPSanitizerDescriptor(spi.DescriptorOptions{Command: "/bin/sh", Args: []string{"-c", "exec sleep 30"}, HealthPath: "/bin/sh"})
	desc.ID = "slow-scanner"
	desc.Exec.TimeoutMs = 20_000
	if _, err := spi.RegisterProvider(desc, env); err != nil {
		t.Fatal(err)
	}
	return env
}

func eventStreamSequence(t *testing.T, js *natsutil.JSClient, stream string) uint64 {
	t.Helper()
	info, err := js.JS.StreamInfo(stream)
	if err != nil {
		t.Fatal(err)
	}
	return info.State.LastSeq
}

func TestSlowScannerIsRefusedBeforeTheClientGivesUp(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()
	ctx := t.Context()
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "slowscan", Provision: true}
	js, err := natsutil.OpenJetStream(ctx, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	auth, stop := startAuthorityHelper(t, ctx, js, Options{Client: cfg, Env: registerSlowScanner(t), Provision: true})
	defer stop()

	cfg.TimeoutMS = 2500
	ad, err := adapters.NewNatsAdapter(adapters.NatsOptions{Agent: "sender", Config: cfg})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ad.Close() }()
	env, err := envelope.CreateEnvelope(envelope.CreateInput{From: "sender", To: "reader", Marker: "STATUS", Subject: "Review", Body: "The review is ready."})
	if err != nil {
		t.Fatal(err)
	}

	_, err = ad.Send(ctx, env, adapters.SendOptions{Recipients: []string{"reader"}})
	if !buserr.HasCode(err, "dlp_unavailable") || !buserr.Classify(err).Retryable {
		t.Fatalf("want a retryable dlp_unavailable reply before the client deadline, got %v", err)
	}
	// A definite refusal must stay a refusal.
	auth.inFlight.Wait()
	if seq := eventStreamSequence(t, js, auth.Paths().Stream); seq != 0 {
		t.Fatalf("refused message was committed at sequence %d", seq)
	}
}

func TestAdmissionBudgetFollowsTheClientDeadline(t *testing.T) {
	for _, tc := range []struct {
		name, header string
		want         time.Duration
	}{
		{"older client", "", 4 * time.Second},
		{"malformed", "soon", 4 * time.Second},
		{"negative", "-5", 4 * time.Second},
		{"current default", "30000", 29 * time.Second},
		{"short", "2000", 1500 * time.Millisecond},
		{"capped", "86400000", maxAdmissionBudget},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := nats.Header{}
			if tc.header != "" {
				h.Set(natsutil.HeaderRPCTimeoutMS, tc.header)
			}
			if got := admissionBudget(h); got != tc.want {
				t.Fatalf("budget %s, want %s", got, tc.want)
			}
		})
	}
}

func TestExpiredAdmissionNeverPublishes(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "expired", Provision: true}
	js, err := natsutil.OpenJetStream(t.Context(), cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer js.Close()
	auth, stop := startAuthorityHelper(t, t.Context(), js, Options{Client: cfg, Env: map[string]string{"HARNESS_SPI_HOME": t.TempDir()}, Provision: true})
	defer stop()
	env, err := envelope.CreateEnvelope(envelope.CreateInput{From: "sender", To: "reader", Marker: "STATUS", Subject: "Review", Body: "The review is ready."})
	if err != nil {
		t.Fatal(err)
	}
	ctx := withAdmissionDeadline(context.Background(), time.Now().Add(-time.Second))
	if _, _, _, err := auth.execSend(ctx, "sender", *env, []string{"reader"}, true, false); !buserr.HasCode(err, "timeout") {
		t.Fatalf("want timeout, got %v", err)
	}
	if seq := eventStreamSequence(t, js, auth.Paths().Stream); seq != 0 {
		raw, _ := json.Marshal(env)
		t.Fatalf("expired message was committed: %s", raw)
	}
}
