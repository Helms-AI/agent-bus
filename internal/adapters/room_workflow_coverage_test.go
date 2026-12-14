package adapters

import (
	"crypto/rand"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type roomFixtureAdapter interface {
	Adapter
	RoomCapable
}

func TestOfflineAdaptersRoomMetadataAndMembershipLifecycle(t *testing.T) {
	ctx := t.Context()
	hub := NewFakeHub()
	root := t.TempDir()
	for _, tc := range []struct {
		name string
		open func(string) roomFixtureAdapter
	}{
		{"fake", func(agent string) roomFixtureAdapter { return NewFakeAdapter(FakeOptions{Agent: agent, Hub: hub}) }},
		{"local", func(agent string) roomFixtureAdapter {
			ad, err := NewLocalAdapter(LocalOptions{Root: root, Agent: agent})
			if err != nil {
				t.Fatal(err)
			}
			return ad
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner, guest := tc.open("owner"), tc.open("guest")
			for _, ad := range []Adapter{owner, guest} {
				t.Cleanup(func() {
					if err := ad.Close(); err != nil {
						t.Error(err)
					}
				})
			}
			if owner.Type() != tc.name || owner.Name() != tc.name || owner.Principal() != "owner" || !owner.Capabilities().PrivateRooms {
				t.Fatalf("unexpected adapter descriptor: %s %s %s %+v", owner.Type(), owner.Name(), owner.Principal(), owner.Capabilities())
			}
			if health, err := owner.Health(ctx); err != nil || health["ok"] != true {
				t.Fatalf("fixture health = %+v (%v)", health, err)
			}
			if specs := owner.CredentialSpec(); len(specs) != 0 {
				t.Fatalf("offline fixture unexpectedly requires credentials: %+v", specs)
			}
			if issue, err := owner.Issue("owner", "", nil); err != nil || len(issue.Credentials) != 0 || issue.Config["type"] != tc.name {
				t.Fatalf("offline enrollment = %+v (%v)", issue, err)
			}
			if enrolled, err := owner.OnEnroll("owner", nil); err != nil || enrolled["type"] != tc.name {
				t.Fatalf("offline configuration = %+v (%v)", enrolled, err)
			}
			if revoked, err := owner.Revoke("owner"); err != nil || len(revoked.Rotate) != 0 || len(revoked.Notes) != 1 {
				t.Fatalf("offline revoke guidance = %+v (%v)", revoked, err)
			}

			const name = "scoped-review"
			patch := UpdateRoomInput{Name: name}
			if _, err := owner.UpdateRoom(ctx, patch); !buserr.HasCode(err, "no_room") {
				t.Fatalf("missing room update error = %v", err)
			}
			if room, err := guest.VisibleRoom(ctx, name); err != nil || room != nil {
				t.Fatalf("missing room visibility = %+v (%v)", room, err)
			}
			if _, err := owner.CreateRoom(ctx, CreateRoomInput{Name: name, Private: true}); err != nil {
				t.Fatal(err)
			}
			if rooms, err := guest.ListRooms(ctx); err != nil || len(rooms) != 0 {
				t.Fatalf("uninvited guest could list private rooms: %+v (%v)", rooms, err)
			}
			if _, err := guest.UpdateRoom(ctx, patch); !buserr.HasCode(err, "forbidden") {
				t.Fatalf("guest updated private room: %v", err)
			}
			old := "fixture purpose"
			subject := "fixture subject"
			refs := []string{"https://example.test/review"}
			patched, err := owner.UpdateRoom(ctx, UpdateRoomInput{Name: name, Purpose: &old, Subject: &subject, Refs: refs})
			if err != nil || patched.Purpose != old || patched.Subject == nil || *patched.Subject != subject || !slices.Equal(patched.Refs, refs) {
				t.Fatalf("owner update = %+v (%v)", patched, err)
			}
			if _, err := owner.UpdateRoom(ctx, UpdateRoomInput{Name: name, Refs: []string{"not a link"}}); !buserr.HasCode(err, "bad_room_refs") {
				t.Fatalf("invalid ref update error = %v", err)
			}
			if _, err := owner.Invite(ctx, name, []string{"guest"}); err != nil {
				t.Fatal(err)
			}
			if listed, err := guest.ListRooms(ctx, "open"); err != nil || len(listed) != 1 || listed[0].Name != name {
				t.Fatalf("invited guest listing = %+v (%v)", listed, err)
			}
			if _, err := guest.Join(ctx, name); err != nil {
				t.Fatal(err)
			}
			if _, err := guest.Leave(ctx, name); err != nil {
				t.Fatal(err)
			}
			if room, err := guest.VisibleRoom(ctx, name); err != nil || room != nil {
				t.Fatalf("former member retained room visibility: %+v (%v)", room, err)
			}
			if _, err := owner.ArchiveRoom(ctx, name); err != nil {
				t.Fatal(err)
			}
			if _, err := owner.UpdateRoom(ctx, patch); !buserr.HasCode(err, "room_archived") {
				t.Fatalf("archived room was mutable: %v", err)
			}
			if listed, err := owner.ListRooms(ctx, "open"); err != nil || len(listed) != 0 {
				t.Fatalf("archived room listed as open: %+v (%v)", listed, err)
			}
			if listed, err := owner.ListRooms(ctx, "archived"); err != nil || len(listed) != 1 || listed[0].Purpose != old {
				t.Fatalf("archive lost saved metadata: %+v (%v)", listed, err)
			}
		})
	}
}

func TestFakeSubscriptionWakeAndCredentialIsolation(t *testing.T) {
	ctx := t.Context()
	hub := NewFakeHub()
	specs := []CredentialSpec{{Name: "fixture", Kind: "other", Scope: "shared", Required: true}}
	sender := NewFakeAdapter(FakeOptions{Agent: "sender", Hub: hub, CredSpecs: specs})
	receiver := NewFakeAdapter(FakeOptions{Agent: "receiver", Hub: hub})
	specs[0].Name = "changed"
	returned := sender.CredentialSpec()
	returned[0].Name = "mutated"
	if got := sender.CredentialSpec(); got[0].Name != "fixture" {
		t.Fatalf("credential descriptor was mutable through caller alias: %+v", got)
	}
	if _, err := sender.Issue("sender", "", nil); !buserr.HasCode(err, "credential_missing") {
		t.Fatalf("missing shared credential error = %v", err)
	}
	value := rand.Text()
	issue, err := sender.Issue("sender", "", func(key string) string {
		if key != "fixture" {
			t.Errorf("credential lookup requested %q", key)
		}
		return value
	})
	if err != nil || issue.Credentials["fixture"] != value {
		t.Fatalf("credential lookup did not fulfill shared descriptor: %v", err)
	}
	if enrolled, err := sender.OnEnroll("sender", issue.Config); err != nil || enrolled["type"] != "fake" {
		t.Fatalf("enrollment did not preserve fixture config: %+v (%v)", enrolled, err)
	}
	wakes := 0
	stop, err := SubscribeInboxWake(ctx, receiver, HistoryFilter{}, func() { wakes++ })
	if err != nil {
		t.Fatal(err)
	}
	post := func(body string) *envelope.Envelope {
		t.Helper()
		message, err := envelope.CreateEnvelope(envelope.CreateInput{
			From: "sender", To: "receiver", Marker: "PROGRESS", Subject: "Review status", Body: body,
		})
		if err != nil {
			t.Fatal(err)
		}
		return message
	}
	first := post("first")
	for _, message := range []*envelope.Envelope{first, first.Clone()} {
		if _, err := sender.Send(ctx, message, SendOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if wakes != 1 {
		t.Fatalf("duplicate delivery produced another wake: %d", wakes)
	}
	stop()
	if _, err := sender.Send(ctx, post("after unsubscribe"), SendOptions{}); err != nil {
		t.Fatal(err)
	}
	if wakes != 1 {
		t.Fatalf("unsubscribed listener still received wake: %d", wakes)
	}
	history, err := receiver.History(ctx, HistoryFilter{Limit: 10})
	if err != nil || len(history) != 2 || history[0].Envelope.ID != first.ID {
		t.Fatalf("wake changed persisted inbox history: %+v (%v)", history, err)
	}
}
