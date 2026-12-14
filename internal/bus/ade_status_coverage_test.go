package bus

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// Decode the CLI/MCP response into the subset of the wire contract each test consumes.
func adeStatusDecode[T, Input any](t *testing.T, input Input) T {
	t.Helper()
	raw, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func adeStatusConfig(t *testing.T, fixture string) *config.Config {
	t.Helper()
	var cfg config.Config
	if err := json.Unmarshal([]byte(fixture), &cfg.Raw); err != nil {
		t.Fatal(err)
	}
	cfg.Raw["root"] = t.TempDir()
	return &cfg
}

func adeStatusWrite(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestADEStatusTransportDefaults(t *testing.T) {
	local := BackboneSummary(adeStatusConfig(t, `{"adapters":{"unused":null}}`))
	if local["type"] != "local" || local["adapter"] != nil || local["stream"] != nil {
		t.Fatalf("unexpected unconfigured backbone: %v", local)
	}
	summary := BackboneSummary(adeStatusConfig(t, `{"adapters":{"nats":{}},"routes":["nats"]}`))
	servers := adeStatusDecode[[]string](t, summary["servers"])
	if summary["type"] != "nats" || summary["namespace"] != "bus" || !slices.Equal(servers, []string{"nats://127.0.0.1:4222"}) {
		t.Fatalf("unexpected default broker metadata: %v", summary)
	}
}

func TestADEStatusDescriptors(t *testing.T) {
	cfg := adeStatusConfig(t, `{"update":{"channel":"preview","policy":"manual","check_interval_hours":6,"repo":"example/feed"}}`)
	root := cfg.Root()
	path := filepath.Join(root, "service.json")
	for _, invalid := range []string{"{", "null"} {
		adeStatusWrite(t, path, invalid)
		service := ReadServiceDescriptor(root)
		if service["path"] != path || service["installed"] != false || service["running"] != false {
			t.Fatalf("invalid descriptor reported active service: %v", service)
		}
	}
	adeStatusWrite(t, path, fmt.Sprintf(`{"running":true,"installed":true,"path":"ignored",%q:"dummy"}`, "credentials"))
	service := ReadServiceDescriptor(root)
	if service["running"] != true || service["path"] != path || service["credentials"] != "[redacted]" {
		t.Fatal("service path or redaction missing")
	}

	env := map[string]string{"XDG_CONFIG_HOME": root}
	saved := filepath.Join(root, "agent-bus", "update-state.json")
	defaults := ReadUpdateDescriptor(cfg, env)
	if defaults["channel"] != "preview" || defaults["policy"] != "manual" || defaults["repo"] != "example/feed" || defaults["check_interval_h"] != 6 || defaults["state_path"] != saved || defaults["update_available"] != false {
		t.Fatalf("unexpected update policy: %v", defaults)
	}
	adeStatusWrite(t, saved, "{")
	if broken := ReadUpdateDescriptor(cfg, env); broken["staged_version"] != nil || broken["update_available"] != false {
		t.Fatal("torn update state should leave defaults intact")
	}
	adeStatusWrite(t, saved, fmt.Sprintf(`{"update_available":true,"staged_version":"3.0.0",%q:"dummy"}`, "private_key"))
	update := ReadUpdateDescriptor(cfg, env)
	if update["staged_version"] != "3.0.0" || update["update_available"] != true || update["channel"] != "preview" || update["private_key"] != "[redacted]" {
		t.Fatal("update state lost policy or redaction")
	}
}

type adeStatusPause struct {
	Paused bool
	ByAll  bool   `json:"paused_by_all"`
	At     string `json:"paused_at"`
	By     string `json:"paused_by"`
	Reason string `json:"pause_reason"`
}
type adeStatusRegistry struct {
	Mode   string
	Agents []string
}

func adeStatusAdapters() map[string]adapters.Adapter {
	return map[string]adapters.Adapter{
		"primary":   adapters.NewFakeAdapter(adapters.FakeOptions{Name: "primary"}),
		"secondary": adapters.NewFakeAdapter(adapters.FakeOptions{Name: "secondary"}),
	}
}

func TestADEStatusGlobalPausePrecedence(t *testing.T) {
	cfg := adeStatusConfig(t, `{"registry":{"agents":{"zulu":{},"alpha":{}}}}`)
	cfg.Profile = "review"
	st := EnsureStateDir(cfg.Root())
	defer st.Close()
	ctx := t.Context()
	if err := st.SetPaused(ctx, "ALL", true, "global maintenance", "coordinator"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetPaused(ctx, "primary", true, "local maintenance", "owner"); err != nil {
		t.Fatal(err)
	}
	bc := &Context{Config: cfg, State: st, Adapters: adeStatusAdapters()}
	status, err := BuildStatus(ctx, bc, StatusOptions{TransportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	registry := adeStatusDecode[adeStatusRegistry](t, status["registry"])
	if status["profile"] != "review" || registry.Mode != "closed (allowlist enforced)" || !slices.Equal(registry.Agents, []string{"alpha", "zulu"}) {
		t.Fatalf("profile or registry ordering missing: %+v", registry)
	}
	rows := adeStatusDecode[map[string]adeStatusPause](t, status["adapters"])
	first, second := rows["primary"], rows["secondary"]
	if status["paused_all"] != true || !first.Paused || !first.ByAll || first.Reason != "local maintenance" || first.By != "owner" || first.At == "" {
		t.Fatalf("local reason should take priority: %+v", first)
	}
	if !second.Paused || !second.ByAll || second.Reason != "global maintenance" || second.By != "coordinator" || second.At == "" {
		t.Fatalf("expected inherited global pause: %+v", second)
	}
	if err := st.SetPaused(ctx, "ALL", false); err != nil {
		t.Fatal(err)
	}
	resumed, err := BuildStatus(ctx, bc, StatusOptions{TransportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	rows = adeStatusDecode[map[string]adeStatusPause](t, resumed["adapters"])
	if resumed["paused_all"] != false || !rows["primary"].Paused || rows["primary"].ByAll || rows["secondary"].Paused {
		t.Fatalf("global resume cleared an individual pause: %+v", rows)
	}
}

func TestADEStatusInventories(t *testing.T) {
	ctx := t.Context()
	cfg := adeStatusConfig(t, `{"agent":"reviewer"}`)
	root := cfg.Root()
	st := EnsureStateDir(root)
	defer st.Close()
	adeStatusWrite(t, filepath.Join(root, "state", "rooms", "review.json"), `{"name":"review","state":"open"}`)
	adeStatusWrite(t, filepath.Join(root, "state", "rooms", "past.json"), `{"name":"past","state":"archived"}`)
	queue := filepath.Join(root, "records")
	adeStatusWrite(t, filepath.Join(queue, "done", "legacy.json"), `{"status":"done"}`)
	adeStatusWrite(t, filepath.Join(queue, "failed", "latest.json"), `{"status":"done","state":"failed"}`)
	adeStatusWrite(t, filepath.Join(queue, "done", "ignored.json"), `{"state":"unknown"}`)
	if _, err := protocol.InitKeys(root, nil); err != nil {
		t.Fatal(err)
	}
	reg, err := protocol.OpenRegistry(protocol.RegistryOptions{Root: root, Publishers: []string{"reviewer"}})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	if _, err := reg.SwitchWireCodec(ctx, protocol.WireCodecProtobufV2, false, protocol.PublishOptions{Actor: "reviewer"}); err != nil {
		t.Fatal(err)
	}
	bc := &Context{
		Config: cfg, State: st, Sink: state.NewRecordSink(queue, ""), Router: router.New(router.Options{State: st, RawConfig: cfg.Raw}),
		Identity: &identity.Session{Principal: "reviewer", Address: "reviewer-session"}, Protocol: protocol.OpenRuntime(reg, "reviewer-session"),
	}
	status, err := BuildStatus(ctx, bc)
	if err != nil {
		t.Fatal(err)
	}
	rooms := adeStatusDecode[map[string]int](t, status["rooms"])
	counts := adeStatusDecode[map[string]int](t, status["records"])
	if rooms["open"] != 1 || rooms["archived"] != 1 || counts["failed"] != 1 || counts["done"] != 1 || len(counts) != 4 {
		t.Fatalf("wrong inventories: %v %v", rooms, counts)
	}
	if status["active_wire_codec"] != protocol.WireCodecProtobufV2 {
		t.Fatalf("wrong wire codec: %v", status["active_wire_codec"])
	}
	id := adeStatusDecode[map[string]json.RawMessage](t, status["identity"])
	if string(id["address"]) != `"reviewer-session"` {
		t.Fatalf("missing endpoint: %s", id["address"])
	}
	transport, err := BuildStatus(ctx, bc, StatusOptions{TransportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"records", "rooms", "extensions", "active_wire_codec", "service"} {
		if _, ok := transport[key]; ok {
			t.Fatalf("transport-only loaded %s", key)
		}
	}
}

type adeStatusUnavailableRows struct{ state.KVRows }

func (adeStatusUnavailableRows) List(context.Context, string) ([]string, error) {
	return nil, io.ErrUnexpectedEOF
}

type adeStatusPauseFailure struct{ state.Store }

func (adeStatusPauseFailure) PausedList(context.Context) (map[string]string, error) {
	return nil, io.ErrUnexpectedEOF
}

func TestADEStatusUnavailableInventory(t *testing.T) {
	cfg := adeStatusConfig(t, `{}`)
	ctx := t.Context()
	st := EnsureStateDir(cfg.Root())
	defer st.Close()
	if err := st.SetPaused(ctx, "primary", true, "repair"); err != nil {
		t.Fatal(err)
	}
	adeStatusWrite(t, filepath.Join(cfg.Root(), "state", "rooms"), "unavailable")
	bc := &Context{Config: cfg, State: adeStatusPauseFailure{st}, Adapters: adeStatusAdapters(), Router: router.New(router.Options{State: st}), Sink: state.NewKVRecordSink(adeStatusUnavailableRows{}, "")}
	status, err := BuildStatus(ctx, bc)
	if err != nil {
		t.Fatal(err)
	}
	if !adeStatusDecode[map[string]bool](t, status["records"])["unavailable"] {
		t.Fatal("record lookup failure read as an empty queue")
	}
	rows := adeStatusDecode[map[string]adeStatusPause](t, status["adapters"])
	if rows["primary"] != (adeStatusPause{Paused: true}) || rows["secondary"].Paused {
		t.Fatalf("individual pause fallback: %+v", rows)
	}
	rooms := adeStatusDecode[map[string]int](t, status["rooms"])
	if rooms["open"] != 0 || rooms["archived"] != 0 {
		t.Fatalf("unexpected room counts: %+v", rooms)
	}
	bc.State = nil
	without, err := BuildStatus(ctx, bc, StatusOptions{TransportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if adeStatusDecode[map[string]adeStatusPause](t, without["adapters"])["primary"].Paused {
		t.Fatal("carried old pause into stateless read")
	}
}

type adeStatusExtension struct {
	Type, Mode, Storage, Version string
	Installed, Paused, Enabled   bool
	Markers, Rooms               []string
	Checkpoint                   extensions.Checkpoint
	DLQCount                     int    `json:"dlq_count"`
	InstallDir                   string `json:"install_dir"`
	DataDir                      string `json:"data_dir"`
	FSMState                     string `json:"fsm_state"`
	Supervisor                   string `json:"supervisor_id"`
	Health                       map[string]string
	LastSeq                      *uint64 `json:"last_seq"`
	LastError                    *string `json:"last_error"`
	NextRetry                    *string `json:"next_retry_at"`
	Restarts                     int     `json:"restarts_total"`
}

func adeStatusInstall(t *testing.T, store extensions.PackageStore, name, mode string) *extensions.InstalledExtensionRecord {
	t.Helper()
	const version = "1.2.3"
	archive := []byte("fixture for " + name)
	digest := fmt.Sprintf("%x", sha256.Sum256(archive))
	rec := &extensions.InstalledExtensionRecord{
		SchemaVersion: 1, Name: name, Version: version, Enabled: true, Mode: mode,
		BlobKey: extensions.PackageBlobKey(name, version, digest), TarballSHA256: digest, EntrypointSHA256: digest,
		Rooms: []string{"review"}, Markers: []string{"PROGRESS"},
		Manifest: extensions.ExtensionManifest{
			SchemaVersion: 1, Name: name, Version: version, ProtocolVersion: extensions.SubprocessProtocolVersion, Type: "subprocess", DefaultMode: extensions.ModeTap,
			Runtime:  extensions.ExtensionRuntimeSpec{Command: "node", Entrypoint: "main.js"},
			Artifact: extensions.ExtensionArtifactSpec{Filename: "worker.tar.gz", SHA256: digest, EntrypointSHA256: digest},
		},
	}
	// Only the registry metadata is available. Status should never hydrate or launch a worker.
	if _, err := store.UpdateRecord(t.Context(), rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func adeStatusProgress(t *testing.T, dir, name string) {
	t.Helper()
	ctx := t.Context()
	local := extensions.NewFileExtensionStore(dir, false)
	defer local.Close()
	seq := uint64(42)
	if _, err := local.SetCheckpoint(ctx, name, &seq, nil); err != nil {
		t.Fatal(err)
	}
	if err := local.SetPaused(ctx, name, true); err != nil {
		t.Fatal(err)
	}
	if _, err := local.AddDeadLetter(ctx, name, extensions.DeadLetterRecord{ID: "pending", Extension: name, Seq: &seq, Attempts: 2}); err != nil {
		t.Fatal(err)
	}
}

func TestADEStatusLocalExtensions(t *testing.T) {
	ctx := t.Context()
	cfg := adeStatusConfig(t, `{"agent":"reviewer","routes":["local"],"extensions":{
 "audit":{"type":"fake","enabled":false,"mode":"tap","rooms":["build"],"markers":["answer"]},
 "static":{"type":"fake"}}}`)
	if backbone := BackboneSummary(cfg); backbone["adapter"] != "local" || backbone["type"] != "local" {
		t.Fatalf("unexpected route %v", backbone)
	}
	dir := filepath.Join(cfg.Root(), "state")
	store := extensions.NewFilePackageStore(dir)
	defer store.Close()
	adeStatusInstall(t, store, "audit", extensions.ModeBridge)
	rec := adeStatusInstall(t, store, "worker", "")
	adeStatusInstall(t, store, "report", extensions.ModeReplicate)
	adeStatusProgress(t, dir, "audit")
	adeStatusProgress(t, dir, "worker")

	raw, err := ExtensionSummary(ctx, cfg, dir, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	rows := adeStatusDecode[map[string]adeStatusExtension](t, raw)
	audit := rows["audit"]
	if len(rows) != 4 || audit.Installed || audit.Type != "fake" || audit.Enabled || !audit.Paused || audit.Checkpoint.Seq != 42 || audit.DLQCount != 1 || !slices.Equal(audit.Markers, []string{"ANSWER"}) {
		t.Fatalf("static configuration must take priority: %+v", audit)
	}
	worker := rows["worker"]
	if !worker.Installed || !worker.Enabled || worker.Storage != "filesystem" || worker.Mode != extensions.ModeTap || worker.Version != rec.Version || !worker.Paused || worker.DLQCount != 1 || worker.Checkpoint.Seq != 42 {
		t.Fatalf("missing package defaults or local progress: %+v", worker)
	}
	if worker.InstallDir != extensions.PackageInstallDir(dir, rec.Name, rec.Version, rec.TarballSHA256) || worker.DataDir != extensions.PackageDataDir(dir, rec.Name) || rows["report"].Mode != extensions.ModeReplicate {
		t.Fatal("incorrect install paths or explicit mode")
	}
	if _, err := os.Stat(worker.InstallDir); !os.IsNotExist(err) {
		t.Fatalf("status hydrated package: %v", err)
	}
	for _, name := range []string{"static", "worker", "audit"} {
		selected, err := ExtensionSummary(ctx, cfg, dir, nil, name)
		if err != nil || len(selected) != 1 || selected[name] == nil {
			t.Fatalf("filter %q: %v %v", name, selected, err)
		}
	}
	if missing, err := ExtensionSummary(ctx, cfg, dir, nil, "absent"); missing != nil || !buserr.HasCode(err, "not_found") {
		t.Fatalf("missing package: %v %v", missing, err)
	}
}

func TestADEStatusExtensionErrors(t *testing.T) {
	ctx := t.Context()
	cfg := adeStatusConfig(t, `{"extensions":{"broken":{"type":"unknown"},"static":{"type":"fake"}}}`)
	dir := filepath.Join(cfg.Root(), "state")
	if _, err := ExtensionSummary(ctx, cfg, dir, nil, "broken"); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("bad extension configuration: %v", err)
	}
	adeStatusWrite(t, filepath.Join(dir, "extensions", "registry"), "not a directory")
	visible, err := ExtensionSummary(ctx, cfg, dir, nil, "static")
	if err != nil || len(visible) != 1 || visible["static"] == nil {
		t.Fatalf("unavailable registry hid static extension: %v %v", visible, err)
	}
}

func TestADEStatusSupervisorSnapshots(t *testing.T) {
	ctx := t.Context()
	_, url := startBusPoolTestNats(t)
	configFor := func(namespace string) *config.Config {
		return adeStatusConfig(t, fmt.Sprintf(`{"agent":"reviewer","adapters":{"broker":{"type":"nats","servers":[%q],"namespace":%q}},"extensions":{"static":{"type":"fake"}}}`, url, namespace))
	}
	cfg := configFor("worker-status")
	dir := filepath.Join(cfg.Root(), "state")
	pool := natsutil.NewConnectionPool()
	defer pool.CloseAll()
	js, cc, release, err := OpenNatsJS(ctx, cfg, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	store, err := extensions.NewNatsPackageStoreWithClient(js, cc.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	adeStatusInstall(t, store, "retrying", extensions.ModeTap)
	adeStatusInstall(t, store, "ready", extensions.ModeTap)
	adeStatusProgress(t, dir, "ready")
	buckets, err := natsutil.ExtensionPackageBuckets(cc.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	states, err := js.KV(buckets.State, true)
	if err != nil {
		t.Fatal(err)
	}
	const retryAt = "2026-12-14T12:00:00Z"
	for name, payload := range map[string]string{
		"retrying": `{"name":"retrying","supervisor_id":"worker-a","fsm_state":"backoff","driver":"subprocess","runtime":"node","paused":true,"restarts_total":3,"last_error":"delivery failed","last_seq":52,"dlq_count":4,"next_retry_at":"` + retryAt + fmt.Sprintf(`","health":{"queue":"busy",%q:"dummy"}}`, "credentials"),
		"ready":    `{"name":"ready","supervisor_id":"worker-b","fsm_state":"ready"}`,
	} {
		if _, err := states.Put(name, []byte(payload)); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := ExtensionSummaryWithPool(ctx, cfg, dir, nil, pool, "")
	if err != nil {
		t.Fatal(err)
	}
	rows := adeStatusDecode[map[string]adeStatusExtension](t, raw)
	retry := rows["retrying"]
	if retry.Storage != "nats-jetstream" || retry.FSMState != "backoff" || retry.Supervisor != "worker-a" || !retry.Paused || retry.Restarts != 3 || retry.DLQCount != 4 {
		t.Fatalf("supervisor state missing: %+v", retry)
	}
	if retry.LastSeq == nil || *retry.LastSeq != 52 || retry.LastError == nil || *retry.LastError != "delivery failed" || retry.NextRetry == nil || *retry.NextRetry != retryAt {
		t.Fatal("retry metadata missing")
	}
	if retry.Health["queue"] != "busy" || retry.Health["credentials"] != "[redacted]" {
		t.Fatal("expected redacted supervisor health")
	}
	ready := rows["ready"]
	if !ready.Paused || ready.DLQCount != 1 || ready.Checkpoint.Seq != 42 || ready.LastSeq != nil || ready.LastError != nil || ready.NextRetry != nil || ready.Health != nil {
		t.Fatalf("empty snapshot must preserve local pause and dead letters: %+v", ready)
	}

	invalid := configFor("invalid namespace")
	onlyStatic, err := ExtensionSummaryWithPool(ctx, invalid, filepath.Join(invalid.Root(), "state"), nil, pool, "")
	if err != nil || len(onlyStatic) != 1 || onlyStatic["static"] == nil {
		t.Fatalf("invalid namespace leaked installed extensions: %v %v", onlyStatic, err)
	}
}
