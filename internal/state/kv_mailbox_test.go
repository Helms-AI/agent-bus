package state

import (
	"slices"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestJetStreamMailboxPersistsAckQueueAndDispositionFlagsAcrossHandles(t *testing.T) {
	ctx := t.Context()
	server, err := natsserver.NewServer(&natsserver.Options{
		Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(),
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Start()
	t.Cleanup(server.Shutdown)
	if !server.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker failed to start")
	}
	open := func(create bool) *KVState {
		t.Helper()
		client, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{Servers: []string{server.ClientURL()}, Namespace: "mailbox-test"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(client.Close)
		rows, err := NewNatsKVRows(client, "MAILBOX_TEST", create)
		if err != nil {
			t.Fatal(err)
		}
		return NewKVState(rows, "reader", NewFileState(t.TempDir()))
	}
	first := open(true)
	second := open(false)
	if err := first.SetFloor(ctx, "reader", "nats", "0000000000000005"); err != nil {
		t.Fatal(err)
	}
	if err := second.AdvanceFloor(ctx, "reader", "nats", "", "0000000000000002"); err != nil {
		t.Fatal(err)
	}
	if floor, err := second.Floor(ctx, "reader", "nats"); err != nil || floor != "0000000000000005" {
		t.Fatalf("persisted cursor regressed: %q (%v)", floor, err)
	}

	const id = "ack-review"
	acked, err := first.QueueAck(ctx, "reader", id, map[string]any{"id": id, "thread": "original"})
	if !acked || err != nil {
		t.Fatalf("initial queue entry was not accepted: %t (%v)", acked, err)
	}
	acked, err = second.QueueAck(ctx, "reader", id, map[string]any{"id": id, "thread": "replacement"})
	if acked || err != nil {
		t.Fatalf("queue retry replaced immutable pending intent: %t (%v)", acked, err)
	}
	pending, err := second.PendingAcks(ctx, "reader")
	if err != nil || len(pending) != 1 || pending[0]["id"] != id || pending[0]["thread"] != "original" {
		t.Fatalf("pending ACK did not survive a fresh handle: %+v (%v)", pending, err)
	}
	if err := second.RemoveAck(ctx, "other", id); !buserr.HasCode(err, "mailbox_identity") {
		t.Fatalf("another mailbox could remove an ACK: %v", err)
	}
	if err := second.RemoveAck(ctx, "reader", id); err != nil {
		t.Fatal(err)
	}
	if pending, err := first.PendingAcks(ctx, "reader"); err != nil || len(pending) != 0 {
		t.Fatalf("successful removal not visible to the other handle: %+v (%v)", pending, err)
	}

	updated := make([]bool, 0, 8)
	for _, op := range []func() (bool, error){
		func() (bool, error) { return first.MarkAnnounced(ctx, "reader", id) },
		func() (bool, error) { return second.MarkAnnounced(ctx, "reader", id) },
		func() (bool, error) { return first.MarkTimedOut(ctx, "reader", id) },
		func() (bool, error) { return second.MarkTimedOut(ctx, "reader", id) },
		func() (bool, error) { return first.MarkReceipted(ctx, "reader", id) },
		func() (bool, error) { return second.MarkReceipted(ctx, "reader", id) },
		func() (bool, error) { return first.Once(ctx, "notify/"+id) },
		func() (bool, error) { return second.Once(ctx, "notify/"+id) },
	} {
		changed, err := op()
		if err != nil {
			t.Fatal(err)
		}
		updated = append(updated, changed)
	}
	if !slices.Equal(updated, []bool{true, false, true, false, true, false, true, false}) {
		t.Fatalf("mailbox flags did not stay independent and idempotent: %v", updated)
	}
	if announced, err := second.IsAnnounced(ctx, "reader", id); err != nil || !announced {
		t.Fatalf("persisted announcement was not visible: %t (%v)", announced, err)
	}
	if receipted, err := second.IsReceipted(ctx, "reader", id); err != nil || !receipted {
		t.Fatalf("persisted receipt was not visible: %t (%v)", receipted, err)
	}
}
