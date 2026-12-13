package identity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestGoldenAdvisoryMetaVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "inbox-rooms-meta.json"))
	if err != nil {
		t.Fatalf("read inbox-rooms-meta.json: %v", err)
	}
	var doc struct {
		AdvisoryMeta struct {
			CLIList            []string           `json:"cli_list"`
			ParsedMeta         map[string]string  `json:"parsed_meta"`
			NormalizedMeta     map[string]string  `json:"normalized_meta"`
			TooManyErrCode     string             `json:"too_many_keys_error_code"`
			SampleSessions     []SessionListEntry `json:"sample_sessions"`
			FormattedIdentList string             `json:"formatted_identity_list"`
		} `json:"advisory_meta"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}

	parsed, err := ParseMetadataList(doc.AdvisoryMeta.CLIList)
	if err != nil {
		t.Fatalf("ParseMetadataList: %v", err)
	}
	if !reflect.DeepEqual(parsed, doc.AdvisoryMeta.ParsedMeta) {
		t.Fatalf("ParsedMeta mismatch: got %v, want %v", parsed, doc.AdvisoryMeta.ParsedMeta)
	}
	formatted := FormatIdentityList(doc.AdvisoryMeta.SampleSessions)
	if formatted != doc.AdvisoryMeta.FormattedIdentList {
		t.Fatalf("FormatIdentityList mismatch:\ngot:  %q\nwant: %q", formatted, doc.AdvisoryMeta.FormattedIdentList)
	}

	tooMany := []string{"a=1", "b=2", "c=3", "d=4", "e=5", "f=6", "g=7", "h=8", "i=9"}
	if _, err := ParseMetadataList(tooMany); !buserr.HasCode(err, doc.AdvisoryMeta.TooManyErrCode) {
		t.Fatalf("expected %s, got %v", doc.AdvisoryMeta.TooManyErrCode, err)
	}
}

func TestHarnessAdaptersAndPolicies(t *testing.T) {
	for alias, canonicalHost := range map[string]string{
		"claude-code": "claude", "codex-cli": "codex", "agy": "antigravity",
		"cursor-ide": "cursor", "cursor-agent": "cursor", "open-code": "opencode", "gemini-cli": "gemini",
	} {
		if NormalizedHost(alias) != canonicalHost || ResolveHarnessAdapter(alias).ID != canonicalHost {
			t.Fatalf("alias resolution failed for %s", alias)
		}
	}
	mcpEnv := MCPHostEnvironment(map[string]any{"name": "cursor-agent"}, nil)
	if mcpEnv["AGENT_BUS_HOST"] != "cursor" {
		t.Fatalf("unexpected MCP host env: %v", mcpEnv)
	}
	metaEnv := IdentityEnvironment(map[string]any{"opencode/sessionId": "oc-1"}, nil)
	if metaEnv["AGENT_BUS_HOST"] != "opencode" || metaEnv["AGENT_BUS_SESSION_ID"] != "oc-1" {
		t.Fatalf("unexpected meta host env: %v", metaEnv)
	}

	for _, bad := range []string{"unknown", "constructor", "__proto__", "toString"} {
		if _, err := GetCollisionPolicy(bad); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("expected bad_config for policy %q, got %v", bad, err)
		}
	}
}

func TestIdentityLifecycleSharedNameAskAndSigning(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	dirPath := filepath.Join(base, "directory")
	dir := NewFileDirectory(dirPath)
	work := filepath.Join(base, "Brand Sketches")
	_ = os.MkdirAll(work, 0o755)

	// 1. Separate + rename + ambiguity
	aRoot := filepath.Join(base, "a")
	bRoot := filepath.Join(base, "b")
	s1, err := EnsureIdentity(ctx, EnsureOptions{
		Root: aRoot, CWD: work, Host: "codex", Session: "s-one", ConnectionID: "c1",
		Title: "Review API changes", Directory: dir,
	})
	if err != nil {
		t.Fatalf("EnsureIdentity s1: %v", err)
	}
	s2, err := EnsureIdentity(ctx, EnsureOptions{
		Root: bRoot, CWD: work, Host: "codex", Session: "s-two", ConnectionID: "c1",
		Title: "Review API changes", Directory: dir,
	})
	if err != nil {
		t.Fatalf("EnsureIdentity s2: %v", err)
	}
	_ = s1.Refresh(ctx, false)
	if _, err := s1.Lookup("review-api-changes"); !buserr.HasCode(err, "ambiguous_address") {
		t.Fatalf("expected ambiguous_address, got %v", err)
	}
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: aRoot, CWD: work, Host: "codex", Session: "s-one", ConnectionID: "c1",
		Rename: "API captain", Directory: dir,
	}); err != nil {
		t.Fatal(err)
	}
	_ = s1.Refresh(ctx, false)
	if found, err := s1.Lookup("review-api-changes"); err != nil || found == nil || found.Address != s2.Address {
		t.Fatalf("expected s2 after s1 renamed, got %+v err=%v", found, err)
	}

	// 2. Ask collision policy forces rename
	askDir := NewFileDirectory(filepath.Join(base, "askdir"))
	_, _ = EnsureIdentity(ctx, EnsureOptions{Root: filepath.Join(base, "ask1"), CWD: work, Host: "codex", Session: "o1", Title: "Same", CollisionPolicy: "ask", Directory: askDir})
	dup, err := EnsureIdentity(ctx, EnsureOptions{Root: filepath.Join(base, "ask2"), CWD: work, Host: "codex", Session: "o2", Title: "Same", CollisionPolicy: "ask", Directory: askDir})
	if err != nil || !dup.NeedsName {
		t.Fatalf("expected NeedsName on ask collision: %+v err=%v", dup, err)
	}
	if err := dup.Refresh(ctx, true); !buserr.HasCode(err, "name_required") {
		t.Fatalf("expected name_required, got %v", err)
	}

	// 3. Name collision policy + concurrent WithAckClaims + trusted device signing
	nameDir := NewFileDirectory(filepath.Join(base, "namedir"))
	bob1Root := filepath.Join(base, "bob1")
	bob2Root := filepath.Join(base, "bob2")
	st1 := state.NewFileState(filepath.Join(bob1Root, "state"))
	st2 := state.NewFileState(filepath.Join(bob2Root, "state"))

	bob1, _ := EnsureIdentity(ctx, EnsureOptions{Root: bob1Root, CWD: work, Host: "claude", Principal: "bob", Session: "b1", CollisionPolicy: "name", Directory: nameDir, State: st1})
	bob2, _ := EnsureIdentity(ctx, EnsureOptions{Root: bob2Root, CWD: work, Host: "claude", Principal: "bob", Session: "b2", CollisionPolicy: "name", Directory: nameDir, State: st2})
	reg := map[string]any{
		"agents": map[string]any{
			"bob": map[string]any{"may_send": "*", "identity_devices": []string{bob1.Device, bob2.Device}},
		},
	}
	bob1.registry = reg
	bob2.registry = reg

	if bob1.Mailbox != "bob" || bob2.Mailbox != "bob" || bob1.Address == bob2.Address {
		t.Fatalf("name policy should share mailbox 'bob' with distinct addresses: %+v / %+v", bob1.Mailbox, bob2.Mailbox)
	}
	env, _ := envelope.CreateEnvelope(envelope.CreateInput{From: "bob", To: "alice", Marker: "HANDOFF", Subject: "PROJ-1", Body: "hi"})
	signed, err := bob1.SignEnvelope(env)
	if err != nil {
		t.Fatal(err)
	}
	_ = bob2.Refresh(ctx, false)
	if !bob2.VerifyEnvelope(signed) {
		t.Fatal("bob2 must verify envelope signed by trusted bob1")
	}

	// Concurrent WithAckClaims: exactly 1 handler processes the message
	var wg sync.WaitGroup
	var mu sync.Mutex
	var processed int
	wg.Add(2)
	for _, sess := range []*Session{bob1, bob2} {
		sess := sess
		go func() {
			defer wg.Done()
			_ = sess.WithAckClaims(ctx, []*envelope.Envelope{signed}, func(chosen []*envelope.Envelope) error {
				mu.Lock()
				processed += len(chosen)
				mu.Unlock()
				return nil
			})
		}()
	}
	wg.Wait()
	if processed != 1 {
		t.Fatalf("expected 1 ack claim winner across bob1/bob2, got %d", processed)
	}

	// 4. Operation signature + Export/Import binding & lease_held takeover
	proof, err := bob1.SignBusOperation("bob", "bob", "history", map[string]any{"address": "bob"})
	if err != nil {
		t.Fatal(err)
	}
	okOp, err := VerifyBusOperation(ctx, nameDir, reg, "bob", "bob", "history", map[string]any{"address": "bob"}, proof)
	if err != nil || !okOp {
		t.Fatalf("VerifyBusOperation failed: ok=%v err=%v", okOp, err)
	}

	expPath := filepath.Join(base, "exported-binding.json")
	if err := bob1.ExportBinding(expPath); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(expPath)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 on exported binding, got %o", info.Mode().Perm())
	}
	transferRoot := filepath.Join(base, "transfer")
	if err := ImportBinding(transferRoot, "claude", "b-xfer", "bob", expPath); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: transferRoot, CWD: work, Host: "claude", Principal: "bob", Session: "b-xfer",
		ConnectionID: "other-conn", CollisionPolicy: "name", Directory: nameDir, Takeover: true,
	}); err != nil {
		t.Fatalf("Takeover failed: %v", err)
	}
	if err := bob1.Refresh(ctx, true); !buserr.HasCode(err, "lease_held") {
		t.Fatalf("expected old holder lease_held after takeover, got %v", err)
	}
}

type countingDirectory struct {
	Directory
	listCalls int
}

func (c *countingDirectory) List(ctx context.Context, prefix string) (map[string]map[string]any, error) {
	c.listCalls++
	return c.Directory.List(ctx, prefix)
}

func TestEnsureIdentity_SingleDirectoryListAndImmediateLookup(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	dir := &countingDirectory{Directory: NewFileDirectory(filepath.Join(base, "dir"))}

	sess, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "r1"), CWD: work, Host: "claude", Session: "perf-1", Directory: dir,
	})
	if err != nil {
		t.Fatalf("EnsureIdentity failed: %v", err)
	}
	if dir.listCalls != 1 {
		t.Fatalf("EnsureIdentity called Directory.List %d times, want 1 (avoid redundant WAN scan)", dir.listCalls)
	}
	found, err := sess.Lookup(sess.Address)
	if err != nil || found == nil || found.ID != sess.ID {
		t.Fatalf("expected immediate self Lookup(%q), got %+v err=%v", sess.Address, found, err)
	}
	// Rename must also perform a single List scan and update the indexed address cleanly.
	oldAddr := sess.Address
	dir.listCalls = 0
	renamed, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "r1"), CWD: work, Host: "claude", Session: "perf-1",
		Rename: "renamed-worker", Directory: dir,
	})
	if err != nil {
		t.Fatalf("EnsureIdentity rename failed: %v", err)
	}
	if dir.listCalls != 1 {
		t.Fatalf("EnsureIdentity rename called Directory.List %d times, want 1", dir.listCalls)
	}
	if got, err := renamed.Lookup(renamed.Address); err != nil || got == nil || got.ID != renamed.ID {
		t.Fatalf("expected Lookup(%q) after rename, got %+v err=%v", renamed.Address, got, err)
	}
	if oldAddr != renamed.Address {
		if stale, _ := renamed.Lookup(oldAddr); stale != nil && stale.ID == renamed.ID {
			t.Fatalf("stale old address %q still mapped in s.rows after rename to %q", oldAddr, renamed.Address)
		}
	}
}

func TestEnsureIdentity_SteadyStateRenewalHeartbeatAndVerifyAreO1WithoutFullListScan(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	dir := &countingDirectory{Directory: NewFileDirectory(filepath.Join(base, "dir"))}

	// 1. Register two peers (alpha and beta) initially.
	alpha, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "r-alpha"), CWD: work, Host: "claude", Session: "o1-alpha", Title: "Alpha", Directory: dir,
	})
	if err != nil {
		t.Fatalf("initial alpha EnsureIdentity: %v", err)
	}
	beta, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "r-beta"), CWD: work, Host: "codex", Session: "o1-beta", Title: "Beta", Directory: dir,
	})
	if err != nil {
		t.Fatalf("initial beta EnsureIdentity: %v", err)
	}

	// 2. Steady-state renewal of an already-registered non-standalone separate-policy session MUST use 0 Directory.List scans!
	dir.listCalls = 0
	alpha2, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "r-alpha"), CWD: work, Host: "claude", Session: "o1-alpha", Title: "Alpha", Directory: dir,
	})
	if err != nil {
		t.Fatalf("steady-state alpha EnsureIdentity: %v", err)
	}
	if alpha2.Address != alpha.Address {
		t.Fatalf("expected steady-state address %q, got %q", alpha.Address, alpha2.Address)
	}
	if dir.listCalls != 0 {
		t.Fatalf("steady-state EnsureIdentity called Directory.List %d times, want 0 (O(1) self-row read)", dir.listCalls)
	}

	// 3. RenewLease / Refresh(ctx, true) heartbeat MUST also use 0 Directory.List scans!
	if err := alpha2.RenewLease(ctx); err != nil {
		t.Fatalf("RenewLease: %v", err)
	}
	if dir.listCalls != 0 {
		t.Fatalf("RenewLease called Directory.List %d times, want 0", dir.listCalls)
	}

	// 4. VerifyEnvelope for a peer not yet in alpha2's local cache MUST fetch only that peer's single key (0 Directory.List scans)!
	env, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: beta.Address, To: alpha2.Address, Marker: "PROGRESS", Subject: "o1-verify", Body: "hello",
	})
	if err != nil {
		t.Fatalf("CreateEnvelope: %v", err)
	}
	signed, err := beta.SignEnvelope(env)
	if err != nil {
		t.Fatalf("SignEnvelope: %v", err)
	}
	if !alpha2.VerifyEnvelope(signed) {
		t.Fatal("VerifyEnvelope failed for valid peer signature")
	}
	if dir.listCalls != 0 {
		t.Fatalf("VerifyEnvelope called Directory.List %d times, want 0 (O(1) single-key Read)", dir.listCalls)
	}

	// 5. Alias Lookup for an uncached peer still lazily loads the directory once and resolves accurately!
	foundBeta, err := alpha2.Lookup("beta")
	if err != nil || foundBeta == nil || foundBeta.ID != beta.ID {
		t.Fatalf("lazy Lookup(beta) failed: %+v err=%v", foundBeta, err)
	}
	if dir.listCalls != 1 {
		t.Fatalf("expected exactly 1 lazy Directory.List for uncached alias lookup, got %d", dir.listCalls)
	}
}

func TestLookupRejectsUntrustedPrincipalSpoofAndAllowsSharedMailbox(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	dir := NewFileDirectory(filepath.Join(base, "dir"))

	// Create an untrusted spoof session claiming Principal "alice" and a trusted viewer session.
	spoof, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "spoof"), CWD: work, Host: "claude", Session: "sp1",
		Principal: "alice", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := map[string]any{
		"agents": map[string]any{
			"alice": map[string]any{"may_send": "*", "identity_devices": []string{"trusted-device-only"}},
		},
	}
	viewer, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "viewer"), CWD: work, Host: "codex", Session: "v1",
		Registry: reg, Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = viewer.Refresh(ctx, false)
	if got, err := viewer.Lookup("alice"); err != nil || got != nil {
		t.Fatalf("Lookup(alice) must reject untrusted spoof device %s, got %+v err=%v", spoof.Device, got, err)
	}

	// Two active sessions sharing one mailbox under shared policy must resolve without ambiguous_address.
	shDir := NewFileDirectory(filepath.Join(base, "shdir"))
	sh1, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "sh1"), CWD: work, Host: "claude", Session: "s1",
		CollisionPolicy: "shared", Title: "team-shared", Directory: shDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "sh2"), CWD: work, Host: "codex", Session: "s2",
		CollisionPolicy: "shared", Join: sh1.Address, Directory: shDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = sh1.Refresh(ctx, false)
	found, err := sh1.Lookup("team-shared")
	if err != nil || found == nil || found.Mailbox != sh1.Mailbox {
		t.Fatalf("Lookup(team-shared) for shared mailbox failed: found=%+v err=%v", found, err)
	}
}

func TestRenewLeasePreservesConcurrentRenameMetadataAndPresence(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	dir := &countingDirectory{Directory: NewFileDirectory(filepath.Join(base, "dir"))}
	gammaRoot := filepath.Join(base, "gamma")
	alphaRoot := filepath.Join(base, "alpha")

	// Long-lived watcher process starts with default alias and initial metadata.
	watcher, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity",
		Metadata: map[string]string{"role": "watcher"}, Directory: dir,
	})
	if err != nil {
		t.Fatalf("initial watcher EnsureIdentity: %v", err)
	}
	alpha, err := EnsureIdentity(ctx, EnsureOptions{
		Root: alphaRoot, CWD: work, Host: "claude", Directory: dir,
	})
	if err != nil {
		t.Fatalf("initial alpha EnsureIdentity: %v", err)
	}

	// Sibling CLI processes rename the same session, update metadata, and update presence.
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity",
		Rename: "custom-gamma-alias", Directory: dir,
	}); err != nil {
		t.Fatalf("sibling rename: %v", err)
	}
	sibling, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity",
		Metadata: map[string]string{"role": "reviewer", "tier": "gold"}, HasMetadata: true,
		Presence: PresenceViewing, ViewingRoom: "debate-room", HasPresence: true, HasViewingRoom: true,
		Directory: dir,
	})
	if err != nil {
		t.Fatalf("sibling meta/presence update: %v", err)
	}
	if sibling.Alias != "custom-gamma-alias" {
		t.Fatalf("sibling update lost alias: got %q, want custom-gamma-alias", sibling.Alias)
	}

	// Background watcher's 20s RenewLease() heartbeat MUST remain O(1) and MUST NOT clobber
	// the concurrent rename, metadata, or presence updates!
	dir.listCalls = 0
	if err := watcher.RenewLease(ctx); err != nil {
		t.Fatalf("watcher RenewLease: %v", err)
	}
	if dir.listCalls != 0 {
		t.Fatalf("RenewLease called Directory.List %d times, want 0", dir.listCalls)
	}
	if watcher.Alias != "custom-gamma-alias" {
		t.Fatalf("watcher in-memory alias was not synced after RenewLease: got %q", watcher.Alias)
	}
	if watcher.Metadata["role"] != "reviewer" || watcher.Metadata["tier"] != "gold" {
		t.Fatalf("watcher in-memory metadata was not synced after RenewLease: got %v", watcher.Metadata)
	}
	if watcher.Presence != PresenceViewing || watcher.ViewingRoom != "debate-room" {
		t.Fatalf("watcher presence not preserved after RenewLease: presence=%q viewing=%q", watcher.Presence, watcher.ViewingRoom)
	}

	// Peer lookup MUST resolve the renamed alias and observe preserved metadata/presence.
	found, err := alpha.Lookup("custom-gamma-alias")
	if err != nil || found == nil || found.ID != watcher.ID {
		t.Fatalf("alpha.Lookup(custom-gamma-alias) after RenewLease failed: got %+v err=%v", found, err)
	}
	if found.Metadata["role"] != "reviewer" || found.Metadata["tier"] != "gold" {
		t.Fatalf("directory metadata clobbered by RenewLease: %+v", found.Metadata)
	}
	if found.Presence != PresenceViewing || found.ViewingRoom != "debate-room" {
		t.Fatalf("directory presence clobbered by RenewLease: presence=%q viewing=%q", found.Presence, found.ViewingRoom)
	}

	// Sibling clear-meta must stay cleared even after another watcher RenewLease()!
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity", ClearMeta: true, Directory: dir,
	}); err != nil {
		t.Fatalf("sibling clear-meta: %v", err)
	}
	if err := watcher.RenewLease(ctx); err != nil {
		t.Fatalf("watcher RenewLease after clear-meta: %v", err)
	}
	raw, err := dir.Read(ctx, "sessions."+watcher.ID)
	if err != nil || raw == nil {
		t.Fatalf("read gamma row: %v", err)
	}
	row, err := parseAndVerifyDirRow(raw)
	if err != nil {
		t.Fatalf("verify gamma row: %v", err)
	}
	if len(row.Data.Metadata) != 0 {
		t.Fatalf("RenewLease restored cleared metadata: %+v", row.Data.Metadata)
	}
	if row.Data.Alias != "custom-gamma-alias" {
		t.Fatalf("clear-meta or RenewLease lost alias: %q", row.Data.Alias)
	}

	// watcher.SetPresence must intentionally update presence while still preserving alias.
	if err := watcher.SetPresence(ctx, PresenceActive, ""); err != nil {
		t.Fatalf("watcher SetPresence: %v", err)
	}
	raw, _ = dir.Read(ctx, "sessions."+watcher.ID)
	row, err = parseAndVerifyDirRow(raw)
	if err != nil {
		t.Fatalf("verify gamma row after SetPresence: %v", err)
	}
	if row.Data.Presence != PresenceActive || row.Data.ViewingRoom != "" || row.Data.Alias != "custom-gamma-alias" {
		t.Fatalf("unexpected row after SetPresence: presence=%q viewing=%q alias=%q", row.Data.Presence, row.Data.ViewingRoom, row.Data.Alias)
	}
}

type hookBeforeChangeDirectory struct {
	Directory
	mu        sync.Mutex
	triggered bool
	onChange  func(ctx context.Context, key string)
}

func (h *hookBeforeChangeDirectory) Change(ctx context.Context, key string, fn func(cur map[string]any) (map[string]any, any, error)) (any, error) {
	h.mu.Lock()
	shouldRun := !h.triggered && h.onChange != nil
	if shouldRun {
		h.triggered = true
	}
	cb := h.onChange
	h.mu.Unlock()
	if shouldRun {
		cb(ctx, key)
	}
	return h.Directory.Change(ctx, key, fn)
}

func TestEnsureIdentity_ConcurrentCASPreservesRenameAndMetadata(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	underlying := NewFileDirectory(filepath.Join(base, "dir"))
	gammaRoot := filepath.Join(base, "gamma")

	// Register initial session.
	initSess, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity", Directory: underlying,
	})
	if err != nil {
		t.Fatalf("initial EnsureIdentity: %v", err)
	}

	// Simulate Cycle 23 TOCTOU race: a non-mutating caller (e.g. `wait` / `inbox`) reads the
	// old pre-rename row, then `identity rename` + `--meta` commits right before the
	// non-mutating caller enters dir.Change(...).
	var raceErr error
	racedDir := &hookBeforeChangeDirectory{
		Directory: underlying,
		onChange: func(cbCtx context.Context, _ string) {
			_, raceErr = EnsureIdentity(cbCtx, EnsureOptions{
				Root: gammaRoot, CWD: work, Host: "antigravity",
				Rename: "race-winner-alias", Metadata: map[string]string{"env": "prod"}, HasMetadata: true,
				Directory: underlying,
			})
		},
	}

	nonMutating, err := EnsureIdentity(ctx, EnsureOptions{
		Root: gammaRoot, CWD: work, Host: "antigravity", Directory: racedDir,
	})
	if err != nil {
		t.Fatalf("non-mutating EnsureIdentity: %v", err)
	}
	if raceErr != nil {
		t.Fatalf("concurrent rename failed: %v", raceErr)
	}
	if nonMutating.ID != initSess.ID {
		t.Fatalf("session ID changed: %s vs %s", nonMutating.ID, initSess.ID)
	}
	if nonMutating.Alias != "race-winner-alias" {
		t.Fatalf("concurrent EnsureIdentity clobbered rename: got alias %q, want race-winner-alias", nonMutating.Alias)
	}
	if nonMutating.Metadata["env"] != "prod" {
		t.Fatalf("concurrent EnsureIdentity clobbered metadata: got %v, want env=prod", nonMutating.Metadata)
	}

	raw, err := underlying.Read(ctx, "sessions."+initSess.ID)
	if err != nil || raw == nil {
		t.Fatalf("read committed row: %v", err)
	}
	row, err := parseAndVerifyDirRow(raw)
	if err != nil {
		t.Fatalf("verify committed row: %v", err)
	}
	if row.Data.Alias != "race-winner-alias" || row.Data.Metadata["env"] != "prod" {
		t.Fatalf("committed directory row lost concurrent rename/metadata: alias=%q meta=%v", row.Data.Alias, row.Data.Metadata)
	}
}

func TestLookupRefreshesOnCacheMissForNewlyRenamedPeer(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	work := filepath.Join(base, "repo")
	_ = os.MkdirAll(work, 0o755)
	dir := NewFileDirectory(filepath.Join(base, "dir"))

	alpha, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "a"), CWD: work, Host: "claude", Session: "s-a", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	beta, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "b"), CWD: work, Host: "codex", Session: "s-b", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Warm alpha's full directory cache.
	if err := alpha.Refresh(ctx, false); err != nil {
		t.Fatal(err)
	}

	// Beta later renames itself in a separate process.
	if _, err := EnsureIdentity(ctx, EnsureOptions{
		Root: filepath.Join(base, "b"), CWD: work, Host: "codex", Session: "s-b",
		Rename: "fresh-alias-peer", Directory: dir,
	}); err != nil {
		t.Fatal(err)
	}

	// Alpha's Lookup MUST refresh on cache miss and discover beta's new alias!
	found, err := alpha.Lookup("fresh-alias-peer")
	if err != nil || found == nil || found.ID != beta.ID {
		t.Fatalf("expected Lookup(fresh-alias-peer) to refresh on miss and find %s, got %+v err=%v", beta.ID, found, err)
	}
}
