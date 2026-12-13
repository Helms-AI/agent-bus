package natsutil

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type goldenNatsVectors struct {
	V          int `json:"v"`
	Namespaces []struct {
		Namespace   string            `json:"namespace"`
		Subjects    NamespaceSubjects `json:"subjects"`
		EventStream map[string]any    `json:"event_stream"`
		NonceStream map[string]any    `json:"nonce_stream"`
	} `json:"namespaces"`
	AgentTokens []struct {
		Agent          string             `json:"agent"`
		AgentHex       string             `json:"agent_hex"`
		Roundtrip      string             `json:"roundtrip"`
		MailboxBuckets MailboxBucketNames `json:"mailbox_buckets"`
	} `json:"agent_tokens"`
	Cursors []struct {
		Seq    uint64 `json:"seq"`
		Cursor string `json:"cursor"`
	} `json:"cursors"`
	RoleGrants struct {
		Messaging       PermissionSet `json:"messaging"`
		Authority       PermissionSet `json:"authority"`
		Mailbox         PermissionSet `json:"mailbox"`
		DirectoryRW     PermissionSet `json:"directory_rw"`
		DirectoryRO     PermissionSet `json:"directory_ro"`
		ProtocolReader  PermissionSet `json:"protocol_reader"`
		ProtocolPub     PermissionSet `json:"protocol_publisher"`
		ExtensionTap    PermissionSet `json:"extension_tap"`
		ExtensionBridge PermissionSet `json:"extension_bridge"`
		MergedSample    PermissionSet `json:"merged_sample"`
	} `json:"role_grants"`
	BrokerSpec struct {
		Input          BrokerSpec                `json:"input"`
		Checked        CheckedSpec               `json:"checked"`
		LoginGrants    map[string]*PermissionSet `json:"login_grants"`
		ClientSettings map[string]map[string]any `json:"client_settings"`
		RenderedConf   string                    `json:"rendered_conf"`
	} `json:"broker_spec"`
}

func readGoldenNats(t *testing.T) goldenNatsVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "nats-schemas.json"))
	if err != nil {
		t.Fatalf("read nats-schemas.json: %v", err)
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	var out goldenNatsVectors
	if err := d.Decode(&out); err != nil {
		t.Fatalf("decode nats-schemas.json: %v", err)
	}
	return out
}

