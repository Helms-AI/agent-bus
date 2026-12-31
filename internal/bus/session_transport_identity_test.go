package bus

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/state"
)

type subscriptionRows struct {
	state.KVRows
	reads        atomic.Int32
	changes      int
	failKey      string
	beforeChange func()
}

func (r *subscriptionRows) Value(ctx context.Context, key string) (any, error) {
	r.reads.Add(1)
	if key == r.failKey {
		return nil, errors.New("fixture read unavailable")
	}
	return r.KVRows.Value(ctx, key)
}

func (r *subscriptionRows) Change(ctx context.Context, key string, fn func(any) (any, bool, any, error)) (any, error) {
	r.changes++
	if hook := r.beforeChange; hook != nil {
		r.beforeChange = nil
		hook()
	}
	return r.KVRows.Change(ctx, key, fn)
}

func subscribedOperator(t *testing.T) (OpenOptions, *subscriptionRows, *time.Time) {
	t.Helper()
	opts := adeConnectionOptions(t, `{"identity":{"collision_policy":"name"}}`)
	opts.Agent, opts.ActorKind = "casey", identity.ActorKindOperator
	opts.Operator = &identity.OperatorInfo{Handle: "casey", Name: "Casey"}
	rows := &subscriptionRows{KVRows: state.NewMemoryKVRows()}
	opts.Directory = identity.NewNatsDirectory(rows)
	now := time.UnixMilli(100000)
	opts.Now = func() time.Time { return now }
	opts.SessionTransport = openADEConnection(t, t.Context(), opts)
	rows.reads.Store(0)
	rows.changes = 0
	return opts, rows, &now
}

func TestSubscribedOperatorUsesFreshDirectoryWithoutChangingLiveLease(t *testing.T) {
	opts, rows, now := subscribedOperator(t)
	original := opts.SessionTransport.Identity
	*now = now.Add(time.Second)
	s := openADEConnection(t, t.Context(), opts).Identity
	if !s.Writable || s == original || s.LeaseUntil != original.LeaseUntil || rows.changes != 0 || rows.reads.Load() != 1 {
		t.Fatalf("warm session lease %d, want %d, KV reads %d, CAS calls %d", s.LeaseUntil, original.LeaseUntil, rows.reads.Load(), rows.changes)
	}
	*now = now.Add(45 * time.Second)
	s = openADEConnection(t, t.Context(), opts).Identity
	if !s.Writable || s.LeaseUntil != now.UnixMilli()+identity.DefaultLeaseTTLMS || rows.changes != 1 {
		t.Fatal("a near-expiry lease must be renewed once through CAS")
	}
}

func TestSubscribedOperatorCannotReclaimExpiredLease(t *testing.T) {
	opts, rows, now := subscribedOperator(t)
	*now = time.UnixMilli(opts.SessionTransport.Identity.LeaseUntil)
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("a borrowed session reclaimed an expired lease")
	}
}

func TestSubscribedOperatorRequiresCompleteDirectory(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	peer := adeConnectionOptions(t, `{"identity":{"collision_policy":"name"}}`)
	peer.ActorKind, peer.Agent = identity.ActorKindAgent, "other"
	peer.Directory = opts.Directory
	s := openADEConnection(t, t.Context(), peer).Identity
	rows.failKey = "sessions." + s.ID
	rows.changes = 0
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("a failed peer lookup left an incomplete ownership check")
	}
}

func TestSubscribedOperatorRejectsChangedCredentials(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	path := filepath.Join(opts.Config.Root(), "identity", "device", "key.json")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("borrowed session registered after credential removal")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("borrowed session replaced the removed credential")
	}
}

