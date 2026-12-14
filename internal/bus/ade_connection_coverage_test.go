package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nats-io/nats.go"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/state"
)

// Decode fixtures through the same JSON boundary as a profile and give each
// connection its own empty root. No configuration is taken from a real profile.
func adeConnectionConfig(t *testing.T, profile string) *config.Config {
	t.Helper()
	cfg := &config.Config{}
	if err := json.Unmarshal([]byte(profile), &cfg.Raw); err != nil || cfg.Raw == nil {
		t.Fatalf("invalid fixture: %v", err)
	}
	return cfg
}

func adeConnectionOptions(t *testing.T, profile string) OpenOptions {
	t.Helper()
	cfg := adeConnectionConfig(t, profile)
	root := t.TempDir()
	cfg.Raw["root"] = root
	return OpenOptions{Config: cfg, CWD: root, Env: map[string]string{"HOME": root, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": "fixture-session"}}
}
func openADEConnection(t *testing.T, ctx context.Context, opts OpenOptions) *Context {
	t.Helper()
	c, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := c.Close(); err != nil {
			t.Error(err)
		}
	})
	return c
}

func TestADEConnectionAdapterMapping(t *testing.T) {
	opts := adeConnectionOptions(t, `{
 "agent":"reader","adapters":{
   "archive":{"type":"local","max_size":49152},
   "chat":{"type":"slack","max_size":32768,"users":{"reader":"fixture","empty":null},"display_names":{"reader":"Reader"}},
   "live":{"type":"nats","namespace":"review","wire_codec":" json-v1 ","max_size":8192,"poll_ms":1500},
   "mock":{"type":"fake"},"inactive":false
 },
 "registry":{"roles":{"mentors":["reviewer","guide",null,""]},"agents":{"reader":{"addresses":{"archive":"reader-archive","chat":""}},"guide":{}}},
 "rooms":{"admins":["mentors","author"]},
 "record":{"ticket_pattern":"[a-z]+"}
 }`)
	opts.NoRegister = true
	c := openADEConnection(t, t.Context(), opts)
	if len(c.Adapters) != 4 || c.AddressFor("reader", c.Adapters["archive"]) != "reader-archive" {
		t.Fatal("adapter address was not resolved")
	}
	if c.AddressFor("reader", nil) != "reader" || c.AddressFor("reader", c.Adapters["chat"]) != "reader" || c.AddressFor("guide", c.Adapters["chat"]) != "guide" || c.AddressFor("guest", c.Adapters["archive"]) != "guest" {
		t.Fatal("registry fallback changed caller identity")
	}
	if got := resolveRoomAdmins(c.Config.Raw); !slices.Equal(got, []string{"reviewer", "guide", "author"}) {
		t.Fatalf("resolved admins=%v", got)
	}
	if c.PrincipalOf("") != "" || c.PrincipalOf("unmapped") != "unmapped" {
		t.Fatal("unexpected passive principal")
	}
	for _, tc := range []struct {
		name, kind, want string
		max              int
	}{
		{"archive", "", "local", 49152}, {"chat", "", "slack", 32768}, {"live", "", "nats", 8192},
		{"archive", "fake", "fake", 0}, {"local", "", "local", 0},
	} {
		ad, err := AdapterFactory(c.Config, opts.Env, tc.name, tc.kind, "other")
		if err != nil {
			t.Fatal(err)
		}
		if ad.Type() != tc.want || ad.Name() != tc.name || ad.Agent() != "other" || tc.max != 0 && ad.Capabilities().MaxSize != tc.max {
			t.Errorf("bad %q adapter: kind=%s max=%d", tc.name, ad.Type(), ad.Capabilities().MaxSize)
		}
		if err := ad.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := AdapterFactory(c.Config, opts.Env, "unavailable", "", "reader"); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("unknown adapter error=%v", err)
	}
	if c.Adapters["archive"].Type() != "local" {
		t.Fatal("factory override mutated original adapter")
	}
}

