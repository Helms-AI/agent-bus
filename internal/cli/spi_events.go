package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

// The local harness may coalesce these notifications. It owns its inbox cursor.
// No envelope content, credentials or routing instructions cross this boundary.
type receivedMetadata struct {
	ID   string  `json:"id"`
	From string  `json:"from"`
	Room *string `json:"room,omitempty"`
}

type receivedEvent struct {
	SpecVersion string           `json:"specversion"`
	Type        string           `json:"type"`
	Source      string           `json:"source"`
	ID          string           `json:"id"`
	Contract    string           `json:"contract"`
	Data        receivedMetadata `json:"data"`
}

func watchSPIEvents(ctx context.Context, rt *Runtime, flags ParsedFlags) (int, error) {
	var limit int
	var deadline time.Time
	var err error
	if flags.Has("limit") {
		if limit, err = flags.PositiveInt("limit"); err != nil {
			return ExitUsage, err
		}
	}
	if flags.Has("timeout") {
		seconds, err := flags.NonnegInt("timeout")
		if err != nil {
			return ExitUsage, err
		}
		deadline = time.Now().Add(time.Duration(seconds) * time.Second)
	}
	bc, err := rt.openBus(ctx, flags, true, true, false)
	if err != nil {
		return ExitError, err
	}
	defer bc.Close()
	stream, cancel := context.WithCancel(ctx)
	defer cancel()
	enc := json.NewEncoder(rt.Stdout)
	var writeErr error
	_, err = bus.WatchInbox(stream, bc.Router, bus.WatchOptions{
		Announce: true,
		Filter:   router.ReceiveFilter{DryRun: true, MentionedOnly: flags.Bool("mentioned-only")},
		Limit:    limit, Deadline: deadline, Interval: time.Second,
		OnError: func(err error) { fmt.Fprintln(rt.Stderr, secrets.ScrubText(err.Error())) },
		OnBatch: func(batch []router.InboxItem) {
			for _, item := range batch {
				e := item.Envelope
				if e == nil || item.Held || item.Handled {
					continue
				}
				notice := receivedEvent{
					SpecVersion: "1.0", Type: "message.received", Source: "urn:agent-bus:inbox:" + bc.Endpoint,
					ID: e.ID, Contract: spi.ContractAgentMessaging,
					Data: receivedMetadata{ID: e.ID, From: e.From, Room: e.Room},
				}
				if writeErr = enc.Encode(notice); writeErr != nil {
					cancel()
					return
				}
			}
		},
	})
	if writeErr != nil {
		return ExitError, writeErr
	}
	if err != nil && ctx.Err() == nil {
		return ExitError, err
	}
	return ExitOK, nil
}
