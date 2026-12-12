package mcp

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/router"
)

// PersonalMention is a private read model. Subscription notifications carry
// only the resource URI. Room text stays in the bound client's resource read.
type PersonalMention struct {
	ID             string  `json:"id"`
	From           string  `json:"from"`
	Room           string  `json:"room"`
	Thread         string  `json:"thread"`
	ReplyTo        *string `json:"reply_to,omitempty"`
	TS             string  `json:"ts"`
	Marker         string  `json:"marker"`
	Subject        string  `json:"subject"`
	Body           string  `json:"body"`
	ReplyRequested bool    `json:"reply_requested"`
	envelope.Attention
}

func personalMailbox(bc *bus.Context) bool {
	return bc.Identity != nil && bc.Endpoint != "" && !bc.Identity.IsViewer()
}

func readMentions(ctx context.Context, bc *bus.Context) ([]PersonalMention, error) {
	if !personalMailbox(bc) {
		return nil, buserr.New("forbidden", "personal mentions require a bound mailbox")
	}
	batch, err := bc.Router.Receive(ctx, router.ReceiveFilter{DryRun: true, MentionedOnly: true, Chronological: true})
	if err != nil {
		return nil, err
	}
	if len(batch.Errors) != 0 {
		return nil, buserr.New("network", "incomplete personal inbox")
	}
	out := make([]PersonalMention, 0, len(batch.Messages))
	for _, item := range batch.Messages {
		e := item.Envelope
		if item.Held || !item.Mentioned || !item.SignatureVerified || !e.IsBroadcast() {
			continue
		}
		out = append(out, PersonalMention{
			ID: e.ID, From: e.From, Room: *e.Room, Thread: e.Thread, ReplyTo: e.ReplyTo,
			TS: e.TS, Marker: e.Marker, Subject: e.Subject, Body: e.Body,
			ReplyRequested: item.ReplyRequested, Attention: item.Attention(),
		})
	}
	return out, nil
}