func TestADEConnectionTypedSettings(t *testing.T) {
	names := []string{"one", "two"}
	got := anyToStrings(names)
	got[0] = "changed"
	if names[0] != "one" || !slices.Equal(anyToStrings("reader"), []string{"reader"}) || anyToStrings("") != nil || anyToStrings(nil) != nil {
		t.Fatal("admin normalization did not isolate input")
	}
	cfg := adeConnectionConfig(t, `{"valid":"value","unused":3}`)
	if !maps.Equal(strMapFromAny(cfg.Raw), map[string]string{"valid": "value"}) || strMapFromAny(names) != nil {
		t.Fatal("display names should only retain strings")
	}
	for _, n := range []int{0, 1, 42} {
		one, a := intFromAny(n)
		two, b := intFromAny(int64(n))
		three, c := intFromAny(float64(n))
		four, d := intFromAny(json.Number(fmt.Sprint(n)))
		if !a || !b || !c || !d || one != n || two != n || three != n || four != n {
			t.Fatalf("size %d did not survive decoding", n)
		}
	}
	if _, ok := intFromAny(json.Number("1.5")); ok {
		t.Fatal("noninteger JSON number accepted")
	}
	if _, ok := intFromAny("42"); ok {
		t.Fatal("string size accepted")
	}
	for _, value := range []string{"1", " YeS ", "TRUE", "on"} {
		if !isTruthyEnv(value) {
			t.Errorf("flag %q ignored", value)
		}
	}
	if isTruthyEnv("off") {
		t.Fatal("off flag enabled")
	}
}

func TestADEConnectionHostBinding(t *testing.T) {
	ctx := WithHostActor(t.Context(), HostActor{Kind: "agent", Principal: "builder"})
	for _, opts := range []OpenOptions{{ActorKind: "operator"}, {Agent: "other"}} {
		if _, err := Open(ctx, opts); !buserr.HasCode(err, "usage") {
			t.Fatalf("expected host conflict, got %v", err)
		}
	}
	opts := adeConnectionOptions(t, `{"agent":"fallback","identity":{"collision_policy":"separate"},"adapters":{"mock":{"type":"fake"}}}`)
	opts.Env["AGENT_BUS_PRESENCE"] = "viewing"
	opts.Env["AGENT_BUS_VIEWING_ROOM"] = "review"
	opts.Metadata = map[string]string{"team": "docs"}
	c := openADEConnection(t, ctx, opts)
	id := c.Identity
	if id == nil || c.Principal != "builder" || id.Principal != "builder" || id.Presence != "viewing" || id.ViewingRoom != "review" || id.Metadata["team"] != "docs" {
		t.Fatal("host principal or presence not applied")
	}
	if c.PrincipalOf(id.Address) != "builder" || c.PrincipalOf("unregistered") != "unregistered" {
		t.Fatal("session address did not resolve to expected principal")
	}
	signer := sessionReceiptIdentity{sess: id}
	receipt := adeConnectionConfig(t, `{"status":"loaded"}`).Raw
	receipt["session"] = signer.Address()
	receipt["agent"] = signer.AgentName()
	proof, err := signer.SignProtocolReceipt(receipt)
	if err != nil || !signer.VerifyProtocolReceipt(receipt, proof) {
		t.Fatalf("receipt verification failed: %v", err)
	}
	receipt["status"] = "current"
	if signer.VerifyProtocolReceipt(receipt, proof) {
		t.Fatal("modified receipt accepted")
	}
	opts.ExistingSession = true
	opts.ReadOnly = true
	existing := openADEConnection(t, ctx, opts)
	if existing.Identity.ID != id.ID || existing.Endpoint != c.Endpoint {
		t.Fatal("existing session changed on read")
	}
}

