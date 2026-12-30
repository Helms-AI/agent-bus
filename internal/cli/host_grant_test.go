package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

func TestPrivateHostGateway(t *testing.T) {
	root := t.TempDir()
	cfg := host.Config{Name: "private", Namespace: "project", Room: "review", Owner: "owner", StateDir: filepath.Join(root, "state"), Listen: "127.0.0.1:15432", ServerName: "rooms.example.org"}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "host.json")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(cfg.StateDir, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err = tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: filepath.Join(cfg.StateDir, "certs"), Hosts: []string{cfg.ServerName}}); err != nil {
		t.Fatal(err)
	}
	guests := `{"host":` + string(raw) + `,"room_agents":[{"login":"observer","room":"other"}],"guests":[{"login":"guest","agents":["guest"]}]}`
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "guests.json"), []byte(guests), 0600); err != nil {
		t.Fatal(err)
	}
	var fixture strings.Builder
	for _, name := range []string{"AUTHORITY", "OWNER", "GUEST", "OBSERVER"} {
		fixture.WriteString("NATS_PASS_" + name + "=p" + strings.Repeat("0", 64) + "\n")
	}
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "broker.env"), []byte(fixture.String()), 0600); err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{CWD: root, Stdout: io.Discard, Stderr: io.Discard, Env: map[string]string{"AGENT_BUS_CONFIG": filepath.Join(root, "config.json")}}
	start := func(login, broker string) error {
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		return cmdInviteGateway(ctx, rt, ParsedFlags{Values: map[string][]string{
			"listen": {"127.0.0.1:0"}, "broker": {broker}, "host-config": {file}, "grant-guest": {login}, "grant-principal": {"https://github.com|123"}, "allow-principal": {"https://github.com|432"},
		}})
	}
	broker := "tls://rooms.example.org:15432"
	if err = start("guest", broker); err != nil {
		t.Fatalf("dedicated host grant unavailable: %v", err)
	}
	for _, login := range []string{"owner", "authority", "observer", "absent", ""} {
		if start(login, broker) == nil {
			t.Fatal("accepted unauthorized login")
		}
	}
	if start("guest", "tls://other.example.org:15432") == nil {
		t.Fatal("accepted another broker")
	}

	flags := ParsedFlags{Values: map[string][]string{"host-config": {file}, "grant-guest": {"guest"}, "grant-principal": {"https://github.com|123"}}}
	issuer, err := gatewayIssuer(rt, flags, broker)
	if err != nil {
		t.Fatal(err)
	}
	req := invitation.CredentialGrantRequest{Principal: invitation.PrincipalRef{Issuer: "https://github.com", Subject: "123"}, Namespace: cfg.Namespace, Room: cfg.Room, DevicePublicKey: "fixture", ProjectScope: "test"}
	result, err := issuer.IssueOperatorCredential(t.Context(), req)
	if err != nil || result.OperatorAddress != "guest" {
		t.Fatal("missing dedicated mailbox")
	}
	other := req
	other.Room = "unrelated"
	if _, err = issuer.IssueOperatorCredential(t.Context(), other); err == nil {
		t.Fatal("wrong room")
	}
	for _, agents := range []string{`["guest","peer"]`, `["guest","owner"]`} {
		updated := strings.Replace(guests, `["guest"]`, agents, 1)
		if err = os.WriteFile(filepath.Join(cfg.StateDir, "guests.json"), []byte(updated), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = issuer.LookupOperatorCredential(t.Context(), req, result.ConnectionID); err == nil {
			t.Fatal("recovered after guest scope changed")
		}
	}
}
