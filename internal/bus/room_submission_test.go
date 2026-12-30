package bus

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/router"
)

type unavailableRoomSender struct {
	adapters.Adapter
	adapters.RoomCapable
}

type interceptedSentHistory struct {
	adapters.Adapter
	adapters.RoomCapable
	adapters.RoomHistoryCapable
	actor     string
	afterRead func(*adapters.HistoryRow)
}

func (h *interceptedSentHistory) Agent() string { return h.actor }

func (h *interceptedSentHistory) RoomHistory(ctx context.Context, query adapters.RoomHistoryQuery) (*adapters.RoomHistoryPage, error) {
	page, err := h.RoomHistoryCapable.RoomHistory(ctx, query)
	if err == nil && len(page.Rows) > 0 {
		h.afterRead(&page.Rows[len(page.Rows)-1])
	}
	return page, err
}

func TestRoomSentRechecksAuthorityAfterRead(t *testing.T) {
	ctx := t.Context()
	owner, peer := conversationPeers(t, true)
	sender, err := Open(ctx, OpenOptions{CWD: owner.opts.CWD, Env: owner.opts.Env, NeedProtocol: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	guest, err := peer.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	query := router.SentRoomQuery{Room: "review", Limit: 1}
	private := true
	if _, err := sender.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: query.Room}, &private); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Router.Rooms.Invite(ctx, query.Room, []string{guest.Endpoint}); err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Router.Rooms.Join(ctx, query.Room); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.SendTyped(ctx, SendOptions{Room: query.Room, To: query.Room, Marker: "PROGRESS", Subject: "Update", Body: "The check passed.", Needs: "none"}); err != nil {
		t.Fatal(err)
	}
	r := sender.Router
	ad := r.Adapters["nats"]
	h := &interceptedSentHistory{ad, ad.(adapters.RoomCapable), ad.(adapters.RoomHistoryCapable), sender.Endpoint, func(*adapters.HistoryRow) {}}
	r.Adapters["nats"] = h
	if page, err := r.RoomSent(ctx, query); err != nil || len(page.Posts) != 1 {
		t.Fatalf("signed note unavailable: %v", err)
	}
	for _, alter := range []func(*adapters.HistoryRow){
		func(row *adapters.HistoryRow) { row.Envelope.Body = "Changed." },
		func(row *adapters.HistoryRow) { row.Envelope.SessionAuth = nil },
		func(row *adapters.HistoryRow) { row.Envelope.SessionAuth.ID = guest.Router.Identity.ID },
	} {
		h.afterRead = alter
		if page, err := r.RoomSent(ctx, query); err != nil || len(page.Posts) != 0 {
			t.Errorf("unverified note returned: %v", err)
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*adapters.HistoryRow)
	}{
		{"cursor", func(row *adapters.HistoryRow) { row.Cursor = "not-canonical" }},
		{"actor", func(*adapters.HistoryRow) { h.actor = guest.Endpoint }},
		{"paused", func(*adapters.HistoryRow) {
			if err := sender.State.SetPaused(ctx, "nats", true); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		h.actor, h.afterRead = sender.Endpoint, tc.change
		if page, err := r.RoomSent(ctx, query); !buserr.HasCode(err, "forbidden") || len(page.Posts) != 0 {
			t.Errorf("returned page after %s change: %v", tc.name, err)
		}
	}
}

func (unavailableRoomSender) Send(context.Context, *envelope.Envelope, adapters.SendOptions) (*adapters.SendReceipt, error) {
	return nil, buserr.New("network", "test transport unavailable")
}

// The authority committed the post but the calling process stopped before
// persisting the destination receipt. Reconcile from the signed history only.
func TestRoomSubmissionStatusNATSCommitWithoutReceipt(t *testing.T) {
	ctx := t.Context()
	owner, peer := conversationPeers(t, true)
	sender, err := owner.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer sender.Close()
	guest, err := peer.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer guest.Close()
	note := router.RoomNoteSubmission{Room: "review", To: "review", Marker: "PROGRESS", Subject: "Update", Body: "The check passed.", Needs: "none", SubmissionID: "committed"}
	if _, err := sender.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: note.Room}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := sender.Router.Rooms.Invite(ctx, note.Room, []string{guest.Endpoint}); err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Router.Rooms.Join(ctx, note.Room); err != nil {
		t.Fatal(err)
	}
	sent, err := sender.SendTyped(ctx, SendOptions{Room: note.Room, To: note.To, Marker: note.Marker, Subject: note.Subject, Body: note.Body, Needs: note.Needs, SubmissionID: note.SubmissionID})
	if err != nil || len(sent.Receipts) != 1 || !slices.Equal(sent.Receipts[0].Delivered, []string{guest.Endpoint}) {
		t.Fatalf("initial send: %v", err)
	}
	opts := OpenOptions{CWD: owner.opts.CWD, Env: owner.opts.Env}
	if _, err := RoomSubmissionStatus(ctx, opts, note); err != nil {
		t.Fatalf("stored NATS receipt: %v", err)
	}
	// A second note with exactly the same content and no commit must
	// never borrow the first post's history entry or replay the send.
	unsent := note
	unsent.SubmissionID = "never-committed"
	ad := sender.Router.Adapters["nats"]
	sender.Router.Adapters["nats"] = unavailableRoomSender{ad, ad.(adapters.RoomCapable)}
	_, err = sender.SendTyped(ctx, SendOptions{Room: note.Room, To: note.To, Marker: note.Marker, Subject: note.Subject, Body: note.Body, Needs: note.Needs, SubmissionID: unsent.SubmissionID})
	sender.Router.Adapters["nats"] = ad
	if !buserr.HasCode(err, "network") {
		t.Fatalf("send should have failed before commit: %v", err)
	}
	if _, err := RoomSubmissionStatus(ctx, opts, unsent); err == nil {
		t.Fatal("mismatched post ID confirmed")
	}
	if err := sender.State.SetPaused(ctx, "nats", true); err != nil {
		t.Fatal(err)
	}
	if _, err := RoomSubmissionStatus(ctx, opts, note); err == nil {
		t.Error("paused route returned a receipt")
	}
	if err := sender.State.SetPaused(ctx, "nats", false); err != nil {
		t.Fatal(err)
	}
	mailboxConfig := sender.Config.Raw["mailbox"].(map[string]any)
	js, release, err := sender.Pool.Acquire(ctx, natsutil.ClientConfigFromMap(mailboxConfig), sender.Env)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	bucket := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, sender.Endpoint).Mailbox
	kv, err := js.JS.KeyValue(bucket)
	if err != nil {
		t.Fatal(err)
	}
	key := "submissions." + crypto.SHA256Hex([]byte(note.SubmissionID))
	row, err := kv.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(row.Value(), &record); err != nil {
		t.Fatal(err)
	}
	delete(record, "destinations")
	data, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	revision, err := kv.Update(key, data, row.Revision())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		got, err := RoomSubmissionStatus(ctx, opts, note)
		if err != nil {
			t.Fatalf("recover confirmed post after lost receipt: %v", err)
		}
		if got.result.Envelope.ID != sent.Envelope.ID || len(got.result.Receipts) != 1 || got.result.Receipts[0].Ref != sent.Receipts[0].Ref || !slices.Equal(got.result.Receipts[0].Delivered, sent.Receipts[0].Delivered) {
			t.Fatal("lookup changed committed result")
		}
	}
	after, err := kv.Get(key)
	if err != nil || after.Revision() != revision {
		t.Fatal("status rewrote outbox")
	}
	page, err := sender.Router.Rooms.History(ctx, adapters.RoomHistoryQuery{Room: note.Room})
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, row := range page.Rows {
		if row.Envelope != nil && row.Envelope.Subject == note.Subject {
			count++
		}
	}
	if count != 1 {
		t.Fatal("lookup replayed post")
	}
}