func TestADEConnectionOperatorAndPassiveModes(t *testing.T) {
	opts := adeConnectionOptions(t, `{"agent":"builder","operator":{"handle":"reader","name":"Reader"}}`)
	opts.Env["AGENT_BUS_ACTOR_KIND"] = "operator"
	opts.Host = "operator"
	opts.Session = "operator-session"
	opts.Title = "Operator"
	c := openADEConnection(t, t.Context(), opts)
	if c.Identity == nil || c.Identity.ActorKind != "operator" || c.Identity.Operator == nil || c.Identity.Operator.Handle != "reader" || c.Principal == "builder" || c.Principal != c.Endpoint {
		t.Fatal("standalone operator inherited configured agent")
	}
	passive := adeConnectionOptions(t, `{"adapters":{"mock":{"type":"fake"}}}`)
	passive.Env["AGENT_BUS_NO_REGISTER"] = " YES "
	passive.Offline = true
	status := openADEConnection(t, t.Context(), passive)
	if status.Identity != nil || status.Endpoint != "" || status.Adapters["mock"].Agent() != "status-probe" || status.Protocol != nil {
		t.Fatal("status-only connection unexpectedly registered")
	}
	t.Setenv("ADE_CONNECTION_TEST_VALUE", "first=second")
	passive.Env = nil
	passive.CWD = ""
	passive.SkipIdentity = true
	status = openADEConnection(t, t.Context(), passive)
	cwd, err := os.Getwd()
	if err != nil || status.CWD != cwd || status.Env["ADE_CONNECTION_TEST_VALUE"] != "first=second" {
		t.Fatal("process defaults did not preserve a value containing equals")
	}
}

type adeConnectionDirectory struct {
	identity.Directory
	closed int
}

func (d *adeConnectionDirectory) Close() error { d.closed++; return d.Directory.Close() }

