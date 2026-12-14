package identity

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

func TestDirectoryObserverReportsVerifiedIdentityAndLease(t *testing.T) {
	ctx := t.Context()
	base := t.TempDir()
	dir := NewFileDirectory(filepath.Join(base, "directory"))
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	clock := func() int64 { return now.UnixMilli() }
	captain := &OperatorInfo{Handle: "fixture", Name: "Fixture Operator", Email: "fixture@example.test", Source: "explicit"}
	human, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "operator"), Directory: dir, ActorKind: ActorKindOperator,
		Operator: captain, Presence: PresenceViewing, ViewingRoom: "review", Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "worker"), Directory: dir, Host: "codex", Session: "fixture-worker",
		Operator: captain, Now: clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !IsOperatorSession(ctx, dir, human.Session()) || IsOperatorSession(ctx, dir, worker.Session()) ||
		IsOperatorSession(ctx, dir, "missing") {
		t.Fatal("directory did not distinguish operator, agent and missing session")
	}
	if !human.IsViewer() || worker.IsViewer() || worker.SupervisingHandle() != "fixture" ||
		human.SupervisingHandle() != "" {
		t.Fatal("presence or supervisor attribution changed")
	}
	projection := PublicIdentity(human)
	if projection["online"] != false || projection["actor_kind"] != ActorKindOperator ||
		projection["presence"] != PresenceViewing || projection["viewing_room"] != "review" ||
		projection["operator"].(map[string]any)["email"] != captain.Email {
		t.Fatalf("unexpected observer summary: %v", projection)
	}
	list, err := worker.VisibleSessions(ctx)
	if err != nil || len(list) != 2 {
		t.Fatalf("verified directory from a separate session: %v, %v", list, err)
	}

	post, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: worker.AddressString(), To: human.AddressString(), Marker: "PROGRESS", Subject: "Review", Body: "Fixture update",
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := worker.SignEnvelope(post)
	if err != nil {
		t.Fatal(err)
	}
	if VerifyDirectoryEnvelope(ctx, dir, post) || !VerifyDirectoryEnvelope(ctx, dir, signed) ||
		VerifyDirectoryEnvelope(ctx, NewFileDirectory(filepath.Join(base, "empty")), signed) {
		t.Fatal("observer did not distinguish signed, unsigned and unregistered posts")
	}
	if worker.LeaseTTL() <= 0 || worker.LeaseRemaining() != worker.LeaseTTL() {
		t.Fatalf("invalid lease timing: remaining=%v ttl=%v", worker.LeaseRemaining(), worker.LeaseTTL())
	}
	now = now.Add(worker.LeaseTTL())
	if worker.LeaseRemaining() != 0 {
		t.Fatal("expired lease was still publicly active")
	}
	if active, err := ListSessions(ctx, dir, ListOptions{Active: true, Now: clock}); err != nil || len(active) != 0 {
		t.Fatalf("expired records in active directory view: %v, %v", active, err)
	}
}
