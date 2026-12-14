package invitation

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func adeDocumentFixture(t *testing.T) (map[string]string, JoinOptions) {
	t.Helper()
	env, doc, _ := guestFixture(t)
	env["AGENT_BUS_CONFIG"] = filepath.Join(env["HOME"], "config", "config.json")
	return env, JoinOptions{
		Invite: doc, TrustServer: doc.Server, Login: "reader", Profile: "team", PasswordEnv: "DEMO_LOGIN",
	}
}

func TestADEDocumentWireLimits(t *testing.T) {
	doc, err := Create(CreateOptions{Server: "tls://broker.example.test:4222"})
	if err != nil || doc.Namespace != natsutil.DefaultNamespace || doc.Room != "" {
		t.Fatalf("default invitation: %+v %v", doc, err)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	padded := append(raw, bytes.Repeat([]byte(" "), MaxSize-len(raw))...)
	path := filepath.Join(t.TempDir(), "invitation.json")
	for _, size := range []int{MaxSize, MaxSize + 1} {
		if size > MaxSize {
			padded = append(padded, ' ')
		}
		if err := os.WriteFile(path, padded, 0600); err != nil {
			t.Fatal(err)
		}
		inline, inlineErr := Parse(padded)
		stored, storedErr := ReadFile(path)
		if size == MaxSize {
			if inlineErr != nil || storedErr != nil || inline != doc || stored != doc {
				t.Fatalf("at limit: %+v %v %+v %v", inline, inlineErr, stored, storedErr)
			}
		} else if !buserr.HasCode(inlineErr, "usage") || !buserr.HasCode(storedErr, "usage") {
			t.Fatalf("oversize errors: %v %v", inlineErr, storedErr)
		}
	}
}

func TestADEDocumentStrictJSON(t *testing.T) {
	const prefix = `{"version":"agent-bus/invite/v1","namespace":"team","server":"tls://broker.example.test:4222"`
	for _, tc := range []struct{ name, wire string }{
		{"empty", ""},
		{"array", "[]"},
		{"missing brace", prefix},
		{"invalid key", prefix + `,1:2}`},
		{"empty room", prefix + `,"room":""}`},
		{"room type", prefix + `,"room":12}`},
		{"duplicate", prefix + `,"namespace":"extra"}`},
		{"wrong case", prefix + `,"Room":"review"}`},
		{"extra field", prefix + `,"profile":"team"}`},
		{"extra document", prefix + `} {}`},
		{"unknown version", strings.Replace(prefix, "invite/v1", "invite/v2", 1) + "}"},
		{"bad room", prefix + `,"room":"Room Name"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.wire)); !buserr.HasCode(err, "usage") {
				t.Fatalf("invalid document: %v", err)
			}
		})
	}
	if doc, err := Create(CreateOptions{Server: "tls://broker.example.test:4222", Namespace: "not valid"}); !buserr.HasCode(err, "usage") || doc != (Document{}) {
		t.Fatalf("invalid namespace: %+v %v", doc, err)
	}
}

func TestADEDocumentExclusiveFile(t *testing.T) {
	env, opts := adeDocumentFixture(t)
	root := env["HOME"]
	path := filepath.Join(root, "invite.json")
	invalid := opts.Invite
	invalid.Version = "unknown"
	if err := WriteFile(path, invalid); !buserr.HasCode(err, "usage") {
		t.Fatalf("invalid document: %v", err)
	}
	if err := WriteFile(path, opts.Invite); err != nil {
		t.Fatal(err)
	}
	replacement := opts.Invite
	replacement.Room = "replacement"
	if err := WriteFile(path, replacement); !buserr.HasCode(err, "usage") {
		t.Fatalf("duplicate: %v", err)
	}
	if got, err := ReadFile(path); err != nil || got != opts.Invite {
		t.Fatalf("original changed: %+v %v", got, err)
	}
	if info, err := os.Stat(path); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
		t.Fatalf("file mode: %v %v", info, err)
	}
	if _, err := ReadFile(root); !buserr.HasCode(err, "usage") {
		t.Fatalf("read directory: %v", err)
	}
	if err := WriteFile(filepath.Join(root, "absent", "invite.json"), opts.Invite); !os.IsNotExist(err) {
		t.Fatalf("missing destination: %v", err)
	}
	if err := WriteFile(filepath.Join(root, "invalid\x00name"), opts.Invite); err == nil {
		t.Fatal("invalid filename accepted")
	}
	if err := writeInviteFile(root, filepath.Join("absent", "profiles", "team.json"), opts.Invite); !os.IsNotExist(err) {
		t.Fatalf("missing parent: %v", err)
	}
}

func TestADEDocumentJoinOffline(t *testing.T) {
	env, opts := adeDocumentFixture(t)
	result, err := Join(env, opts)
	target := filepath.Join(env["HOME"], "config", "profiles", "team.json")
	if err != nil || result.Path != target || result.Profile != opts.Profile || result.Document != opts.Invite || result.Agent != opts.Login {
		t.Fatalf("join: %+v %v", result, err)
	}
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	var profile Profile
	if err := json.Unmarshal(before, &profile); err != nil {
		t.Fatal(err)
	}
	if !profile.Isolated || profile.ProjectScope != "global" || profile.Agent != opts.Login || !slices.Equal(profile.Routes, []string{"nats"}) {
		t.Fatalf("profile scope: %+v", profile)
	}
	if _, ok := profile.Registry.Agents[opts.Login]; !ok || len(profile.Registry.Agents) != 1 {
		t.Fatalf("expected local agent only: %+v", profile.Registry)
	}
	expected := Connection{Type: "nats", Servers: []string{opts.TrustServer}, Namespace: opts.Invite.Namespace, User: opts.Login, PasswordEnv: opts.PasswordEnv, InboxPrefix: natsutil.InboxPrefixFor(opts.Login)}
	for _, conn := range []Connection{profile.Directory, profile.Mailbox, profile.Protocol.Registry, profile.Adapters["nats"]} {
		if !reflect.DeepEqual(conn, expected) {
			t.Fatalf("unexpected offline connection: %+v", conn)
		}
	}
	if _, err := os.Stat(profile.Root); !os.IsNotExist(err) {
		t.Fatalf("unexpected runtime state: %v", err)
	}
	opts.Agent = "second"
	if _, err := Join(env, opts); !buserr.HasCode(err, "usage") {
		t.Fatalf("existing profile: %v", err)
	}
	if after, err := os.ReadFile(target); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("original profile changed: %v", err)
	}
	opts.Profile = "second"
	if second, err := Join(env, opts); err != nil || second.Path == target || second.Agent != "second" {
		t.Fatalf("second profile: %+v %v", second, err)
	}
}

func TestADEDocumentProfileChoices(t *testing.T) {
	env, opts := adeDocumentFixture(t)
	first, second := strings.Repeat("a", 64), strings.Repeat("b", 64)
	opts.Peers = []string{" host ", "reader=" + first, "reader=" + second}
	profile, err := BuildProfile(env, opts)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := profile.Registry.Agents["host"]; !ok || len(profile.Registry.Agents) != 2 || !slices.Equal(profile.Registry.Agents["reader"].Devices, []string{first, second}) {
		t.Fatalf("trusted peers: %+v", profile.Registry)
	}
	for _, tc := range []struct {
		name   string
		change func(*JoinOptions)
	}{
		{"document", func(o *JoinOptions) { o.Invite.Version = "unsupported" }},
		{"server", func(o *JoinOptions) { o.TrustServer = "tls://other.example.test:4222" }},
		{"profile", func(o *JoinOptions) { o.Profile = "other profile" }},
		{"agent", func(o *JoinOptions) { o.Agent = "bad name" }},
		{"reserved agent", func(o *JoinOptions) { o.Agent = "constructor" }},
		{"reserved peer", func(o *JoinOptions) { o.Peers = []string{"prototype"} }},
		{"invalid peer", func(o *JoinOptions) { o.Peers = []string{"bad name"} }},
		{"invalid device", func(o *JoinOptions) { o.Peers = []string{"host=short"} }},
		{"repeated peer", func(o *JoinOptions) { o.Peers = []string{"host", "host"} }},
		{"bare then pinned", func(o *JoinOptions) { o.Peers = []string{"host", "host=" + first} }},
		{"pinned then bare", func(o *JoinOptions) { o.Peers = []string{"host=" + first, "host"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			changed := opts
			tc.change(&changed)
			if result, err := Join(env, changed); !buserr.HasCode(err, "usage") || result != (Result{}) {
				t.Fatalf("invalid choice: %+v %v", result, err)
			}
		})
	}
	if _, err := os.Stat(filepath.Dir(env["AGENT_BUS_CONFIG"])); !os.IsNotExist(err) {
		t.Fatalf("unexpected config tree: %v", err)
	}
}

func TestADEDocumentLocalFileErrors(t *testing.T) {
	env, opts := adeDocumentFixture(t)
	path := filepath.Join(env["HOME"], "not-a-bundle.pem")
	opts.CAFile = path
	for _, kind := range []string{"missing", "malformed"} {
		if kind == "malformed" {
			if err := os.WriteFile(path, []byte("sample contents"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := BuildProfile(env, opts); !buserr.HasCode(err, "usage") || strings.Contains(err.Error(), path) || strings.Contains(err.Error(), "sample contents") {
			t.Fatalf("%s local bundle: %v", kind, err)
		}
	}
	opts.CAFile = ""
	base := filepath.Dir(env["AGENT_BUS_CONFIG"])
	if err := os.WriteFile(base, []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(env, opts); err == nil {
		t.Fatal("config root is a file")
	}
	env["AGENT_BUS_CONFIG"] = filepath.Join(env["HOME"], "config.json")
	if err := os.WriteFile(filepath.Join(env["HOME"], "profiles"), []byte("occupied"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Join(env, opts); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("profiles path is a file: %v", err)
	}
}