func TestADEConnectionInitializationCleanup(t *testing.T) {
	for _, tc := range []struct {
		name, profile string
		envHandle     string
	}{
		{"operator-env", "{}", "bad handle"},
		{"operator-config", `{"operator":{"handle":"bad handle"}}`, ""},
		{"registry", `{"agent":"reader","protocol":{"registry":{"type":"invalid"}}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := adeConnectionOptions(t, tc.profile)
			opts.Env["AGENT_BUS_OPERATOR_HANDLE"] = tc.envHandle
			dir := &adeConnectionDirectory{Directory: identity.NewFileDirectory(t.TempDir())}
			opts.Directory = dir
			if c, err := Open(t.Context(), opts); err == nil || c != nil || dir.closed != 1 {
				t.Fatalf("expected failed open and one close, err=%v closed=%d", err, dir.closed)
			}
		})
	}
	unknown := adeConnectionOptions(t, `{"agent":"reader","adapters":{"future":{"type":"unknown"}}}`)
	unknown.SkipIdentity = true
	if _, err := Open(t.Context(), unknown); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("invalid adapter error=%v", err)
	}
	opts := adeConnectionOptions(t, `{}`)
	opts.Config = nil
	path := filepath.Join(opts.CWD, "invalid.json")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	opts.Env["AGENT_BUS_CONFIG"] = path
	if _, err := Open(t.Context(), opts); err == nil {
		t.Fatal("malformed profile accepted")
	}
	var empty *Context
	if err := empty.Close(); err != nil {
		t.Fatal(err)
	}
	registry, err := protocol.OpenRegistry(protocol.RegistryOptions{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	releases := 0
	partial := &Context{Registry: registry, Adapters: map[string]adapters.Adapter{"missing": nil}, releases: []func(){nil, func() { releases++ }}}
	if err := partial.Close(); err != nil || releases != 1 {
		t.Fatalf("partially initialized shutdown: releases=%d error=%v", releases, err)
	}
}

func TestADEConnectionActivationRoutes(t *testing.T) {
	routed := &protocol.ActivationRecord{Bundle: &protocol.Bundle{Routes: []string{"live"}}}
	idle := &protocol.ActivationRecord{Bundle: &protocol.Bundle{Routes: []string{"local"}}}
	for _, tc := range []struct {
		routes     []string
		prev, next *protocol.ActivationRecord
		want       bool
	}{
		{nil, nil, nil, true}, {[]string{"live"}, nil, nil, true}, {[]string{"local"}, routed, idle, true},
		{[]string{"local"}, idle, routed, true}, {[]string{"local"}, idle, idle, false},
		{[]string{"local"}, &protocol.ActivationRecord{}, &protocol.ActivationRecord{}, false},
	} {
		if got := isNatsAdapterActiveForBarrier("live", tc.routes, tc.prev, tc.next); got != tc.want {
			t.Fatalf("barrier got %v want %v", got, tc.want)
		}
	}
}

func TestADEConnectionNATSState(t *testing.T) {
	_, url := startBusPoolTestNats(t)
	makeOptions := func(t *testing.T, bucket string, provision bool) OpenOptions {
		t.Helper()
		opts := adeConnectionOptions(t, fmt.Sprintf(`{"agent":"worker","mailbox":{"type":"nats","namespace":"review","bucket":%q,"servers":[%q],"provision":%t}}`, bucket, url, provision))
		opts.SkipIdentity = true
		opts.Directory = identity.NewFileDirectory(t.TempDir())
		return opts
	}
	for _, part := range []string{"both", "state", "sink"} {
		t.Run(part, func(t *testing.T) {
			opts := makeOptions(t, "ade"+part, true)
			if part == "state" {
				opts.Sink = state.NewRecordSink(t.TempDir(), "")
			}
			if part == "sink" {
				opts.State = state.NewFileState(t.TempDir())
			}
			c := openADEConnection(t, t.Context(), opts)
			_, kvState := c.State.(*state.KVState)
			_, kvSink := c.Sink.(*state.KVRecordSink)
			if kvState != (part != "sink") || kvSink != (part != "state") || opts.State != nil && opts.State != c.State || opts.Sink != nil && opts.Sink != c.Sink {
				t.Fatalf("unexpected backing stores %T and %T", c.State, c.Sink)
			}
		})
	}
	for _, agent := range []string{"", "worker"} {
		opts := makeOptions(t, "adepassive", false)
		opts.Config.Raw["agent"] = agent
		opts.ReadOnly = true
		c := openADEConnection(t, t.Context(), opts)
		if _, ok := c.State.(*state.FileState); !ok {
			t.Fatalf("offline read state=%T", c.State)
		}
		if _, ok := c.Sink.(*state.RecordSink); !ok {
			t.Fatalf("offline read sink=%T", c.Sink)
		}
	}
	for _, missing := range []string{"state", "sink"} {
		opts := makeOptions(t, "ademissing", false)
		if missing == "sink" {
			opts.State = state.NewFileState(t.TempDir())
		}
		dir := &adeConnectionDirectory{Directory: opts.Directory}
		opts.Directory = dir
		if c, err := Open(t.Context(), opts); err == nil || c != nil || dir.closed != 1 {
			t.Fatalf("missing %s bucket: err=%v closed=%d", missing, err, dir.closed)
		}
	}
	// The mailbox directory defaults to its own shared namespace, even when
	// an explicit mailbox bucket is in use.
	opts := makeOptions(t, "adedefault", true)
	opts.Directory = nil
	c := openADEConnection(t, t.Context(), opts)
	if c.Directory.Type() != "nats" {
		t.Fatalf("directory type=%s", c.Directory.Type())
	}
	opts.Offline = true
	opts.Now = func() time.Time { return time.Unix(500, 0) }
	offline := openADEConnection(t, t.Context(), opts)
	if offline.Directory.Type() == "nats" || !offline.Now().Equal(opts.Now()) {
		t.Fatal("offline mode activated broker")
	}
}

func TestADEConnectionInjectedServices(t *testing.T) {
	ctx := WithHostActor(t.Context(), HostActor{Kind: "agent", Principal: "builder"})
	opts := adeConnectionOptions(t, `{"isolated":true,"registry":{},"rooms":{"admins":"admin"},"adapters":{"local":{"type":"local"}}}`)
	opts.Config.Profile = "review"
	opts.Env["AGENT_BUS_INVITE_SERVER"] = "fixture"
	opts.Events = events.NewBus()
	opts.Agent = "builder"
	opts.ActorKind = "agent"
	opts.Adapters = map[string]adapters.Adapter{"fixture": adapters.NewFakeAdapter(adapters.FakeOptions{Name: "fixture", Agent: "builder"})}
	opts.State = state.NewFileState(t.TempDir())
	opts.Sink = state.NewRecordSink(t.TempDir(), "")
	c := openADEConnection(t, ctx, opts)
	if c.State != opts.State || c.Sink != opts.Sink || c.Events != opts.Events || len(c.Adapters) != 1 || c.Adapters["fixture"] != opts.Adapters["fixture"] {
		t.Fatal("caller supplied service replaced")
	}
	if c.AddressFor("reader", c.Adapters["fixture"]) != "reader" || !slices.Equal(resolveRoomAdmins(opts.Config.Raw), []string{"admin"}) {
		t.Fatal("missing registry entries should retain raw addresses")
	}
	for _, part := range []string{"state", "sink"} {
		local := adeConnectionOptions(t, fmt.Sprintf(`{"mailbox":{},"record":{},"adapters":{"local":{"type":"local","root":%q}}}`, t.TempDir()))
		local.SkipIdentity = true
		if part == "state" {
			local.State = opts.State
		} else {
			local.Sink = opts.Sink
		}
		file := openADEConnection(t, ctx, local)
		if file.Identity != nil || file.State == nil || file.Sink == nil || local.State != nil && file.State != local.State || local.Sink != nil && file.Sink != local.Sink {
			t.Fatalf("local %s injection failed", part)
		}
		if file.AddressFor("reader", file.Adapters["local"]) != "reader" {
			t.Fatal("unconfigured registry changed address")
		}
	}
}

func TestADEConnectionMailboxUnavailable(t *testing.T) {
	opts := adeConnectionOptions(t, `{"mailbox":{"type":"nats","servers":["nats://127.0.0.1:invalid"]}}`)
	opts.SkipIdentity = true
	dir := &adeConnectionDirectory{Directory: identity.NewFileDirectory(t.TempDir())}
	opts.Directory = dir
	if c, err := Open(t.Context(), opts); err == nil || c != nil || dir.closed != 1 {
		t.Fatalf("unavailable mailbox error=%v directory closes=%d", err, dir.closed)
	}
}

func TestADEConnectionRoomProtocolReference(t *testing.T) {
	ctx := t.Context()
	_, url := startBusPoolTestNats(t)
	paths, err := natsutil.Subjects("review")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	// The disposable peer returns the joined room and captures the reference
	// applied by the adapter, without a persistent directory or a real account.
	observed := make(chan []byte, 2)
	sub, err := peer.Subscribe(paths.RPC+">", func(msg *nats.Msg) {
		observed <- msg.Data
		_ = msg.Respond([]byte(`{"v":1,"result":{"name":"review"}}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Unsubscribe()
	if err := peer.Flush(); err != nil {
		t.Fatal(err)
	}
	opts := adeConnectionOptions(t, fmt.Sprintf(`{
 "agent":"builder","routes":["live"],
 "adapters":{"live":{"type":"nats","namespace":"review","servers":[%q],"wire_codec":"json-v1"}},
 "protocol":{"registry":{"type":"memory","namespace":"review"}}
 }`, url))
	opts.SkipIdentity = true
	c := openADEConnection(t, ctx, opts)
	head, err := c.Registry.Current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ad, ok := c.Adapters["live"].(*adapters.NatsAdapter)
	if !ok {
		t.Fatal("missing NATS connection")
	}
	room, err := ad.Join(ctx, "review")
	if err != nil || room == nil || room.Name != "review" {
		t.Fatalf("join failed: %v", err)
	}
	var frame struct {
		Op    string `json:"op"`
		Input struct {
			Name     string               `json:"name"`
			Protocol envelope.ProtocolRef `json:"protocol"`
		} `json:"input"`
	}
	select {
	case raw := <-observed:
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("no room operation received")
	}
	ref := frame.Input.Protocol
	if frame.Op != "join" || frame.Input.Name != "review" || ref.ID != head.Bundle.ID || ref.Sequence != head.Sequence || ref.Revision != head.Revision || ref.Digest != head.Digest {
		t.Fatalf("unexpected room operation: %+v", frame)
	}
	// A malformed stored revision must fail locally, before another room RPC.
	row := adeConnectionConfig(t, `{"sequence":1}`).Raw
	if ok, err := c.Registry.Store().Create(ctx, "versions."+protocol.SeqStr(1), row); err != nil || !ok {
		t.Fatalf("install fixture revision: %v", err)
	}
	if _, err := ad.Join(ctx, "review"); err == nil || len(observed) != 0 {
		t.Fatal("room operation emitted without a readable protocol")
	}
}