func TestGoldenNatsSchemas(t *testing.T) {
	vec := readGoldenNats(t)

	// 1. Namespaces, EventStream, NonceStream
	for _, n := range vec.Namespaces {
		sub, err := Subjects(n.Namespace)
		if err != nil || sub != n.Subjects {
			t.Fatalf("Subjects(%s): got %+v err=%v, want %+v", n.Namespace, sub, err, n.Subjects)
		}
		evCfg, err := EventStreamConfig(n.Namespace)
		if err != nil {
			t.Fatalf("EventStreamConfig(%s): %v", n.Namespace, err)
		}
		gotEv, _ := canonical.Bytes(evCfg, true)
		wantEv, _ := canonical.Bytes(n.EventStream, true)
		if string(gotEv) != string(wantEv) {
			t.Fatalf("EventStreamConfig(%s) mismatch:\ngot:  %s\nwant: %s", n.Namespace, gotEv, wantEv)
		}

		nonCfg, err := NonceStreamConfig(n.Namespace)
		if err != nil {
			t.Fatalf("NonceStreamConfig(%s): %v", n.Namespace, err)
		}
		gotNon, _ := canonical.Bytes(nonCfg, true)
		wantNon, _ := canonical.Bytes(n.NonceStream, true)
		if string(gotNon) != string(wantNon) {
			t.Fatalf("NonceStreamConfig(%s) mismatch:\ngot:  %s\nwant: %s", n.Namespace, gotNon, wantNon)
		}
	}

	// 2. AgentTokens & MailboxBuckets
	for _, at := range vec.AgentTokens {
		tok := AgentToken(at.Agent)
		if tok != at.AgentHex {
			t.Fatalf("AgentToken(%s) = %s, want %s", at.Agent, tok, at.AgentHex)
		}
		rt, ok := TokenAgent(tok)
		if !ok || rt != at.Roundtrip {
			t.Fatalf("TokenAgent(%s) = %q (%v), want %q", tok, rt, ok, at.Roundtrip)
		}
		mb := MailboxBuckets("", at.Agent)
		if mb != at.MailboxBuckets {
			t.Fatalf("MailboxBuckets(%s) = %+v, want %+v", at.Agent, mb, at.MailboxBuckets)
		}
	}

	// 3. Cursors
	for _, c := range vec.Cursors {
		if got := CursorFor(c.Seq); got != c.Cursor {
			t.Fatalf("CursorFor(%d) = %s, want %s", c.Seq, got, c.Cursor)
		}
	}

	// 4. Role Grants
	assertPermEq := func(name string, got, want PermissionSet) {
		t.Helper()
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("PermissionSet %s mismatch:\ngot:  %+v\nwant: %+v", name, got, want)
		}
	}

	assertPermEq("messaging", MessagingGrants(MessagingGrantsOptions{Namespace: "bus", Agent: "agent-alpha", InboxPrefix: "_INBOX.alpha"}), vec.RoleGrants.Messaging)
	assertPermEq("authority", AuthorityGrants(AuthorityGrantsOptions{Namespace: "bus", Inbox: "_INBOX.authority"}), vec.RoleGrants.Authority)
	assertPermEq("mailbox", MailboxGrants(MailboxGrantsOptions{Agent: "agent-alpha", Inbox: "_INBOX.alpha"}), vec.RoleGrants.Mailbox)
	assertPermEq("directory_rw", DirectoryGrants(DirectoryGrantsOptions{Inbox: "_INBOX.alpha"}), vec.RoleGrants.DirectoryRW)
	assertPermEq("directory_ro", DirectoryGrants(DirectoryGrantsOptions{Write: boolPtr(false), Inbox: "_INBOX.authority"}), vec.RoleGrants.DirectoryRO)
	assertPermEq("protocol_reader", ProtocolReaderGrants(ProtocolGrantsOptions{
		Bucket:  "TEAM_PROTOCOL",
		Session: "99b1d23983d285eb64aa2e321f429dd6678a40ec15149dc258098ed6a5bd536d",
		Inbox:   "_INBOX.alpha",
	}), vec.RoleGrants.ProtocolReader)
	assertPermEq("protocol_publisher", ProtocolPublisherGrants(ProtocolGrantsOptions{
		Bucket: "TEAM_PROTOCOL",
		Inbox:  "_INBOX.operator",
	}), vec.RoleGrants.ProtocolPub)
	assertPermEq("extension_tap", ExtensionGrants(ExtensionGrantsOptions{
		Namespace: "bus",
		Bridge:    false,
		Inbox:     "_INBOX.ui_bridge",
	}), vec.RoleGrants.ExtensionTap)
	assertPermEq("extension_bridge", ExtensionGrants(ExtensionGrantsOptions{
		Namespace:      "bus",
		Bridge:         true,
		Agents:         []string{"agent-alpha", "agent-beta"},
		ProtocolBucket: "TEAM_PROTOCOL",
		Inbox:          "_INBOX.slack_bridge",
	}), vec.RoleGrants.ExtensionBridge)
	assertPermEq("merged_sample", MergeGrants(
		MessagingGrants(MessagingGrantsOptions{Namespace: "bus", Agent: "agent-alpha", InboxPrefix: "_INBOX.alpha"}),
		DirectoryGrants(DirectoryGrantsOptions{Inbox: "_INBOX.alpha"}),
	), vec.RoleGrants.MergedSample)

	// 5. BrokerSpec: CheckSpec, LoginGrants, ClientSettings, RenderBrokerConfig
	checked, err := CheckSpec(vec.BrokerSpec.Input)
	if err != nil {
		t.Fatalf("CheckSpec: %v", err)
	}
	if !reflect.DeepEqual(*checked, vec.BrokerSpec.Checked) {
		t.Fatalf("CheckedSpec mismatch:\ngot:  %+v\nwant: %+v", *checked, vec.BrokerSpec.Checked)
	}
	grants, _, err := LoginGrants(vec.BrokerSpec.Input)
	if err != nil {
		t.Fatalf("LoginGrants: %v", err)
	}
	for login, wantG := range vec.BrokerSpec.LoginGrants {
		gotG, ok := grants[login]
		if !ok {
			t.Fatalf("missing login grant for %s", login)
		}
		if (gotG == nil) != (wantG == nil) || (gotG != nil && !reflect.DeepEqual(*gotG, *wantG)) {
			t.Fatalf("LoginGrants[%s] mismatch:\ngot:  %+v\nwant: %+v", login, gotG, wantG)
		}
	}

	cs, err := ClientSettings(vec.BrokerSpec.Input)
	if err != nil {
		t.Fatalf("ClientSettings: %v", err)
	}
	gotCS, _ := canonical.Bytes(cs, true)
	wantCS, _ := canonical.Bytes(vec.BrokerSpec.ClientSettings, true)
	if string(gotCS) != string(wantCS) {
		t.Fatalf("ClientSettings mismatch:\ngot:  %s\nwant: %s", gotCS, wantCS)
	}

	rendered, err := RenderBrokerConfig(vec.BrokerSpec.Input)
	if err != nil {
		t.Fatalf("RenderBrokerConfig: %v", err)
	}
	if rendered != vec.BrokerSpec.RenderedConf {
		t.Fatalf("RenderBrokerConfig mismatch:\ngot:\n%s\nwant:\n%s", rendered, vec.BrokerSpec.RenderedConf)
	}
}

