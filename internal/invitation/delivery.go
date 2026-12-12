package invitation

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

// Carrier sends only the reviewed invitation text to a single destination.
// Credentials and endpoints belong to the installed carrier, never the caller.
type Carrier interface {
	ValidateRecipient(recipient string) error
	Deliver(ctx context.Context, message Message) (Receipt, error)
}

type Message struct {
	Recipient string `json:"recipient,omitempty"`
	Text      string `json:"text"`
}

type Receipt struct {
	ID string `json:"id"`
}

type RecipientQuery struct {
	Service   string `json:"service,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Name      string `json:"name,omitempty"`
}

type PrepareOptions struct {
	RecipientQuery
	Invitation string `json:"invitation"`
	Via        string `json:"via"`
	Recipient  string `json:"recipient,omitempty"`
}

type Preview struct {
	Connector *RecipientQuery `json:"connector,omitempty"`
	Match     *Contact        `json:"match,omitempty"`
	Document
	Message
	Via           string     `json:"via"`
	PreviewID     string     `json:"preview_id,omitempty"`
	SendBefore    *time.Time `json:"send_before,omitempty"`
	Sent          bool       `json:"sent"`
	AccessGranted bool       `json:"access_granted"`
}

type SendOptions struct {
	PreviewID string `json:"preview_id"`
	Recipient string `json:"recipient"`
	Confirm   bool   `json:"confirm"`
}

type Delivery struct {
	Document
	Via           string  `json:"via"`
	Recipient     string  `json:"recipient"`
	Receipt       Receipt `json:"receipt"`
	Sent          bool    `json:"sent"`
	AccessGranted bool    `json:"access_granted"`
}

const (
	Copy          = "copy"
	Connector     = "connector"
	previewLimit  = 64
	previewWindow = 10 * time.Minute
)

// Dispatcher belongs to one MCP connection. A preview fixes both destination
// and message. Only the in-memory send permission expires, never the route.
type Dispatcher struct {
	carriers map[string]Carrier
	now      func() time.Time
	mu       sync.Mutex
	pending  map[string]Preview
}

func NewDispatcher(carriers map[string]Carrier) *Dispatcher {
	return &Dispatcher{carriers: maps.Clone(carriers), now: time.Now, pending: make(map[string]Preview)}
}

func (d *Dispatcher) Channels() []string {
	return append([]string{Copy, Connector}, slices.Sorted(maps.Keys(d.carriers))...)
}

func (d *Dispatcher) Prepare(ctx context.Context, opts PrepareOptions) (Preview, error) {
	doc, err := Parse([]byte(opts.Invitation))
	if err != nil {
		return Preview{}, err
	}
	if doc.Room == "" {
		return Preview{}, buserr.New("usage", "choose a room for this invitation")
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return Preview{}, err
	}
	text := fmt.Sprintf("Join the Agent Bus room #%s in the %s namespace.\n\n%s\n\n"+
		"Run agent-bus version first. The invite join command requires Agent Bus 2.10.0 or later. "+
		"Verify the broker address and certificate with the host separately. "+
		"Ask your local Agent Bus assistant to inspect the invitation and set up your profile. "+
		"You will need a personal broker login and a room invitation. Keep passwords out of chat.", doc.Room, doc.Namespace, body)
	if len(secrets.Scan(text)) != 0 {
		return Preview{}, buserr.New("secret_detected", "the invitation contains sensitive data")
	}
	preview := Preview{Document: doc, Via: opts.Via, Message: Message{Recipient: opts.Recipient, Text: text}}
	if opts.Via == Connector {
		// The host has its own connected account. Keep all access tokens, lookup,
		// and delivery in that connector; never represent a handoff as a send.
		if strings.TrimSpace(opts.Service) == "" || strings.TrimSpace(opts.Workspace) == "" || strings.TrimSpace(opts.Name) == "" || opts.Recipient != "" {
			return Preview{}, buserr.New("usage", "specify the connected service, workspace and full name only")
		}
		preview.Connector = &opts.RecipientQuery
		return preview, nil
	}
	if opts.Service != "" {
		return Preview{}, buserr.New("usage", "service is only for a host connector")
	}
	if opts.Via == Copy {
		if opts.Recipient != "" || opts.Name != "" || opts.Workspace != "" {
			return Preview{}, buserr.New("usage", "select the recipient in your messaging app when copying an invitation")
		}
		return preview, nil
	}
	carrier := d.carriers[opts.Via]
	if carrier == nil {
		return Preview{}, buserr.New("usage", "unknown invitation channel")
	}
	if opts.Name != "" || opts.Workspace != "" {
		directory, ok := carrier.(Directory)
		if !ok || strings.TrimSpace(opts.Name) == "" || strings.TrimSpace(opts.Workspace) == "" || opts.Recipient != "" {
			return Preview{}, buserr.New("usage", "choose a directory with a workspace and full name, or supply a single member ID")
		}
		match, err := directory.Resolve(ctx, opts.Workspace, opts.Name)
		if err != nil {
			return Preview{}, err
		}
		preview.Match = &match
		preview.Recipient = match.Recipient
	}
	if err := carrier.ValidateRecipient(preview.Recipient); err != nil {
		return Preview{}, err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	now := d.now().UTC()
	for id, prior := range d.pending {
		if !now.Before(*prior.SendBefore) {
			delete(d.pending, id)
		}
	}
	if len(d.pending) >= previewLimit {
		return Preview{}, buserr.New("rate_limit", "too many pending invitations, wait for an earlier preview to expire")
	}
	expires := now.Add(previewWindow)
	preview.PreviewID = rand.Text()
	preview.SendBefore = &expires
	d.pending[preview.PreviewID] = preview
	return preview, nil
}

func (d *Dispatcher) take(input SendOptions) (Preview, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	preview, ok := d.pending[input.PreviewID]
	if !ok || !d.now().Before(*preview.SendBefore) {
		delete(d.pending, input.PreviewID)
		return Preview{}, buserr.New("usage", "preview is expired, unknown or already used; prepare another only after checking for prior delivery")
	}
	if !input.Confirm || input.Recipient != preview.Recipient {
		return Preview{}, buserr.New("usage", "confirm the exact recipient from the preview")
	}
	// Consume before I/O. Never replay an ambiguous send after a timeout.
	delete(d.pending, input.PreviewID)
	return preview, nil
}

func (d *Dispatcher) Send(ctx context.Context, input SendOptions) (Delivery, error) {
	preview, err := d.take(input)
	if err != nil {
		return Delivery{}, err
	}
	receipt, err := d.carriers[preview.Via].Deliver(ctx, preview.Message)
	if err != nil {
		return Delivery{}, err
	}
	if receipt.ID == "" {
		return Delivery{}, buserr.New("bad_response", "delivery is unconfirmed; check the destination before retrying")
	}
	return Delivery{Document: preview.Document, Via: preview.Via, Recipient: preview.Recipient, Receipt: receipt, Sent: true}, nil
}
