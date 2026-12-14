package extensions

import (
	"errors"
	"slices"
	"testing"
	"time"

	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

func TestHostCoverageRuntimeFallbacks(t *testing.T) {
	codec := wire.NewProtobufV2Codec()
	when := time.Date(2026, 12, 14, 10, 30, 0, 0, time.UTC)
	stamp := when.Format("2006-01-02T15:04:05.000Z")
	for _, data := range []string{"", "null", "broken", `{"session":"review"}`} {
		runtime := &agentbusv2.RuntimeEvent{Id: "notice", EventType: "opened", Tier: "app", DataJson: data}
		pb := &agentbusv2.BackboneEvent{V: 2, Source: "fixture", Cursor: "opaque", Body: &agentbusv2.BackboneEvent_Runtime{Runtime: runtime}}
		if data != "" {
			pb.Seq = 12
			pb.TsUnixNs = when.Add(time.Minute).UnixNano()
			runtime.Actor = "viewer"
		}
		raw, err := codec.MarshalBackboneEvent(pb)
		if err != nil {
			t.Fatal(err)
		}
		got, err := decodeNatsBackboneMsg(0, raw, when, "")
		if err != nil || got.Source != "fixture" || got.Kind != "runtime" || got.ID != "notice" || got.EventType != "opened" {
			t.Fatal(got, err)
		}
		if data == "" {
			if got.TS != stamp || got.Cursor != "opaque" || got.Actor != nil {
				t.Fatal(got)
			}
		} else if got.Seq == nil || *got.Seq != 12 || got.Actor == nil || *got.Actor != "viewer" || got.TS != "2026-12-14T10:31:00.000Z" {
			t.Fatal(got)
		}
		if data == `{"session":"review"}` {
			if got.Data["session"] != "review" {
				t.Fatal(got.Data)
			}
		} else if got.Data != nil {
			t.Fatal("unexpected runtime metadata", got.Data)
		}
	}
	if _, err := decodeNatsBackboneMsg(1, []byte("{"), when, "events"); err == nil {
		t.Fatal("invalid JSON accepted")
	}
	for _, raw := range []string{
		`{"kind":"post"}`, `{"kind":"post","envelope":null}`, `{"kind":"post","envelope":"bad"}`,
		`{"kind":"create"}`, `{"kind":"create","room":{}}`, `{"kind":"create","room":{"created_at":""}}`,
		`{"kind":"custom","value":true}`, `{"kind":"post","origin":{"extension":"demo"},"envelope":{"id":"ev"}}`,
	} {
		got, err := decodeNatsBackboneMsg(17, []byte(raw), when, "events")
		if err != nil || got.TS != stamp || got.Seq == nil || *got.Seq != 17 {
			t.Fatal(raw, got, err)
		}
		if got.Kind == "custom" && got.Data["value"] != true {
			t.Fatal(got)
		}
		if got.Envelope != nil && (got.Envelope.ID != "ev" || got.Origin["extension"] != "demo") {
			t.Fatal(got)
		}
	}
}

func TestHostCoverageSparseBackbone(t *testing.T) {
	client, src := liveStream(t, 12)
	for _, frame := range []string{"{", `{"kind":"create","room":{"name":"test"}}`, `{"kind":"archive","name":"test"}`} {
		if _, err := client.JS.Publish(src.paths.Events, []byte(frame)); err != nil {
			t.Fatal(err)
		}
	}
	events, err := src.ReadAfter(t.Context(), 0, 0)
	if err != nil || len(events) != 2 || *events[0].Seq != 2 || events[1].Name != "test" {
		t.Fatal(events, err)
	}
}

func TestHostCoverageOutboundOnlyLifecycle(t *testing.T) {
	ctx := t.Context()
	webhook, err := NewWebhookExtension(WebhookOptions{Name: "outgoing", URL: "https://events.example.org/post"})
	if err != nil {
		t.Fatal(err)
	}
	tap, err := NewWiretapExtension(WiretapOptions{Name: "capture"})
	if err != nil {
		t.Fatal(err)
	}
	fake, err := NewFakeExtension(FakeOptions{Name: "local"})
	if err != nil {
		t.Fatal(err)
	}
	for _, ext := range []Extension{webhook, tap, fake} {
		ec := ExtensionContext{Extension: ext.Name()}
		if ext.Capabilities().Ingest {
			t.Fatal("unexpected inbound capability", ext.Name())
		}
		if err := ext.Start(ctx, ec); err != nil {
			t.Fatal(err)
		}
		if err := ext.OnPause(ctx, ec); err != nil {
			t.Fatal(err)
		}
		poll, err := ext.PollInbound(ctx, ec)
		if err != nil || poll == nil || len(poll.Items) != 0 {
			t.Fatal(poll, err)
		}
		if err := ext.AckInbound(ctx, []InboundItem{{ID: "empty"}}, ec); err != nil {
			t.Fatal(err)
		}
		if err := ext.NackInbound(ctx, InboundItem{ID: "rejected"}, nil, ec); err != nil {
			t.Fatal(err)
		}
		if err := ext.OnResume(ctx, ec); err != nil {
			t.Fatal(err)
		}
		if err := ext.Stop(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if fake.PauseCount != 1 || fake.ResumeCount != 1 || len(fake.AckedInbound) != 0 || !slices.Equal(fake.NackedInbound, []string{"rejected:"}) {
		t.Fatal("unexpected lifecycle state")
	}
}

func TestHostCoverageBoundedDelivery(t *testing.T) {
	ctx := t.Context()
	ec := ExtensionContext{}
	var ids []string
	failure := errors.New("callback unavailable")
	sink, err := NewFakeExtension(FakeOptions{Mode: ModeTap, MaxEvents: 1, OnReceive: func(ev BackboneEvent) error {
		ids = append(ids, ev.ID)
		if ev.ID == "second" {
			return failure
		}
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"first", "second", "first"} {
		res, err := sink.OnEvent(ctx, BackboneEvent{Kind: "runtime", ID: id}, ec)
		if id == "second" && !errors.Is(err, failure) {
			t.Fatal(res, err)
		}
		if id == "first" && err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(ids, []string{"first", "second"}) || len(sink.Events) != 1 || sink.Events[0].ID != "second" {
		t.Fatal(ids, sink.Events)
	}
	loop := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "loop", "writer", "reader", "loop", "note", sink.Name())}
	if out, err := sink.OnEvent(ctx, loop, ec); err != nil || out["reason"] != "loop" {
		t.Fatal(out, err)
	}
}
