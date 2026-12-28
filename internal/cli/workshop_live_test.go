package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"

	"encoding/base64"
	"encoding/json"

	"io"

	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWorkshopLiveTwoGateways(t *testing.T) {
	first := startWorkshopGateway(t, "alpha")
	second := startWorkshopGateway(t, "bravo")
	for _, s := range []*natsutil.JSClient{first, second, first, second} {
		if !s.Conn.IsConnected() || s.Conn.Stats().Reconnects != 0 {
			t.Fatal("lost warm connection")
		}
		msg, err := s.Conn.Request("team.rpc."+natsutil.AgentToken("reviewer"), []byte(`{"v":1,"op":"health","input":{}}`), 2*time.Second)
		if err != nil || len(msg.Data) == 0 {
			t.Fatalf("agent bus unavailable: %v", err)
		}
	}
}

func checkWorkshopGrant(t *testing.T, issuer localGatewayCredentialIssuer, login invitation.PrincipalRef) {
	broker := issuer.broker
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	service := invitation.NewTargetService(invitation.TargetServiceConfig{BrokerEndpoint: broker, Issuer: issuer, Claims: invitation.NewMemoryClaimStore(), Verifier: invitation.NewJWKSAttestationVerifier(invitation.StaticJWKSFetcher{Document: invitation.JWKSDocument{Keys: []invitation.Ed25519JWK{invitation.Ed25519PublicKeyToJWK("test", pub)}}}, time.Minute, time.Now)})
	claim, failure := service.PrepareClaim(t.Context(), invitation.PrepareClaimParams{Endpoint: broker, Namespace: "team", Room: "build", Recipient: login})
	if failure != nil {
		t.Fatal(failure.Code)
	}
	jwt, err := invitation.SignAttestationJWT(priv, "test", invitation.AttestationClaims{Issuer: login.Issuer, Subject: login.Subject, Audience: broker, DevicePublicKey: "device", Nonce: rand.Text(), IssuedAt: time.Now().Unix(), ExpiresAt: time.Now().Unix() + 60})
	if err != nil {
		t.Fatal(err)
	}
	var redeem invitation.RedeemClaimParams
	redeem.Claim = claim
	redeem.ProjectScope = "test"
	redeem.Attestation.Token = jwt
	connection, failure := service.RedeemClaim(t.Context(), redeem)
	if failure != nil {
		t.Fatal(failure.Code)
	}
	if _, failure = service.RedeemClaim(t.Context(), redeem); failure == nil || failure.Code != "CONFLICT" {
		t.Fatal("replay was not refused")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(connection.CredentialRef, "ade-bootstrap:"))
	var grant workshopBootstrap
	if err != nil || json.Unmarshal(raw, &grant) != nil || len(grant.Servers) != 1 || grant.Servers[0] != broker || grant.Room != "build" {
		t.Fatal("invalid grant")
	}
	if grant.User != "worker" || grant.Material == "" {
		t.Fatal("missing grant")
	}
}
func startWorkshopGateway(t *testing.T, room string) *natsutil.JSClient {
	t.Helper()
	root := t.TempDir()
	broker, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)
	params := natsutil.ClientConfig{Servers: []string{broker}, Namespace: "team", Provision: true}
	client, err := natsutil.OpenJetStream(t.Context(), params, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if _, _, err = client.ProvisionNamespaceStreams(t.Context(), params.Namespace); err != nil {
		t.Fatal(err)
	}
	type adapter struct {
		Type string `json:"type"`
		natsutil.ClientConfig
	}
	type config struct {
		Routes   []string           `json:"routes"`
		Adapters map[string]adapter `json:"adapters"`
	}
	cfg, err := json.Marshal(config{[]string{"nats"}, map[string]adapter{"nats": {"nats", params}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "config.json")
	if err = os.WriteFile(path, cfg, 0600); err != nil {
		t.Fatal(err)
	}
	env := func(agent string) map[string]string {
		return map[string]string{"HOME": root, "AGENT_BUS_CONFIG": path, "AGENT_BUS_ROOT": root, "AGENT_BUS_AGENT": agent, "AGENT_BUS_HOST": "cli", "AGENT_BUS_SESSION_ID": agent}
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"nats", "serve", "nats", "--no-extensions"}, Runtime{CWD: root, Env: env("authority"), Stdout: io.Discard, Stderr: io.Discard, Stdin: strings.NewReader("")})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("authority failed to stop")
		}
	})
	deadline := time.Now().Add(6 * time.Second)
	for {
		_, err = client.Conn.Request("team.rpc."+natsutil.AgentToken("reviewer"), []byte(`{"v":1,"op":"health","input":{}}`), 200*time.Millisecond)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("authority timeout")
		}
		time.Sleep(50 * time.Millisecond)
	}
	run := func(agent string, args ...string) string {
		code, out, stderr := runCLITest(t, root, env(agent), "", args...)
		if code != 0 {
			t.Fatalf("room command %s failed: %.110s", args[0], stderr)
		}
		return out
	}
	for _, name := range []string{"shared", room} {
		run("owner", "room", "create", name, "--public")
		run("operator", "room", "join", name)
		run("owner", "send", name, "PROGRESS", "Gateway check", room)
	}
	if !strings.Contains(run("operator", "room", "list", "--json"), room) {
		t.Fatal("wrong room list")
	}
	t.Logf("server %s, shared and %s joined", broker, room)
	return client
}
