//go:build messagingbench

// Run from the repository root with Go, Docker, Node and OpenSSL installed:
// go test -tags messagingbench -count=1 -v ./scripts/bench-messaging
package messagingbench

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// Reuse the broker's Alpine shell for clients. Mount only the freshly
// cross-compiled CLI, public CA and, where required, a role-specific config.
const (
	image  = "nats:2.15.3-alpine@sha256:558394a23dd3c36f2d3a64b51865fd09908010e80a542cea5e75c2af543ed62a"
	binary = "/usr/local/bin/agent-bus"
	server = "tls://broker:4222"
)

type participant struct {
	Login  string    `json:"login"`
	Agents [1]string `json:"agents"`
}

var team = []participant{
	{"alice", [1]string{"review"}},
	{"bob", [1]string{"build"}},
	{"carol", [1]string{"lint"}},
}

var wiretap = flag.Bool("wiretap", false, "run a read-only wiretap host and verify the measured posts")

type extensionLogin struct {
	Login string `json:"login"`
}

type brokerSpec struct {
	TLS        natsutil.TLSClientConfig `json:"tls"`
	People     []participant            `json:"people"`
	Ops        bool                     `json:"ops"`
	StoreDir   string                   `json:"store_dir"`
	Extensions []extensionLogin         `json:"extensions,omitempty"`
}

type connection struct {
	natsutil.ClientConfig
	Type      string `json:"type"`
	Provision bool   `json:"provision"`
}

type registry struct {
	Agents map[string]struct{} `json:"agents"`
}

type tapConfig struct {
	Type         string   `json:"type"`
	Mode         string   `json:"mode"`
	Path         string   `json:"path"`
	IncludeKinds []string `json:"include_kinds"`
}

type serviceConfig struct {
	Agent        string                `json:"agent"`
	ProjectScope string                `json:"project_scope"`
	Routes       []string              `json:"routes"`
	Adapters     map[string]connection `json:"adapters"`
	Directory    *connection           `json:"directory,omitempty"`
	Identity     map[string]string     `json:"identity"`
	Registry     registry              `json:"registry"`
	Extensions   map[string]tapConfig  `json:"extensions,omitempty"`
}

func writeConfig[C brokerSpec | serviceConfig](l lab, name string, value C) string {
	l.t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		l.t.Fatal(err)
	}
	return l.file(name, string(raw))
}

type lab struct {
	t            *testing.T
	dir, network string
	tapID        string
}

func run(t *testing.T, program string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, program, args...).Output()
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			t.Fatalf("%s %s failed: %s", program, args[0], exit.Stderr)
		}
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func (l lab) file(name, body string) string {
	l.t.Helper()
	path := filepath.Join(l.dir, name)
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		l.t.Fatal(err)
	}
	return path
}

func (l lab) mount(name, target string) string {
	return filepath.Join(l.dir, name) + ":" + target + ":ro"
}

func (l lab) start(role string, args ...string) string {
	l.t.Helper()
	// Match the owner of private host files with all capabilities dropped.
	// Docker Engine on Linux preserves the uid/gid of bind mounts.
	command := []string{
		"create", "--network", l.network, "--network-alias", role,
		"--cap-drop=ALL", "--security-opt=no-new-privileges",
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
	}
	id := run(l.t, "docker", append(command, args...)...)
	l.t.Cleanup(func() { run(l.t, "docker", "rm", "-fv", id) })
	run(l.t, "docker", "start", id)
	return id
}

func (l lab) cli(id string, args ...string) string {
	l.t.Helper()
	return run(l.t, "docker", append([]string{"exec", id, binary}, args...)...)
}

func newLab(t *testing.T) lab {
	t.Helper()
	l := lab{t: t, dir: t.TempDir(), network: "bench-" + strings.ToLower(rand.Text()[:12])}
	run(t, "docker", "network", "create", "--internal", l.network)
	t.Cleanup(func() { run(t, "docker", "network", "rm", l.network) })
	// Resolve the pinned image once and build for the Docker engine, which
	// may have a different architecture than the host.
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		run(t, "docker", "pull", image)
	}
	arch := run(t, "docker", "image", "inspect", "--format", "{{.Architecture}}", image)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	build := exec.CommandContext(ctx, "go", "build", "-o", filepath.Join(l.dir, "agent-bus"), "./cmd/agent-bus")
	build.Dir = "../.."
	build.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	run(t, "sh", "../../deploy/nats/make-certs.sh", l.dir, "broker")
	return l
}

func (l lab) renderBroker(ops bool) {
	cfg := brokerSpec{
		TLS:    natsutil.TLSClientConfig{CertFile: "/server.pem", KeyFile: "/server.key"},
		People: team, Ops: ops, StoreDir: "/tmp/jetstream",
	}
	if *wiretap {
		cfg.Extensions = []extensionLogin{{Login: "audit"}}
	}
	spec := writeConfig(l, "spec.json", cfg)
	l.file("broker.conf", run(l.t, "node", "../../deploy/nats/render.mjs", spec)+"\n")
}

