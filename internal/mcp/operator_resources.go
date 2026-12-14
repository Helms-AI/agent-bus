package mcp

import (
	"context"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

const URIMailboxDispositions = "agent-bus://operator/mailbox-dispositions"

type revisionReader func(context.Context, *bus.Context) (string, error)

type revisionResource struct {
	Revision string `json:"revision"`
}

func mailboxDispositionRevision(ctx context.Context, bc *bus.Context) (string, error) {
	if !personalMailbox(bc) {
		return "", buserr.New("forbidden", "mailbox dispositions require a bound mailbox")
	}
	source, ok := bc.State.(state.DispositionRevisionSource)
	if !ok {
		return "", buserr.New("not_found", "mailbox dispositions are unavailable")
	}
	return source.DispositionRevision(ctx, bc.Router.Self)
}

func (m *subManager) subscribeRevision(ctx context.Context, cancel context.CancelFunc, uri string, bc *bus.Context, read revisionReader) error {
	previous, err := read(ctx, bc)
	if err != nil {
		cancel()
		_ = bc.Close()
		return err
	}
	done := make(chan struct{})
	m.mu.Lock()
	replaced := m.cancels[uri]
	m.cancels[uri] = func() {
		cancel()
		<-done
	}
	m.mu.Unlock()

	go func() {
		defer close(done)
		defer func() { _ = bc.Close() }()
		timer := time.NewTimer(time.Second)
		defer timer.Stop()
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
			}
			current, err := read(ctx, bc)
			if ctx.Err() != nil {
				return
			}
			switch {
			case err != nil:
				if m.onError != nil {
					m.onError(uri, err)
				}
			case current != previous:
				previous = current
				m.notify(uri)
			}
			timer.Reset(time.Second)
		}
	}()
	if replaced != nil {
		replaced()
	}
	return nil
}
