package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/invitation"
)

type sampleMessenger struct {
	addressed string
	calls     int
}

func (s *sampleMessenger) Resolve(_ context.Context, workspace, name string) (invitation.Contact, error) {
	s.calls++
	if workspace != "Example Team" || name != "Example Person" {
		return invitation.Contact{}, errors.New("no exact match")
	}
	return invitation.Contact{Recipient: "user123", Name: name, Workspace: workspace, WorkspaceID: "team"}, nil
}
func (s *sampleMessenger) ValidateRecipient(recipient string) error {
	if recipient != "user123" {
		return errors.New("invalid recipient")
	}
	return nil
}
func (s *sampleMessenger) Deliver(_ context.Context, msg invitation.Message) (invitation.Receipt, error) {
	s.addressed = msg.Recipient
	return invitation.Receipt{ID: "ok"}, nil
}

func TestMCPConnectorAndCarrierPaths(t *testing.T) {
	carrier := new(sampleMessenger)
	srv := NewServer(ServerOptions{CWD: t.TempDir(), Env: map[string]string{}, InvitationCarriers: map[string]invitation.Carrier{"sample": carrier}})
	// Exercise the actual wire schema before decoding the strongly typed results.
	args := map[string]any{"invitation": testInviteJSON, "via": "connector", "service": "sample", "workspace": "Example Team", "name": "Example Person"}
	text, failed, rpc := callToolJSON(t, srv, nil, "invite_prepare", args)
	var p invitation.Preview
	if failed || rpc != nil || json.Unmarshal([]byte(text), &p) != nil || p.Connector == nil || p.Connector.Service != "sample" || p.PreviewID != "" || p.Sent || !strings.Contains(p.Text, testInviteJSON) || carrier.calls != 0 {
		t.Fatalf("host handoff should only provide an invitation: %s %v", text, rpc)
	}
	delete(args, "service")
	args["via"] = "sample"
	args["recipient"] = "user123"
	if _, failed, _ := callToolJSON(t, srv, nil, "invite_prepare", args); !failed {
		t.Fatal("accepted conflicting ID and name")
	}
	delete(args, "recipient")
	text, failed, rpc = callToolJSON(t, srv, nil, "invite_prepare", args)
	var preview invitation.Preview
	if failed || rpc != nil || json.Unmarshal([]byte(text), &preview) != nil || preview.PreviewID == "" || preview.Match == nil || preview.Recipient != "user123" || carrier.addressed != "" || carrier.calls != 1 {
		t.Fatalf("invalid preview: %s %v", text, rpc)
	}
	send := map[string]any{"preview_id": preview.PreviewID, "confirm": true, "recipient": preview.Recipient, "text": "replace"}
	if _, failed, _ := callToolJSON(t, srv, nil, "invite_send", send); !failed {
		t.Fatal("accepted message override")
	}
	delete(send, "text")
	text, failed, rpc = callToolJSON(t, srv, nil, "invite_send", send)
	var receipt invitation.Delivery
	if failed || rpc != nil || json.Unmarshal([]byte(text), &receipt) != nil || !receipt.Sent || receipt.AccessGranted || carrier.addressed != "user123" {
		t.Fatalf("invalid receipt: %s %v", text, rpc)
	}
}
