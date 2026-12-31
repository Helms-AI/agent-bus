package mcp

import (
	"context"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type roomPauseStore struct {
	state.Store
	checks int
	err    error
}

func (s *roomPauseStore) IsPaused(ctx context.Context, route string) (bool, error) {
	s.checks++
	if s.err != nil {
		return false, s.err
	}
	return s.Store.IsPaused(ctx, route)
}

func TestRoomUpdatesCheckPauseOncePerRead(t *testing.T) {
	ctx := t.Context()
	bc, ad, _ := syntheticInbox(t)
	registry, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root: t.TempDir(), Store: protocol.NewMemoryProtocolStore(protocol.NewMemoryStoreState()),
	})
	if err != nil {
		t.Fatal(err)
	}
	bc.Protocol = protocol.OpenRuntime(registry)
	t.Cleanup(func() { _ = bc.Protocol.Close() })
	bc.Identity = &identity.Session{}
	store := &roomPauseStore{Store: bc.State}
	bc.State, bc.Router.State = store, store
	in := roomUpdateRequest{Room: "review", After: natsutil.CursorFor(0), Limit: 10}
	if _, err := ad.CreateRoom(ctx, adapters.CreateRoomInput{Name: in.Room, Private: true}); err != nil {
		t.Fatal(err)
	}
	poll := newInboxSubscription(URIInboxUnread)
	if _, err := poll.poll(ctx, bc, func(err error) { t.Error(err) }); err != nil {
		t.Fatal(err)
	}
	if _, err := readRoomUpdates(ctx, bc, in); err != nil {
		t.Fatal(err)
	}
	if store.checks != 2 || len(ad.positions) != 2 {
		t.Errorf("one poll and one delta made %d pause checks and %d history reads", store.checks, len(ad.positions))
	}
	for _, paused := range []bool{true, false} {
		if err := store.SetPaused(ctx, "nats", paused); err != nil {
			t.Fatal(err)
		}
		if !paused {
			store.err = buserr.New("network", "cannot read pause state")
		}
		if _, err := readRoomUpdates(ctx, bc, in); !buserr.HasCode(err, "unavailable") || len(ad.positions) != 2 {
			t.Fatalf("history must stay blocked when paused or unavailable: %v", err)
		}
	}
}