func TestSubscribedOperatorRenewalRespectsConcurrentViewer(t *testing.T) {
	opts, rows, now := subscribedOperator(t)
	*now = now.Add(45 * time.Second)
	key := "sessions." + opts.SessionTransport.Identity.ID
	staged := state.NewMemoryKVRows()
	if _, err := identity.EnsureIdentity(t.Context(), identity.EnsureOptions{
		Directory: identity.NewNatsDirectory(staged), Root: opts.Config.Root(), CWD: opts.CWD,
		Principal: opts.Agent, ActorKind: opts.ActorKind, Operator: opts.Operator, Host: "cli",
		Session: opts.Env["AGENT_BUS_SESSION_ID"], CollisionPolicy: "name", Presence: identity.PresenceViewing,
		Now: func() int64 { return now.UnixMilli() },
	}); err != nil {
		t.Fatal(err)
	}
	viewer, err := staged.Value(t.Context(), key)
	if err != nil || viewer == nil {
		t.Fatal("expected signed viewer fixture")
	}
	// The viewer update wins between the directory scan and lease CAS.
	rows.beforeChange = func() {
		if err := rows.KVRows.Set(t.Context(), key, viewer); err != nil {
			t.Fatal(err)
		}
	}
	opts.Presence = identity.PresenceActive
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.beforeChange != nil {
		t.Fatal("borrowed session ignored a concurrent presence change")
	}
}

func TestSubscribedOperatorConfirmationCannotRenew(t *testing.T) {
	opts, rows, now := subscribedOperator(t)
	*now = now.Add(45 * time.Second)
	opts.ReadOnly, opts.ExistingSession, opts.NoRegister = true, true, true
	s := openADEConnection(t, t.Context(), opts).Identity
	if s.Writable || s.RenewLease(t.Context()) == nil || rows.changes != 0 {
		t.Fatal("confirmation read renewed the lease")
	}
}

func TestSubscribedOperatorRejectsChangedDeviceMaterial(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	other, _, _ := subscribedOperator(t)
	type device struct {
		Pub  string `json:"pub"`
		Priv string `json:"priv"`
	}
	read := func(o OpenOptions) (string, device) {
		t.Helper()
		path := filepath.Join(o.Config.Root(), "identity", "device", "key.json")
		raw, err := os.ReadFile(path)
		var d device
		if err != nil || json.Unmarshal(raw, &d) != nil {
			t.Fatal("could not read fixture device")
		}
		return path, d
	}
	path, deviceA := read(opts)
	_, deviceB := read(other)
	deviceA.Priv = deviceB.Priv
	data, err := json.Marshal(deviceA)
	if err != nil || os.WriteFile(path, data, 0600) != nil {
		t.Fatal("could not swap fixture device key")
	}
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("a changed private key was accepted")
	}
}

func TestSubscribedOperatorRejectsCancelledDirectoryScan(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if c, err := Open(ctx, opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("a cancelled operation kept using the subscription")
	}
}

func TestSubscribedOperatorRejectsFreshMailboxConflict(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	staged := state.NewMemoryKVRows()
	peer := adeConnectionOptions(t, `{"identity":{"collision_policy":"name"}}`)
	peer.Agent, peer.ActorKind, peer.Directory = opts.Agent, identity.ActorKindAgent, identity.NewNatsDirectory(staged)
	key := "sessions." + openADEConnection(t, t.Context(), peer).Identity.ID
	raw, err := staged.Value(t.Context(), key)
	if err != nil || raw == nil {
		t.Fatal("missing competing session")
	}
	if err := rows.Set(t.Context(), key, raw); err != nil {
		t.Fatal(err)
	}
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("new ownership conflict ignored by subscription")
	}
}

func TestSubscribedOperatorRejectsLeaseTakeover(t *testing.T) {
	opts, rows, _ := subscribedOperator(t)
	t.Setenv("AGENT_BUS_CONNECTION_ID", "another-connection")
	other := opts
	other.SessionTransport, other.Takeover = nil, true
	openADEConnection(t, t.Context(), other)
	t.Setenv("AGENT_BUS_CONNECTION_ID", "")
	rows.changes = 0
	if c, err := Open(t.Context(), opts); err == nil || c != nil || rows.changes != 0 {
		t.Fatal("former owner retained write access after takeover")
	}
}
