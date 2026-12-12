package bus

import (
	"testing"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/router"
)

func TestRecoveredMentionsRequireFreshAdmission(t *testing.T) {
	ctx := t.Context()
	f := newAttentionRoom(t)
	reader := f.join(memberOptions{principal: "reader"})
	result, err := f.owner.SendTyped(ctx, SendOptions{
		To: attentionRoom, Room: attentionRoom, Marker: "QUESTION", Subject: "Review",
		Body: "Please review.", Responders: []string{reader.Endpoint},
	})
	if err != nil {
		t.Fatal(err)
	}
	valid := result.Envelope
	passive := router.New(router.Options{Adapters: reader.Router.Adapters, Routes: reader.Router.Routes,
		Self: reader.Endpoint, State: reader.State, RawConfig: reader.Router.RawConfig})
	for _, peek := range []bool{false, true} {
		batch, err := passive.Receive(ctx, router.ReceiveFilter{DryRun: peek})
		if err != nil || len(batch.Messages) != 0 || len(batch.Rejected) != 1 || batch.Rejected[0].Reason != "verification_unavailable" {
			t.Fatalf("sessionless read: %+v, %v", batch, err)
		}
		if floor, err := reader.State.Floor(ctx, reader.Endpoint, "local"); err != nil || floor != "" {
			t.Fatalf("sessionless read skipped a pending mention: %s, %v", floor, err)
		}
	}
	// Simulate the old invalid_attention decision for a mix of valid and
	// invalid messages. Even a peek must repeat the full admission pipeline.
	for _, id := range []string{valid.ID, "unsigned", "tampered", "malformed"} {
		if ok, err := reader.State.MarkHandled(ctx, reader.Endpoint, id, "rejected:invalid_attention"); err != nil || !ok {
			t.Fatalf("expected an unclaimed disposition: %s, %v", id, err)
		}
		if id == valid.ID {
			continue
		}
		post := valid.Clone()
		post.ID = id
		switch id {
		case "unsigned":
			post.SessionAuth = nil
		case "tampered":
			post.Body = "Changed after signing."
		case "malformed":
			post.Refs = []string{"urn:agent-bus:attention:v1?mention="}
		}
		if _, err := f.owner.Router.Adapters["local"].Send(ctx, post, adapters.SendOptions{Recipients: []string{reader.Endpoint}}); err != nil {
			t.Fatal(err)
		}
	}
	batch, err := reader.Router.Receive(ctx, router.ReceiveFilter{DryRun: true})
	if err != nil || len(batch.Messages) != 1 || len(batch.Rejected) != 3 {
		t.Fatalf("expected one admitted post: %+v, %v", batch, err)
	}
	got := batch.Messages[0]
	if got.Envelope.ID != valid.ID || !got.SignatureVerified || !got.Mentioned || !got.ReplyRequested || got.Handled {
		t.Fatal("did not recover the original signed request")
	}
	if err := reader.Router.MarkHandled(ctx, batch.Messages); err != nil {
		t.Fatal(err)
	}
	batch, err = reader.Router.Receive(ctx, router.ReceiveFilter{})
	if err != nil || len(batch.Messages) != 0 || len(batch.Rejected) != 3 {
		t.Fatalf("unexpected replay after acknowledgement: %+v %v", batch, err)
	}
}
