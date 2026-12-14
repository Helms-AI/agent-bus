package bus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

func adeGuestHost(t *testing.T) OpenOptions {
	t.Helper()
	home := t.TempDir()
	root := filepath.Join(home, "state")
	cfg := filepath.Join(home, "config.json")
	writeLocalBusConfig(t, cfg, root, "host")
	return OpenOptions{
		CWD: home, Agent: "host", Host: "cli", Session: "room-owner", Title: "owner",
		Env: map[string]string{"HOME": home, "AGENT_BUS_ROOT": root, "AGENT_BUS_CONFIG": cfg},
	}
}

func adeGuestOpen(t *testing.T, opts OpenOptions) *Context {
	t.Helper()
	bc, err := Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := bc.Close(); err != nil {
			t.Error(err)
		}
	})
	return bc
}

func adeGuestIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("guest-%d", i)
	}
	return ids
}

func TestADEGuestStatusRequestChecks(t *testing.T) {
	opts := adeGuestHost(t)
	for _, test := range []struct {
		name, room string
		ids        []string
	}{
		{"invalid room", "bad room", []string{"peer"}},
		{"empty selection", "review", nil},
		{"oversized selection", "review", adeGuestIDs(MaxGuestIDs + 1)},
		{"invalid id", "review", []string{"peer", "bad id"}},
		{"reserved id", "review", []string{"constructor"}},
		{"duplicate id", "review", []string{"one", "two", "one"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			res, err := GuestStatus(t.Context(), opts, GuestStatusRequest{Room: test.room, IDs: test.ids})
			if !buserr.HasCode(err, "usage") || res.Room != "" || res.Guests != nil {
				t.Fatalf("expected usage error and no partial status, got %+v, %v", res, err)
			}
		})
	}
}

func TestADEGuestStatusReadOnlyAndCancellation(t *testing.T) {
	opts := adeGuestHost(t)
	req := GuestStatusRequest{Room: "review", IDs: []string{"guest"}}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := GuestStatus(canceled, opts, req); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request returned %v", err)
	}
	if err := guestStatusError(canceled, buserr.New("no_room", "backend detail"), "room unavailable"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation masked by backend error: %v", err)
	}
	result, err := GuestStatus(t.Context(), opts, req)
	if err == nil || err.Error() != "could not open the existing signed host session. Verify the profile and resume its identity first" || result.Guests != nil {
		t.Fatalf("unregistered caller got %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(opts.Env["AGENT_BUS_ROOT"], "identity", "device")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("status should leave device unregistered: %v", err)
	}
}

func TestADEGuestStatusMembershipAndDirectory(t *testing.T) {
	ctx := t.Context()
	opts := adeGuestHost(t)
	peer := func(name, session string) *Context {
		peerOpts := opts
		peerOpts.Agent, peerOpts.Title, peerOpts.Session = name, name, session
		return adeGuestOpen(t, peerOpts)
	}
	joined := peer("editor", "editor-session")
	invited := peer("reviewer", "")
	departed := peer("writer", "writer-session")
	outsider := peer("viewer", "viewer-session")
	if !invited.Identity.Legacy || invited.Endpoint != "reviewer" || joined.Identity.Legacy {
		t.Fatal("fixture requires a standalone reviewer and a session-bound editor")
	}
	host := adeGuestOpen(t, opts)
	private := true
	const room = "review"
	if _, err := host.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: room}, &private); err != nil {
		t.Fatal(err)
	}
	if _, err := host.Router.Rooms.Invite(ctx, room, []string{joined.Endpoint, invited.Endpoint, departed.Endpoint}); err != nil {
		t.Fatal(err)
	}
	for _, bc := range []*Context{joined, departed} {
		if _, err := bc.Router.Rooms.Join(ctx, room); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := departed.Router.Rooms.Leave(ctx, room); err != nil {
		t.Fatal(err)
	}

	// An unresolved collision has a signed row but is not a usable mailbox.
	pending, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: opts.Env["AGENT_BUS_ROOT"], CWD: opts.CWD, Principal: "pending", Host: "cli",
		Session: "pending-session", Title: "editor", CollisionPolicy: "ask",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !pending.NeedsName {
		t.Fatal("expected the editor alias to be in use")
	}

	req := GuestStatusRequest{Room: room, IDs: []string{departed.Endpoint, "missing", invited.Endpoint, joined.Endpoint, outsider.Endpoint, pending.Mailbox}}
	want := []GuestState{
		{ID: departed.Endpoint, Membership: GuestLeft, Registered: true},
		{ID: "missing", Membership: GuestAbsent},
		{ID: invited.Endpoint, Membership: GuestInvited, Registered: true},
		{ID: joined.Endpoint, Membership: GuestJoined, Registered: true},
		{ID: outsider.Endpoint, Membership: GuestAbsent, Registered: true},
		{ID: pending.Mailbox, Membership: GuestAbsent},
	}
	result, err := GuestStatus(ctx, opts, req)
	if err != nil || result.Room != room || !slices.Equal(result.Guests, want) {
		t.Fatalf("ordered guest status: got %+v, %v, want %+v", result, err, want)
	}

	other := opts
	other.Agent, other.Title, other.Session = "viewer", "viewer", "viewer-session"
	result, err = GuestStatus(ctx, other, req)
	if !buserr.HasCode(err, "not_member") || err.Error() != "room membership unavailable to this session" || result.Guests != nil {
		t.Fatalf("private room status for nonmember: %+v, %v", result, err)
	}
}

func TestADEGuestStatusLimitAndUnknownMembership(t *testing.T) {
	ctx := t.Context()
	opts := adeGuestHost(t)
	host := adeGuestOpen(t, opts)
	const room = "review"
	private := true
	if _, err := host.Router.Rooms.Create(ctx, adapters.CreateRoomInput{Name: room}, &private); err != nil {
		t.Fatal(err)
	}
	// Simulate a local room written by a newer adapter. Only selected rows
	// should affect the response, including errors for unknown status values.
	data, err := json.Marshal(adapters.RoomMember{Address: "future", Status: "waiting"})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(opts.Env["AGENT_BUS_ROOT"], "local", "rooms", room, "members", "future.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	ids := adeGuestIDs(MaxGuestIDs)
	result, err := GuestStatus(ctx, opts, GuestStatusRequest{Room: room, IDs: ids})
	if err != nil || len(result.Guests) != MaxGuestIDs {
		t.Fatalf("limit read returned %d rows: %v", len(result.Guests), err)
	}
	for i, row := range result.Guests {
		if row != (GuestState{ID: ids[i], Membership: GuestAbsent}) {
			t.Fatalf("row %d: %+v", i, row)
		}
	}
	result, err = GuestStatus(ctx, opts, GuestStatusRequest{Room: room, IDs: []string{host.Endpoint, "future"}})
	if !buserr.HasCode(err, "bad_status") || result.Guests != nil || result.Room != "" {
		t.Fatalf("expected unknown membership to fail the entire request, got %+v, %v", result, err)
	}
}
