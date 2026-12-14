//go:build unix

package gateway

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

func TestPairCommandPlansWithoutEnrollment(t *testing.T) {
	root := privateRoot(t)
	cfg := host.Config{
		Name: "fixture", StateDir: root.Name(), ServerName: "host.test", Owner: "owner",
		Listen: "127.0.0.1:4499", Namespace: "team", Room: "review",
	}
	inventory := struct {
		Host   host.Config  `json:"host"`
		Guests []host.Guest `json:"guests"`
	}{Host: cfg, Guests: []host.Guest{{Login: "guest", Agents: []string{"guest"}}}}
	raw, err := json.Marshal(inventory)
	if err != nil {
		t.Fatal(err)
	}
	secret := rand.Text()
	for name, data := range map[string][]byte{
		"guests.json": raw,
		"broker.env":  []byte("NATS_PASS_GUEST=" + secret + "\n"),
	} {
		if err := exclusive(root, name, data); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(t.TempDir(), "host.json")
	raw, err = json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	args := []string{"pair", "--config", configPath, "--login", "guest",
		"--account", "visitor@example.test", "--device", "test", "--address", "192.0.2.3"}
	var output bytes.Buffer
	if err := Run(t.Context(), args, &output); err == nil || output.Len() != 0 {
		t.Fatalf("missing certificates produced a result: %v", err)
	}

	bundle, err := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{
		Dir: filepath.Join(root.Name(), "certs"), Hosts: []string{cfg.ServerName},
	})
	if err != nil {
		t.Fatal(err)
	}
	var peer identity
	peer.Node = sample().Device
	peer.UserProfile.ID = peer.Node.User
	peer.UserProfile.LoginName = "visitor@example.test"
	peerJSON, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}

	// Substitute only the local Tailscale executable; no daemon or real account is used.
	path := t.TempDir()
	executable := filepath.Join(path, "tailscale")
	fake := `#!/bin/sh
if [ -n "${AGENT_BUS_FIXTURE_PRIVATE-}" ]; then exit 9; fi
case "$1 $2" in
    'status --json') printf '%s' '{"BackendState":"Running","Self":{"DNSName":"host.test."}}' ;;
    'whois --json') [ "$3" = '192.0.2.3' ] || exit 8
        cat <<'PAYLOAD'
` + string(peerJSON) + `
PAYLOAD
        ;;
    *) exit 7 ;;
esac
`
	if err := os.WriteFile(executable, []byte(fake), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", path+string(os.PathListSeparator)+"/bin")
	t.Setenv("AGENT_BUS_FIXTURE_PRIVATE", "fixture-private-marker")

	for _, invalid := range [][]string{
		nil,
		{"unknown"},
		{"pair", "--extra"},
		{"pair", "--config", configPath, "--pickup-port", "4499"},
		{"pair", "--config", configPath, "--pickup-port", "70000"},
		{"pair", "--config", configPath, "unexpected"},
		{"pair", "--config", configPath},
	} {
		if err := Run(t.Context(), invalid, &output); err == nil || output.Len() != 0 {
			t.Fatalf("invalid invocation %q produced output: %v", invalid, err)
		}
	}
	if err := Run(t.Context(), args, &output); err != nil {
		t.Fatal(err)
	}
	var plan pairResult
	if err := json.Unmarshal(output.Bytes(), &plan); err != nil {
		t.Fatal(err)
	}
	ca, err := os.ReadFile(bundle.CAFile)
	if err != nil {
		t.Fatal(err)
	}
	if plan.Login != "guest" || plan.Paired || plan.Created || plan.Consumed || plan.Expires != nil ||
		plan.Invitation.Room != cfg.Room || plan.PublicCA != string(ca) ||
		plan.Endpoint != "https://host.test:4443/pickup" || strings.Contains(output.String(), secret) {
		t.Fatal("dry run returned unexpected metadata or private material")
	}
	if _, err := root.Stat(bindingPath(peer.Node.StableID)); !os.IsNotExist(err) {
		t.Fatalf("dry run left device binding state: %v", err)
	}
	output.Reset()
	if err := Run(t.Context(), []string{"gateway", "--config", configPath}, &output); err == nil ||
		!strings.Contains(err.Error(), "no Tailscale address") {
		t.Fatalf("gateway without a local tailnet interface: %v", err)
	}
}

func TestGatewayRejectsUnavailableStateAndSharedPort(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	configPath := filepath.Join(dir, "host.json")
	cfg := host.Config{
		Name: "fixture", StateDir: state, ServerName: "host.test", Owner: "owner",
		Listen: "127.0.0.1:4443", Namespace: "team", Room: "review",
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(configPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	args := []string{"gateway", "--config", configPath}
	if err := Run(t.Context(), args, &output); !errors.Is(err, os.ErrNotExist) || output.Len() != 0 {
		t.Fatalf("missing state directory returned %v with %d output bytes", err, output.Len())
	}
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := Run(t.Context(), args, &output); err == nil || err.Error() != "choose separate broker and pickup ports" || output.Len() != 0 {
		t.Fatalf("shared broker and pickup port returned %v with %d output bytes", err, output.Len())
	}
}
