package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/nats-io/nats.go"
)

func TestAccountGatewayRestart(t *testing.T) {
	restartAndRedeem(t, "tls://rooms.example.org:4422", "", rand.Text(), "ade")
}

func restartAndRedeem(t *testing.T, broker, ca, password, issuer string) workshopBootstrap {
	t.Helper()
	root := t.TempDir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(invitation.JWKSDocument{Keys: []invitation.Ed25519JWK{invitation.Ed25519PublicKeyToJWK("test", pub)}})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, "keys.json"), raw, 0600); err != nil {
		t.Fatal(err)
	}
	member := invitation.PrincipalRef{Issuer: issuer, Subject: "member"}
	grants, err := json.Marshal([]workshopGrant{{member, "demo", []string{"review"}, "guest", rand.Text()}})
	if err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{CWD: root, Stdout: io.Discard, Stderr: io.Discard, Env: map[string]string{
		"AGENT_BUS_CONFIG":          filepath.Join(root, "config.json"),
		"AGENT_BUS_WORKSHOP_GRANTS": string(grants),
		"AGENT_BUS_WORKSHOP_CA_PEM": ca,
	}}
	start := func(allowed string) (string, func()) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := ln.Addr().String()
		ln.Close()
		flags := ParsedFlags{Values: map[string][]string{"listen": {address}, "broker": {broker}, "jwks-file": {"keys.json"}, "allow-principal": {allowed}}}
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		done := make(chan error, 1)
		go func() { done <- cmdInviteGateway(ctx, rt, flags) }()
		url := "http://" + address
		for range 200 {
			select {
			case e := <-done:
				t.Fatalf("gateway startup: %v", e)
			default:
			}
			resp, e := http.Get(url + "/.well-known/agent-bus.json")
			if e == nil {
				resp.Body.Close()
				return url, func() {
					cancel()
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("gateway startup timed out")
		return "", nil
	}
	proof := func(subject string) string {
		now := time.Now()
		jwt, err := invitation.SignAttestationJWT(priv, "test", invitation.AttestationClaims{Issuer: issuer, Subject: subject, Audience: broker, DevicePublicKey: "device", Nonce: rand.Text(), IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix()})
		if err != nil {
			t.Fatal(err)
		}
		return jwt
	}
	post := func(url, body, auth string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), "POST", url, bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("gateway response %d, want %d", resp.StatusCode, want)
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	url, stop := start(issuer + "|owner")
	post(url+"/v1/invite/prepare", fmt.Sprintf(`{"endpoint":%q,"namespace":"demo","room":"unapproved","recipient":{"issuer":%q,"subject":"member"},"ttlSeconds":86400}`, broker, issuer), proof("owner"), 403)
	claim := post(url+"/v1/invite/prepare", fmt.Sprintf(`{"endpoint":%q,"namespace":"demo","room":"review","recipient":{"issuer":%q,"subject":"member"},"ttlSeconds":86400}`, broker, issuer), proof("owner"), 200)
	stop()
	body := fmt.Sprintf(`{"claim":%s,"attestation":{"token":%q},"projectScope":"local"}`, claim, proof("member"))
	url, stop = start(issuer + "|other")
	post(url+"/v1/invite/redeem", body, "", 404)
	stop()
	extended, err := json.Marshal([]workshopGrant{{member, "demo", []string{"review", "unrelated"}, "guest", password}})
	if err != nil {
		t.Fatal(err)
	}
	rt.Env["AGENT_BUS_WORKSHOP_GRANTS"] = string(extended)
	url, stop = start(issuer + "|owner")
	var reviewed invitation.TargetClaimDescriptor
	if err := json.Unmarshal(claim, &reviewed); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*invitation.TargetClaimDescriptor){
		func(c *invitation.TargetClaimDescriptor) { c.Room = "unrelated" },
		func(c *invitation.TargetClaimDescriptor) { c.Namespace = "other" },
		func(c *invitation.TargetClaimDescriptor) { c.Endpoint = "tls://second.example.org:4422" },
		func(c *invitation.TargetClaimDescriptor) { c.TLSFingerprint = "different" },
		func(c *invitation.TargetClaimDescriptor) { c.TargetContract = "other@1" },
		func(c *invitation.TargetClaimDescriptor) { c.ExpiresAt = "2099-01-01T00:00:00Z" },
	} {
		changed := reviewed
		change(&changed)
		request, err := json.Marshal(invitation.RedeemClaimParams{
			Claim: changed, Attestation: invitation.WireAttestation{Token: proof("member")}, ProjectScope: "local",
		})
		if err != nil {
			t.Fatal(err)
		}
		post(url+"/v1/invite/redeem", string(request), "", 403)
	}
	token := fmt.Sprintf("%x", sha256.Sum256([]byte(rand.Text())))
	recoverBody := func(subject, project, secret string) string {
		return fmt.Sprintf(`{"claim":%s,"attestation":{"token":%q},"projectScope":%q,"recoveryToken":%q}`, claim, proof(subject), project, secret)
	}
	post(url+"/v1/invite/recover", recoverBody("other", "local", token), "", 403)
	pending := post(url+"/v1/invite/recover", recoverBody("member", "local", token), "", 412)
	var status struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(pending, &status) != nil || status.Code != "CLAIM_UNSPENT" {
		t.Fatal("recovery must distinguish an authorized unspent claim from a denial")
	}
	body = strings.TrimSuffix(body, "}") + fmt.Sprintf(`,"recoveryDigest":"%x"}`, sha256.Sum256([]byte(token)))
	response := post(url+"/v1/invite/redeem", body, "", 200)
	stop()
	url, stop = start(issuer + "|owner")
	post(url+"/v1/invite/redeem", body, "", 409)
	post(url+"/v1/invite/recover", recoverBody("member", "other", token), "", 403)
	post(url+"/v1/invite/recover", recoverBody("other", "local", token), "", 403)
	post(url+"/v1/invite/recover", recoverBody("member", "local", strings.Repeat("0", 64)), "", 403)
	if !bytes.Equal(response, post(url+"/v1/invite/recover", recoverBody("member", "local", token), "", 200)) {
		t.Fatal("recovery changed the original grant or connection")
	}
	stop()
	url, stop = start(issuer + "|other")
	post(url+"/v1/invite/recover", recoverBody("member", "local", token), "", 404)
	stop()
	// A changed password for the same login must not leak through a spent receipt.
	rt.Env["AGENT_BUS_WORKSHOP_GRANTS"] = string(grants)
	url, stop = start(issuer + "|owner")
	post(url+"/v1/invite/recover", recoverBody("member", "local", token), "", 403)
	stop()
	var connection invitation.BoundInvitationConnection
	if json.Unmarshal(response, &connection) != nil || connection.Endpoint != broker || connection.Room != "review" || connection.ProjectScope != "local" {
		t.Fatal("unexpected connection after restart")
	}
	encoded, ok := strings.CutPrefix(connection.CredentialRef, "ade-bootstrap:")
	data, err := base64.StdEncoding.DecodeString(encoded)
	var grant workshopBootstrap
	if !ok || err != nil || json.Unmarshal(data, &grant) != nil || len(grant.Servers) != 1 || grant.Servers[0] != broker || grant.Room != connection.Room || grant.Namespace != "demo" || grant.User != "guest" || grant.Material != password || grant.CA != ca {
		t.Fatal("wrong server or stale grant")
	}
	var profile struct {
		AccountMailbox string `json:"accountMailbox"`
	}
	if json.Unmarshal(data, &profile) != nil || profile.AccountMailbox != connection.OperatorAddress || profile.AccountMailbox != grant.User {
		t.Fatal("the account grant must identify the invited mailbox")
	}
	return grant
}