func (l lab) roleArgs(role string) []string {
	return []string{"--env-file", filepath.Join(l.dir, role+".env"),
		"-e", "HOME=/tmp/session", "-e", "AGENT_BUS_HOST=cli", "-e", "AGENT_BUS_SESSION_ID=session-" + role,
		"-v", l.mount("agent-bus", binary), "-v", l.mount("ca.pem", "/ca.pem")}
}

func (l lab) startService(role, entry string, args ...string) string {
	conn := connection{
		Type: "nats", Provision: role == "ops",
		ClientConfig: natsutil.ClientConfig{
			Servers: []string{server}, Namespace: "bus", User: role,
			PasswordEnv: "LAB_PASSWORD", InboxPrefix: natsutil.InboxPrefixFor(role),
			TLS: &natsutil.TLSClientConfig{CAFile: "/ca.pem"},
		},
	}
	agents := make(map[string]struct{})
	for _, p := range team {
		agents[p.Agents[0]] = struct{}{}
	}
	service := serviceConfig{
		Agent: role, ProjectScope: "global", Routes: []string{"nats"},
		Adapters: map[string]connection{"nats": conn}, Directory: &conn,
		Identity: map[string]string{"collision_policy": "name"}, Registry: registry{Agents: agents},
	}
	if role == "audit" {
		// Static extension hosted separately with stream read permissions only.
		service.Directory = nil
		service.Extensions = map[string]tapConfig{"audit": {Type: "wiretap", Mode: "tap", Path: "/tmp/posts.ndjson", IncludeKinds: []string{"post"}}}
	}
	writeConfig(l, role+".json", service)
	base := append(l.roleArgs(role), "-e", "AGENT_BUS_CONFIG=/config.json", "-v", l.mount(role+".json", "/config.json"), "--entrypoint", entry, image)
	return l.start(role, append(base, args...)...)
}

func (l *lab) setup() []string {
	t := l.t
	l.renderBroker(true)
	logins := []string{"ops", "authority"}
	if *wiretap {
		logins = append(logins, "audit")
	}
	agents := []string{}
	for _, p := range team {
		logins = append(logins, p.Login)
		agents = append(agents, p.Agents[0])
	}
	var brokerEnv strings.Builder
	for _, login := range logins {
		value := "p" + rand.Text() + rand.Text()
		fmt.Fprintf(&brokerEnv, "NATS_PASS_%s=%s\n", strings.ToUpper(login), value)
		l.file(login+".env", "LAB_PASSWORD="+value+"\n")
	}
	broker := l.start("broker", "--env-file", l.file("broker.env", brokerEnv.String()),
		"-v", l.mount("server.pem", "/server.pem"), "-v", l.mount("server.key", "/server.key"),
		"-v", l.mount("broker.conf", "/broker.conf"), image, "-c", "/broker.conf")
	run(t, "docker", "exec", broker, "sh", "-ec", "for i in $(seq 1 40); do nc -z 127.0.0.1 4222 && exit 0; sleep .1; done; exit 1")
	ops := l.startService("ops", "sleep", "infinity")
	l.cli(ops, "nats", "provision", "--json")
	for _, agent := range agents {
		l.cli(ops, "nats", "provision-mailbox", agent, "--json")
	}
	l.cli(ops, "invite", "create", "--server", server, "--namespace", "bus", "--room", "project", "--out", "/tmp/project.json")
	run(t, "docker", "cp", ops+":/tmp/project.json", filepath.Join(l.dir, "project.json"))
	run(t, "docker", "stop", "-t", "1", ops)
	l.renderBroker(false)
	run(t, "docker", "kill", "--signal", "HUP", broker)
	l.startService("authority", binary, "nats", "serve", "nats", "--no-extensions")
	if *wiretap {
		l.tapID = l.startService("audit", binary, "extension", "run", "audit")
	}
	var ids []string
	for _, p := range team {
		id := l.start(p.Login, append(l.roleArgs(p.Login), "-v", l.mount("project.json", "/project.json"), "--entrypoint", "sleep", image, "infinity")...)
		ids = append(ids, id)
		l.cli(id, "invite", "join", "--in", "/project.json", "--profile", "team", "--trust-server", server,
			"--ca-file", "/ca.pem", "--login", p.Login, "--agent", p.Agents[0], "--password-env", "LAB_PASSWORD", "--peers", strings.Join(agents, ","))
		l.cli(id, "--profile", "team", "identity", "set-operator", "--handle", p.Login, "--name", p.Login, "--non-interactive")
		l.cli(id, "--profile", "team", "inbox", "--peek", "--json")
	}
	l.cli(ids[0], "--profile", "team", "room", "create", "project", "--private")
	l.cli(ids[0], append([]string{"--profile", "team", "room", "invite", "project"}, agents[1:]...)...)
	for _, id := range ids[1:] {
		l.cli(id, "--profile", "team", "room", "join", "project")
	}
	return ids
}