func TestCheckSpecRejections(t *testing.T) {
	base := BrokerSpec{
		Namespaces: []string{"bus"},
		StoreDir:   "/data",
		People:     []PrincipalSpec{{Login: "alice", Agents: []string{"alice"}}},
	}
	for _, tc := range []struct {
		name string
		mod  func(*BrokerSpec)
	}{
		{"dup_ns", func(s *BrokerSpec) { s.Namespaces = []string{"bus", "bus"} }},
		{"bad_ns", func(s *BrokerSpec) { s.Namespaces = []string{"bad name"} }},
		{"reserved", func(s *BrokerSpec) { s.People = []PrincipalSpec{{Login: "ops"}} }},
		{"dup_login", func(s *BrokerSpec) { s.People = append(s.People, PrincipalSpec{Login: "alice"}) }},
		{"two_pub", func(s *BrokerSpec) {
			s.People = []PrincipalSpec{{Login: "a", Publisher: true}, {Login: "b", Publisher: true}}
		}},
		{"rel_tls", func(s *BrokerSpec) { s.TLS = &TLSSpec{CertFile: "rel.pem", KeyFile: "/k.pem"} }},
		{"env_collide", func(s *BrokerSpec) {
			s.People = []PrincipalSpec{{Login: "foo-bar"}, {Login: "foo_bar"}}
		}},
		{"ext_pub", func(s *BrokerSpec) {
			s.Extensions = []PrincipalSpec{{Login: "ext", Publisher: true}}
		}},
	} {
		sp := base
		tc.mod(&sp)
		if _, err := CheckSpec(sp); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("%s expected bad_config, got %v", tc.name, err)
		}
	}

	cfg := ClientConfigFromMap(map[string]any{
		"servers":   []any{"tls://127.0.0.1:4222"},
		"namespace": "team",
		"tls":       map[string]any{"ca_file": "/ca.pem"},
	})
	if len(cfg.Servers) != 1 || !strings.HasPrefix(cfg.Servers[0], "tls://") {
		t.Fatalf("unexpected ClientConfigFromMap: %+v", cfg)
	}
}

func TestPoolKeyDistinguishesTokensAndTLS(t *testing.T) {
	base := ClientConfig{
		Servers:  []string{"tls://127.0.0.1:4222"},
		TokenEnv: "TOK_ENV",
	}
	kA := poolKey(base, map[string]string{"TOK_ENV": "token-alpha"})
	kB := poolKey(base, map[string]string{"TOK_ENV": "token-beta"})
	if kA == kB {
		t.Fatalf("expected distinct pool keys for different tokens, both got %s", kA)
	}

	tlsA := ClientConfig{
		Servers: []string{"tls://127.0.0.1:4222"},
		TLS:     &TLSClientConfig{CAFile: "/tmp/ca-a.pem"},
	}
	tlsB := ClientConfig{
		Servers: []string{"tls://127.0.0.1:4222"},
		TLS:     &TLSClientConfig{CAFile: "/tmp/ca-b.pem"},
	}
	if poolKey(tlsA, nil) == poolKey(tlsB, nil) {
		t.Fatal("expected distinct pool keys for different TLS CA files")
	}

	// Identical effective token + TLS must produce identical pool key so subsystems share 1 connection.
	same1 := ClientConfig{
		Name:     "dir",
		Servers:  []string{"tls://127.0.0.1:4222"},
		TokenEnv: "TOK_ENV",
		TLS:      &TLSClientConfig{CAFile: "/tmp/ca-a.pem"},
	}
	same2 := ClientConfig{
		Name:     "adapter",
		Servers:  []string{"tls://127.0.0.1:4222"},
		TokenEnv: "TOK_ENV",
		TLS:      &TLSClientConfig{CAFile: "/tmp/ca-a.pem"},
	}
	if poolKey(same1, map[string]string{"TOK_ENV": "token-alpha"}) != poolKey(same2, map[string]string{"TOK_ENV": "token-alpha"}) {
		t.Fatal("expected identical pool keys for matching target/auth/TLS across subsystems")
	}
}

