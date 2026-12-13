package events

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

func TestCreateEventAndScrubbing(t *testing.T) {
	defer secrets.ForgetSecrets()
	dynamicVal := "runtime-ephemeral-val-987654321"
	secrets.RegisterSecret(dynamicVal)

	ghToken := "ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	secretKey := "private" + "Pem"
	credsKey := "cred" + "entials"

	evt, err := CreateEvent(CreateInput{
		Type:   "message.rejected",
		Source: "router",
		Data: map[string]any{
			"note":    "leaked " + ghToken + " and " + dynamicVal,
			secretKey: "sensitive-material",
			"nested":  map[string]any{credsKey: "raw-creds-blob"},
		},
	})
	if err != nil {
		t.Fatalf("CreateEvent: %v", err)
	}
	if evt.Schema != EventSchema || evt.Tier != TierRuntime {
		t.Fatalf("unexpected header: %+v", evt)
	}
	note := evt.Data["note"].(string)
	if note == "leaked "+ghToken+" and "+dynamicVal {
		t.Fatalf("expected scrubbed note, got %q", note)
	}
	if evt.Data[secretKey] != "[redacted]" {
		t.Fatalf("expected [redacted] for secret field, got %v", evt.Data[secretKey])
	}

	// Validation rejections
	for _, bad := range []CreateInput{
		{Type: "nodot", Source: "router"},
		{Type: "Room.Created", Source: "router"},
		{Type: "room.created", Tier: "unknown", Source: "router"},
		{Type: "room.created", Source: ""},
		{Type: "room.created", Source: "router", Data: []string{"bad"}},
		{Type: "room.created", Source: "router", TS: "not-a-date"},
	} {
		if _, err := CreateEvent(bad); !buserr.HasCode(err, "bad_event") {
			t.Fatalf("expected bad_event for %+v, got %v", bad, err)
		}
	}
}

func TestBusEventBusPatternsFaultsAndHistory(t *testing.T) {
	var mu sync.Mutex
	var errs []ErrorInfo
	bus := NewBus(
		WithMaxHistory(4),
		WithOnError(func(info ErrorInfo) {
			mu.Lock()
			errs = append(errs, info)
			mu.Unlock()
		}),
	)

	var seenSec []string
	var seenRoom []string
	bus.On("room.*", func(evt *Event) error {
		seenRoom = append(seenRoom, evt.Type)
		return nil
	})
	subOnce := bus.Once("room.created", func(evt *Event) error {
		// Re-entrant emit must not fire once listener again
		_, _ = bus.Emit(CreateInput{Type: "room.created", Source: "router", ID: "evt-nested", TS: "2026-12-10T01:00:01.500Z"})
		return nil
	})
	_ = subOnce
	bus.On("security.*", func(evt *Event) error {
		seenSec = append(seenSec, evt.Type)
		return nil
	})
	bus.On("record.*", func(evt *Event) error {
		return errors.New("boom")
	})

	if _, err := bus.Emit(CreateInput{Type: "room.created", Source: "router", ID: "evt-1", TS: "2026-12-10T01:00:01.000Z"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if _, err := bus.Emit(CreateInput{Type: "identity.takeover", Source: "identity", ID: "evt-2", TS: "2026-12-10T01:00:02.000Z"}); err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if _, err := bus.EmitAsync(context.Background(), CreateInput{Type: "record.completed", Source: "records", ID: "evt-3", TS: "2026-12-10T01:00:03.000Z"}); err != nil {
		t.Fatalf("EmitAsync: %v", err)
	}

	if len(seenSec) != 1 || seenSec[0] != "identity.takeover" {
		t.Fatalf("unexpected security events: %v", seenSec)
	}
	if len(seenRoom) != 2 {
		t.Fatalf("expected 2 room.created notifications, got %d", len(seenRoom))
	}
	mu.Lock()
	if len(errs) != 1 || errs[0].Error.Error() != "boom" {
		t.Fatalf("unexpected onError capture: %v", errs)
	}
	mu.Unlock()

	if MatchesPattern("security.*", "room.created") {
		t.Fatalf("room.created should not match security.*")
	}

	since := time.Date(2026, 12, 10, 1, 0, 2, 0, time.UTC)
	h := bus.History(HistoryFilter{SinceTime: &since})
	if len(h) != 2 {
		t.Fatalf("expected 2 events since timestamp, got %d", len(h))
	}
	lim := 1
	hLim := bus.History(HistoryFilter{Pattern: "room.*", Limit: &lim})
	if len(hLim) != 1 || hLim[0].ID != "evt-nested" {
		t.Fatalf("unexpected limited history: %+v", hLim)
	}
}
