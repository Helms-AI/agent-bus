package router

import (
	"context"
	"github.com/Helms-AI/agent-bus/internal/adapters"
	"testing"
	"testing/synctest"
	"time"
)

type receiptRoom struct {
	adapters.RoomCapable
	joined bool
}

func (r *receiptRoom) VisibleRoom(ctx context.Context, name string) (*adapters.Room, error) {
	time.Sleep(time.Second)
	return &adapters.Room{Name: name, State: "open"}, ctx.Err()
}
func (r *receiptRoom) Members(ctx context.Context, name string) ([]adapters.RoomMember, error) {
	time.Sleep(time.Second)
	if !r.joined {
		return nil, ctx.Err()
	}
	return []adapters.RoomMember{{Address: "reader", Status: "member"}}, ctx.Err()
}

func TestRoomReceiptChecksOneRoundAndObservesLeave(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &Router{Self: "reader"}
		ad := &receiptRoom{}
		for _, joined := range []bool{true, false} {
			ad.joined = joined
			start := time.Now()
			if got := r.joinedOpenRoom(t.Context(), ad, "room"); got != joined {
				t.Fatalf("got membership %t, want %t", got, joined)
			}
			if elapsed := time.Since(start); elapsed != time.Second {
				t.Errorf("receipt checks took %v, want one round", elapsed)
			}
		}
	})
}
