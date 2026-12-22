package adapters

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestSendDeadlineAllowsForMessageAdmission(t *testing.T) {
	for _, tc := range []struct {
		configured int
		op         string
		want       time.Duration
	}{
		{0, "history", 5 * time.Second},
		{0, "send", 30 * time.Second},
		{1200, "send", 1200 * time.Millisecond},
		{1200, "history", 1200 * time.Millisecond},
	} {
		ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", Config: natsutil.ClientConfig{TimeoutMS: tc.configured}})
		if err != nil {
			t.Fatal(err)
		}
		if got := ad.rpcTimeout(tc.op); got != tc.want {
			t.Errorf("%s with timeout_ms=%d waits %s, want %s", tc.op, tc.configured, got, tc.want)
		}
	}
}

func TestSendDistinguishesMissingAndSlowAuthority(t *testing.T) {
	url, stop := startAdapterTestNATS(t)
	t.Cleanup(stop)
	cfg := natsutil.ClientConfig{Servers: []string{url}, Namespace: "deadline", TimeoutMS: 900}
	paths, err := natsutil.Subjects(cfg.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	env, err := envelope.CreateEnvelope(envelope.CreateInput{From: "reader", To: "peer", Marker: "STATUS", Subject: "Review", Body: "The review is ready."})
	if err != nil {
		t.Fatal(err)
	}
	for _, codec := range []string{wireCodecProtobufV2, wireCodecJSONV1} {
		t.Run(codec, func(t *testing.T) {
			ad, err := NewNatsAdapter(NatsOptions{Agent: "reader", Config: cfg, WireCodec: codec})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ad.Close() })

			_, err = ad.Send(t.Context(), env, SendOptions{})
			if !buserr.HasCode(err, "nats_unavailable") || !strings.Contains(err.Error(), "no NATS authority is running") {
				t.Fatalf("missing authority: %v", err)
			}

			peer, err := nats.Connect(url)
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			budget := make(chan string, 1)
			if _, err := peer.Subscribe(paths.RPC+"*", func(m *nats.Msg) {
				select {
				case budget <- m.Header.Get(natsutil.HeaderRPCTimeoutMS):
				default:
				}
			}); err != nil {
				t.Fatal(err)
			}
			if err := peer.Flush(); err != nil {
				t.Fatal(err)
			}
			_, err = ad.Send(t.Context(), env, SendOptions{})
			if !buserr.HasCode(err, "nats_unavailable") || !strings.Contains(err.Error(), "may still be delivered") {
				t.Fatalf("slow authority: %v", err)
			}
			if ms, err := strconv.Atoi(<-budget); err != nil || ms <= 0 || ms > 900 {
				t.Fatalf("request carried deadline %d (%v)", ms, err)
			}
		})
	}
}