// Exercise the returned grant directly in memory. The test authority signs
// synthetic account proofs, and each test broker has its own TLS trust root.
func TestWorkshopGrantsOpenTwoLiveBrokers(t *testing.T) {
	type healthReply struct {
		Result struct {
			OK        bool   `json:"ok"`
			Namespace string `json:"namespace"`
		} `json:"result"`
	}
	var connections []*nats.Conn
	for _, issuer := range []string{"ade", "https://github.com"} {
		login := rand.Text()
		doc, certificate := guestBroker(t, t.TempDir(), login, func(owner *adapters.NatsAdapter) {
			if _, err := owner.CreateRoom(t.Context(), adapters.CreateRoomInput{Name: "review", Private: true}); err != nil {
				t.Fatal(err)
			}
			if _, err := owner.Invite(t.Context(), "review", []string{"guest"}); err != nil {
				t.Fatal(err)
			}
		})
		ca, err := os.ReadFile(certificate)
		if err != nil {
			t.Fatal(err)
		}
		grant := restartAndRedeem(t, doc.Server, string(ca), login, issuer)
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM([]byte(grant.CA)) {
			t.Fatal("missing broker trust root")
		}
		c, err := nats.Connect(grant.Servers[0],
			nats.Secure(&tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}),
			nats.UserInfo(grant.User, grant.Material), nats.CustomInboxPrefix(grant.Inbox))
		if err != nil {
			t.Fatalf("unable to connect to the reviewed broker for %s", issuer)
		}
		t.Cleanup(c.Close)
		connections = append(connections, c)
	}
	if connections[0].ConnectedUrl() == connections[1].ConnectedUrl() {
		t.Fatal("expected distinct broker endpoints")
	}
	for _, i := range []int{0, 1, 0, 1} {
		c := connections[i]
		msg, err := c.Request("demo.rpc."+natsutil.AgentToken("guest"), []byte(`{"v":1,"op":"health","input":{}}`), 2*time.Second)
		var reply healthReply
		if err != nil || json.Unmarshal(msg.Data, &reply) != nil || !reply.Result.OK || reply.Result.Namespace != "demo" || c.Stats().Reconnects != 0 {
			t.Fatalf("broker %d did not retain its authorized connection", i)
		}
	}
}
