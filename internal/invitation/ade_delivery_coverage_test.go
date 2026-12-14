package invitation

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

type adeDeliveryDirectory struct {
	testCarrier
	contact  Contact
	lookups  int
	captured []Message
}

func (d *adeDeliveryDirectory) Resolve(_ context.Context, workspace, name string) (Contact, error) {
	d.lookups++
	if workspace != d.contact.Workspace || name != d.contact.Name {
		return Contact{}, buserr.New("usage", "no unique match")
	}
	return d.contact, nil
}

// Only record the call in memory. No receipt means delivery remains unconfirmed.
func (d *adeDeliveryDirectory) Deliver(_ context.Context, msg Message) (Receipt, error) {
	d.captured = append(d.captured, msg)
	return Receipt{}, nil
}

func TestADEDeliveryPreviewOnly(t *testing.T) {
	d := NewDispatcher(nil)
	query := RecipientQuery{Service: "messaging", Workspace: "demo", Name: "Sample Member"}
	connector, err := d.Prepare(t.Context(), PrepareOptions{Via: Connector, Invitation: inviteText, RecipientQuery: query})
	if err != nil || connector.Connector == nil || *connector.Connector != query || connector.Match != nil {
		t.Fatalf("connector handoff: %+v %v", connector, err)
	}
	copyPreview, err := d.Prepare(t.Context(), PrepareOptions{Via: Copy, Invitation: inviteText})
	if err != nil || copyPreview.Connector != nil || copyPreview.Match != nil || copyPreview.Text != connector.Text || !strings.Contains(copyPreview.Text, inviteText) {
		t.Fatalf("copy handoff: %+v %v", copyPreview, err)
	}
	for _, preview := range []Preview{connector, copyPreview} {
		if preview.Sent || preview.AccessGranted || preview.PreviewID != "" || preview.SendBefore != nil || preview.Recipient != "" {
			t.Fatalf("handoff created an actionable or sent invitation: %+v", preview)
		}
	}
	if len(d.pending) != 0 {
		t.Fatal("preview-only options used a delivery slot")
	}
	for _, bad := range []PrepareOptions{
		{Via: Connector, RecipientQuery: RecipientQuery{Service: "messaging", Workspace: " ", Name: query.Name}},
		{Via: Connector, RecipientQuery: RecipientQuery{Service: "messaging", Workspace: query.Workspace, Name: " "}},
		{Via: Connector, RecipientQuery: query, Recipient: "member"},
		{Via: Copy, RecipientQuery: RecipientQuery{Service: query.Service}},
		{Via: Copy, RecipientQuery: RecipientQuery{Name: query.Name}},
		{Via: Copy, RecipientQuery: RecipientQuery{Workspace: query.Workspace}},
	} {
		bad.Invitation = inviteText
		if got, err := d.Prepare(t.Context(), bad); !buserr.HasCode(err, "usage") || got.Text != "" {
			t.Fatalf("ambiguous handoff: %+v %v", got, err)
		}
	}
	// A synthetic room label can trip the outbound text filter even when
	// the invitation schema accepts it. Never echo that label to the caller.
	label := "sk-" + strings.Repeat("demo", 6)
	flagged := PrepareOptions{Via: Copy, Invitation: strings.Replace(inviteText, "development", label, 1)}
	if got, err := d.Prepare(t.Context(), flagged); !buserr.HasCode(err, "secret_detected") || got.Text != "" || strings.Contains(err.Error(), label) {
		t.Fatal("expected a redacted preview error")
	}
}

func TestADEDeliveryDirectoryResolution(t *testing.T) {
	dir := &adeDeliveryDirectory{contact: Contact{Workspace: "demo", WorkspaceID: "one", Name: "Sample Member", Recipient: "member"}}
	d := NewDispatcher(map[string]Carrier{"directory": dir, "direct": new(testCarrier)})
	query := RecipientQuery{Workspace: dir.contact.Workspace, Name: dir.contact.Name}
	for _, bad := range []PrepareOptions{
		{Via: "direct", RecipientQuery: query},
		{Via: "directory", RecipientQuery: RecipientQuery{Workspace: query.Workspace}},
		{Via: "directory", RecipientQuery: RecipientQuery{Name: query.Name}},
		{Via: "directory", RecipientQuery: query, Recipient: dir.contact.Recipient},
	} {
		bad.Invitation = inviteText
		if _, err := d.Prepare(t.Context(), bad); !buserr.HasCode(err, "usage") {
			t.Fatalf("bad directory query: %v", err)
		}
	}
	if dir.lookups != 0 || len(d.pending) != 0 {
		t.Fatal("ambiguous address reached the directory")
	}
	opts := PrepareOptions{Via: "directory", Invitation: inviteText, RecipientQuery: query}
	opts.Name = "Unknown Member"
	if _, err := d.Prepare(t.Context(), opts); !buserr.HasCode(err, "usage") || !strings.Contains(err.Error(), "no unique match") || len(d.pending) != 0 {
		t.Fatalf("expected lookup failure without an actionable preview: %v", err)
	}
	opts.Name = query.Name
	preview, err := d.Prepare(t.Context(), opts)
	if err != nil || preview.Match == nil || *preview.Match != dir.contact || preview.Recipient != dir.contact.Recipient || preview.PreviewID == "" || len(dir.captured) != 0 {
		t.Fatalf("expected resolved preview only: %+v %v", preview, err)
	}
	// A later lookup could return a different recipient. Confirmation must
	// use the reviewed recipient even if the directory changes in between.
	dir.contact.Recipient = "changed"
	input := SendOptions{PreviewID: preview.PreviewID, Recipient: preview.Recipient, Confirm: true}
	if result, err := d.Send(t.Context(), input); !buserr.HasCode(err, "bad_response") || result.Sent || result.AccessGranted {
		t.Fatalf("missing carrier receipt: %+v %v", result, err)
	}
	if _, err := d.Send(t.Context(), input); !buserr.HasCode(err, "usage") || dir.lookups != 2 || len(dir.captured) != 1 || dir.captured[0] != preview.Message {
		t.Fatal("unconfirmed delivery was replayed or redirected")
	}
}

