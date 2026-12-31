package mcp

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
)

type delayedRoomReads struct {
	*inboxRoute
	archived bool
	departed bool
	denied   bool
}

func (r *delayedRoomReads) VisibleRoom(ctx context.Context, name string) (*adapters.Room, error) {
	time.Sleep(time.Second)
	state := "open"
	if r.archived {
		state = "archived"
	}
	return &adapters.Room{Name: name, State: state}, ctx.Err()
}
func (r *delayedRoomReads) Members(ctx context.Context, name string) ([]adapters.RoomMember, error) {
	time.Sleep(time.Second)
	if r.denied {
		return nil, buserr.New("network", "membership unavailable")
	}
	status := "member"
	if r.departed {
		status = "left"
	}
	return []adapters.RoomMember{{Address: "reader", Status: status}}, ctx.Err()
}

func TestRoomUpdateAuthorityUsesOneNetworkRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bc, ad, _ := syntheticInbox(t)
		registry, err := protocol.OpenRegistry(protocol.RegistryOptions{Root: t.TempDir(), Store: protocol.NewMemoryProtocolStore(protocol.NewMemoryStoreState())})
		if err != nil {
			t.Fatal(err)
		}
		bc.Protocol = protocol.OpenRuntime(registry)
		defer bc.Protocol.Close()
		bc.Identity = &identity.Session{}
		route := &delayedRoomReads{inboxRoute: ad}
		bc.Router.Adapters["nats"] = route
		in := roomUpdateRequest{Room: "review", After: natsutil.CursorFor(0), Limit: 10}
		for _, tc := range []struct {
			archived, departed, denied bool
			want                       string
		}{
			{}, {archived: true, want: "forbidden"}, {departed: true, want: "not_member"}, {denied: true, want: "network"}, {archived: true, denied: true, want: "forbidden"}, {},
		} {
			route.archived, route.departed, route.denied = tc.archived, tc.departed, tc.denied
			start := time.Now()
			page, err := readRoomUpdates(t.Context(), bc, in)
			if tc.want == "" {
				if err != nil || page.Room != in.Room || page.Reset || len(page.Members) != 1 {
					t.Fatalf("unexpected response %v %v", page, err)
				}
			} else if !buserr.HasCode(err, tc.want) || len(page.Members) != 0 || len(page.Posts) != 0 {
				t.Fatalf("want %q with no disclosure, got %v %v", tc.want, page, err)
			}
			if elapsed := time.Since(start); elapsed != time.Second {
				t.Errorf("final authority reads took %v, want one network round", elapsed)
			}
		}
	})
}