func TestReactionAndSupervisorGrants(t *testing.T) {
	rwReact := ReactionGrants(ReactionGrantsOptions{Namespace: "team", Inbox: "_INBOX.react"})
	if !containsStr(rwReact.Publish.Allow, "$KV.ABREACT_team.>") || !containsStr(rwReact.Publish.Allow, "$JS.API.DIRECT.GET.KV_ABREACT_team.>") {
		t.Fatalf("unexpected RW ReactionGrants publish: %+v", rwReact.Publish.Allow)
	}
	roReact := ReactionGrants(ReactionGrantsOptions{Namespace: "team", Write: boolPtr(false), Inbox: "_INBOX.react"})
	if containsStr(roReact.Publish.Allow, "$KV.ABREACT_team.>") {
		t.Fatalf("RO ReactionGrants must not allow $KV.ABREACT_team.> writes: %+v", roReact.Publish.Allow)
	}

	rwSup := SupervisorGrants(SupervisorGrantsOptions{Namespace: "team", Inbox: "_INBOX.sup"})
	for _, wantPub := range []string{
		"$JS.API.STREAM.INFO.ABUS_team",
		"$JS.API.STREAM.INFO.KV_ABEXT_REGISTRY_team",
		"$KV.ABEXT_REGISTRY_team.>",
		"$KV.ABEXT_STATE_team.>",
		"$KV.ABEXT_LEASES_team.>",
		"$KV.ABEXT_CHECKPOINT_team.>",
		"$KV.ABEXT_DLQ_team.>",
		"$JS.API.STREAM.INFO.OBJ_ABEXT_BLOBS_team",
		"$O.ABEXT_BLOBS_team.M.>",
		"$O.ABEXT_BLOBS_team.C.>",
		"team.ext.ctrl.*.*",
	} {
		if !containsStr(rwSup.Publish.Allow, wantPub) {
			t.Fatalf("RW SupervisorGrants missing publish %q in %+v", wantPub, rwSup.Publish.Allow)
		}
	}
	for _, wantSub := range []string{"_INBOX.sup.>", "team.events", "team.ext.ctrl.*.*", "$KV.ABEXT_REGISTRY_team.>"} {
		if !containsStr(rwSup.Subscribe.Allow, wantSub) {
			t.Fatalf("RW SupervisorGrants missing subscribe %q in %+v", wantSub, rwSup.Subscribe.Allow)
		}
	}

	roSup := SupervisorGrants(SupervisorGrantsOptions{Namespace: "team", Write: boolPtr(false), Inbox: "_INBOX.ui"})
	for _, forbidPub := range []string{
		"$KV.ABEXT_REGISTRY_team.>",
		"$KV.ABEXT_STATE_team.>",
		"$O.ABEXT_BLOBS_team.M.>",
		"team.ext.ctrl.*.*",
		"team.ext.ctrl.*.drain",
		"team.ext.ctrl.*.restart",
		"team.ext.ctrl.*.unquarantine",
		"team.ext.ctrl.*.dlq_replay",
		"team.ext.ctrl.*.dlq_purge",
	} {
		if containsStr(roSup.Publish.Allow, forbidPub) {
			t.Fatalf("RO SupervisorGrants must not allow publish %q: %+v", forbidPub, roSup.Publish.Allow)
		}
	}
	if containsStr(roSup.Subscribe.Allow, "team.ext.ctrl.*.*") {
		t.Fatalf("RO SupervisorGrants must not allow subscribe team.ext.ctrl.*.*: %+v", roSup.Subscribe.Allow)
	}
	for _, wantROPub := range []string{
		"$JS.API.DIRECT.GET.KV_ABEXT_STATE_team.>",
		"team.ext.ctrl.*.health",
		"team.ext.ctrl.*.logs",
	} {
		if !containsStr(roSup.Publish.Allow, wantROPub) {
			t.Fatalf("RO SupervisorGrants missing read-only publish %q: %+v", wantROPub, roSup.Publish.Allow)
		}
	}
}

func containsStr(list []string, target string) bool {
	for _, v := range list {
		if v == target {
			return true
		}
	}
	return false
}
