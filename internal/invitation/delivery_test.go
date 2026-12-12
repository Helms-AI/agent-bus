package invitation

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const inviteText = `{"version":"agent-bus/invite/v1","server":"tls://broker.example.test:4222","namespace":"agent-bus","room":"development"}`

type testCarrier struct {
	calls   atomic.Int64
	failure error
}

func (c *testCarrier) ValidateRecipient(to string) error {
	if to != "member" {
		return errors.New("unknown member")
	}
	return nil
}

func (c *testCarrier) Deliver(_ context.Context, msg Message) (Receipt, error) {
	c.calls.Add(1)
	if msg.Recipient != "member" || !strings.Contains(msg.Text, inviteText) ||
		!strings.Contains(msg.Text, "agent-bus version") || !strings.Contains(msg.Text, "2.10.0 or later") {
		return Receipt{}, errors.New("message changed")
	}
	return Receipt{ID: "receipt"}, c.failure
}

func TestDispatchBindsAndConsumesOnce(t *testing.T) {
	carrier := new(testCarrier)
	dispatcher := NewDispatcher(map[string]Carrier{"test": carrier})
	args := PrepareOptions{Invitation: inviteText, Via: "test", Recipient: "member"}
	preview, err := dispatcher.Prepare(t.Context(), args)
	if err != nil || preview.Sent || preview.PreviewID == "" || preview.AccessGranted || carrier.calls.Load() != 0 {
		t.Fatalf("unexpected preview %+v, %v", preview, err)
	}
	opts := SendOptions{PreviewID: preview.PreviewID, Recipient: args.Recipient}
	if _, err := dispatcher.Send(t.Context(), opts); err == nil {
		t.Fatal("missing confirmation accepted")
	}
	opts.Confirm = true
	other := opts
	other.Recipient = "another"
	if _, err := dispatcher.Send(t.Context(), other); err == nil {
		t.Fatal("changed destination accepted")
	}
	if _, err := NewDispatcher(map[string]Carrier{"test": carrier}).Send(t.Context(), opts); err == nil {
		t.Fatal("another connection reused the preview")
	}
	var success atomic.Int64
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			sent, err := dispatcher.Send(t.Context(), opts)
			if err == nil && sent.Sent && !sent.AccessGranted && sent.Receipt.ID == "receipt" {
				success.Add(1)
			}
		})
	}
	wg.Wait()
	if success.Load() != 1 || carrier.calls.Load() != 1 {
		t.Fatal("expected exactly one confirmed send")
	}
}

func TestDeliveryExpiryAndUnknownOutcomes(t *testing.T) {
	now := time.Now()
	carrier := &testCarrier{failure: errors.New("unknown outcome")}
	d := NewDispatcher(map[string]Carrier{"test": carrier})
	d.now = func() time.Time { return now }
	opts := PrepareOptions{Invitation: inviteText, Via: "test", Recipient: "member"}
	prepare := func() SendOptions {
		p, err := d.Prepare(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		return SendOptions{PreviewID: p.PreviewID, Recipient: p.Recipient, Confirm: true}
	}
	send := prepare()
	now = now.Add(previewWindow)
	if _, err := d.Send(t.Context(), send); err == nil || carrier.calls.Load() != 0 {
		t.Fatal("accepted expired send")
	}
	send = prepare()
	for range 2 {
		if _, err := d.Send(t.Context(), send); err == nil {
			t.Fatal("missing failure")
		}
	}
	if carrier.calls.Load() != 1 {
		t.Fatal("retried after ambiguous delivery")
	}
	for range previewLimit {
		prepare()
	}
	if _, err := d.Prepare(t.Context(), opts); err == nil {
		t.Fatal("unbounded previews")
	}
	now = now.Add(previewWindow)
	prepare()
}

func TestRejectUnsafeInvitationDelivery(t *testing.T) {
	d := NewDispatcher(map[string]Carrier{"test": new(testCarrier)})
	for _, opts := range []PrepareOptions{
		{Via: "test", Recipient: "member", Invitation: strings.Replace(inviteText, "broker.", "name@broker.", 1)},
		{Via: "test", Recipient: "member", Invitation: strings.Replace(inviteText, `,"room":"development"`, "", 1)},
		{Via: "test", Recipient: "member", Invitation: strings.Replace(inviteText, "}", `,"extra":"secret"}`, 1)},
		{Via: Copy, Recipient: "member", Invitation: inviteText},
		{Via: Connector, Invitation: inviteText},
		{Via: "unknown", Invitation: inviteText},
		{Via: "test", Recipient: "another", Invitation: inviteText},
	} {
		if _, err := d.Prepare(t.Context(), opts); err == nil {
			t.Errorf("accepted %+v", opts)
		}
	}
}
