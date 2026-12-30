package cli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

func checkAccountPeers(t *testing.T, grant invitation.CredentialGrantResult, want ...string) {
	t.Helper()
	type accountProfile struct {
		Peers []string `json:"accountPeers"`
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(grant.CredentialRef, "ade-bootstrap:"))
	var profile accountProfile
	if err != nil || json.Unmarshal(data, &profile) != nil {
		t.Fatal("cannot decode account profile")
	}
	if !slices.Equal(profile.Peers, want) {
		t.Fatalf("wrong account peer list, received %d peers, expected %d", len(profile.Peers), len(want))
	}
}

func TestPrivateHostGateway(t *testing.T) {
	root := t.TempDir()
	cfg := host.Config{Name: "private", Namespace: "project", Room: "review", Owner: "owner", LocalAgents: []string{"local"}, StateDir: filepath.Join(root, "state"), Listen: "127.0.0.1:15432", ServerName: "rooms.example.org"}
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
	guests := `{"host":` + string(raw) + `,"room_agents":[{"login":"observer","room":"other"},{"login":"reader","room":"review"}],"guests":[{"login":"guest","agents":["guest"]},{"login":"peer","agents":["peer"]},{"login":"team","agents":["team","assistant"]}]}`
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "guests.json"), []byte(guests), 0600); err != nil {
		t.Fatal(err)
	}
	var fixture strings.Builder
	for _, name := range []string{"AUTHORITY", "OWNER", "GUEST", "OBSERVER", "PEER", "READER", "TEAM", "LOCAL"} {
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
	for _, login := range []string{"owner", "authority", "observer", "reader", "local", "team", "assistant", "absent", ""} {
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
	checkAccountPeers(t, result, "assistant", "guest", "local", "owner", "peer", "reader", "team")
	const one = "guest|https://github.com|123"
	const two = "peer|https://github.com|456"
	multi := ParsedFlags{Values: map[string][]string{"host-config": {file}, "room-grant": {one, two}}}
	both, err := gatewayIssuer(rt, multi, broker)
	if err != nil {
		t.Fatal("two guest grants rejected", err)
	}
	for subject, login := range map[string]string{"123": "guest", "456": "peer", "789": ""} {
		request := req
		request.Principal.Subject = subject
		got, issueErr := both.IssueOperatorCredential(t.Context(), request)
		if got.OperatorAddress != login || (issueErr != nil) != (login == "") {
			t.Fatal("wrong mailbox for", subject)
		}
		if issueErr == nil {
			checkAccountPeers(t, got, "assistant", "guest", "local", "owner", "peer", "reader", "team")
		}
	}
	for _, grants := range [][]string{{one, one}, {one, "peer|https://github.com/|123"}, {one, "guest|https://github.com|456"}, {one, "owner|https://github.com|456"}, {one, "peer|bad"}, {one, "peer|issuer|1|extra"}, {one, "peer|issuer|"}} {
		multi.Values["room-grant"] = grants
		if _, err := gatewayIssuer(rt, multi, broker); err == nil {
			t.Fatal("accepted ambiguous or invalid bindings")
		}
	}
	flags.Values["room-grant"] = []string{two}
	if _, err := gatewayIssuer(rt, flags, broker); err == nil {
		t.Fatal("mixed grant formats")
	}
	other := req
	other.Room = "unrelated"
	if _, err = issuer.IssueOperatorCredential(t.Context(), other); err == nil {
		t.Fatal("wrong room")
	}
	moved := strings.Replace(guests, `"reader","room":"review"`, `"reader","room":"elsewhere"`, 1)
	if err = os.WriteFile(filepath.Join(cfg.StateDir, "guests.json"), []byte(moved), 0600); err != nil {
		t.Fatal(err)
	}
	fresh, err := issuer.LookupOperatorCredential(t.Context(), req, result.ConnectionID)
	if err != nil {
		t.Fatal("failed to recheck the current guest inventory")
	}
	checkAccountPeers(t, fresh, "assistant", "guest", "local", "owner", "peer", "team")
	for _, invalid := range []string{
		strings.Replace(guests, `"observer"`, `"owner"`, 1),
		strings.Replace(guests, `"other"`, `"other.*"`, 1),
		strings.Replace(guests, `"assistant"`, `"authority"`, 1),
	} {
		if err = os.WriteFile(filepath.Join(cfg.StateDir, "guests.json"), []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = issuer.LookupOperatorCredential(t.Context(), req, result.ConnectionID); err == nil {
			t.Fatal("accepted invalid peer inventory")
		}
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