func TestADEDeliveryGuestProfileValidation(t *testing.T) {
	env, doc, opts := guestFixture(t)
	if agent := guestIdentity("helper", Profile{Agent: "helper"}, ""); agent.ActorKind != identity.ActorKindAgent || agent.JoinRoom != "" || strings.Contains(agent.MCP, "--as-operator") {
		t.Fatalf("standalone profile claimed operator attribution: %+v", agent)
	}
	for _, change := range []func(*GuestOptions){
		func(o *GuestOptions) { o.Login = " " },
		func(o *GuestOptions) { o.Agent = "ops" },
	} {
		bad := opts
		change(&bad)
		if _, err := Accept(env, doc, bad); !buserr.HasCode(err, "usage") {
			t.Fatalf("invalid mailbox pair: %v", err)
		}
	}
	if entries, err := os.ReadDir(env["HOME"]); err != nil || len(entries) != 0 {
		t.Fatalf("invalid profile pair created files: %v %v", entries, err)
	}

	blocked := filepath.Join(env["HOME"], "placeholder")
	if err := os.WriteFile(blocked, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	env["AGENT_BUS_CONFIG"] = filepath.Join(blocked, "config.json")
	if _, err := Accept(env, doc, opts); err == nil {
		t.Fatal("accepted an unusable configuration directory")
	}
	if data, err := os.ReadFile(blocked); err != nil || string(data) != "preserve" {
		t.Fatal("existing file changed")
	}
}

func TestADEDeliveryGuestProfileConflict(t *testing.T) {
	env, doc, opts := guestFixture(t)
	first, err := Accept(env, doc, opts)
	if err != nil {
		t.Fatal(err)
	}
	person, err := config.TargetUserConfigPath(env, first.Person.Profile)
	if err != nil {
		t.Fatal(err)
	}
	agent, err := config.TargetUserConfigPath(env, first.Agent.Profile)
	if err != nil {
		t.Fatal(err)
	}
	original, err := os.ReadFile(agent)
	if err != nil {
		t.Fatal(err)
	}
	// Resume an interrupted installation with an existing agent profile.
	// A same-length edit to an attribution field is still a conflict.
	if err := os.Remove(person); err != nil {
		t.Fatal(err)
	}
	changed := bytes.Replace(original, []byte("Sample Guest"), []byte("Second Guest"), 1)
	if len(changed) != len(original) || bytes.Equal(original, changed) {
		t.Fatal("expected an equal-size attribution edit")
	}
	if err := os.WriteFile(agent, changed, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Accept(env, doc, opts); !buserr.HasCode(err, "usage") {
		t.Fatalf("unreviewed settings change accepted: %v", err)
	}
	if data, err := os.ReadFile(agent); err != nil || !bytes.Equal(data, changed) {
		t.Fatal("previous agent profile was replaced")
	}
	if err := os.Remove(agent); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(agent, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Accept(env, doc, opts); !buserr.HasCode(err, "usage") {
		t.Fatalf("directory treated as a reusable profile: %v", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(agent)); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(agent) || !entries[0].IsDir() {
		t.Fatalf("conflict left a partial profile or staging file: %v %v", entries, err)
	}
}

func TestADEDeliveryConcurrentGuestSetup(t *testing.T) {
	env, doc, opts := guestFixture(t)
	type attempt struct {
		prepared PreparedGuest
		err      error
	}
	const callers = 4
	attempts := make(chan attempt, callers)
	start := make(chan struct{})
	for range callers {
		go func() {
			<-start
			guest, err := Accept(env, doc, opts)
			attempts <- attempt{guest, err}
		}()
	}
	close(start)
	successful := 0
	for range callers {
		result := <-attempts
		if result.err == nil {
			successful++
			if result.prepared.Person.Mailbox != opts.Login || result.prepared.Agent.Mailbox != opts.Agent {
				t.Error("concurrent setup changed a mailbox")
			}
		} else if !buserr.HasCode(result.err, "io_error") {
			t.Errorf("unexpected publication failure: %v", result.err)
		}
	}
	again, err := Accept(env, doc, opts)
	if successful == 0 || err != nil || again.Person.Created || again.Agent.Created {
		t.Fatalf("expected one durable, reusable guest pair: successes=%d err=%v", successful, err)
	}
	if entries, err := os.ReadDir(filepath.Join(env["HOME"], "profiles")); err != nil || len(entries) != 2 {
		t.Fatalf("unexpected guest profile files: %v %v", entries, err)
	}
}
