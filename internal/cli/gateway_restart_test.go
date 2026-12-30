package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/invitation"
)

func TestAccountGatewayRestart(t *testing.T) {
	root := t.TempDir()
	const broker = "tls://rooms.example.org:4422"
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
	member := invitation.PrincipalRef{Issuer: "ade", Subject: "member"}
	grants, err := json.Marshal([]workshopGrant{{member, "team", []string{"research"}, "member", rand.Text()}})
	if err != nil {
		t.Fatal(err)
	}
	rt := &Runtime{CWD: root, Stdout: io.Discard, Stderr: io.Discard, Env: map[string]string{
		"AGENT_BUS_CONFIG":          filepath.Join(root, "config.json"),
		"AGENT_BUS_WORKSHOP_GRANTS": string(grants),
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
		jwt, err := invitation.SignAttestationJWT(priv, "test", invitation.AttestationClaims{Issuer: "ade", Subject: subject, Audience: broker, DevicePublicKey: "device", Nonce: rand.Text(), IssuedAt: now.Unix(), ExpiresAt: now.Add(time.Minute).Unix()})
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
	url, stop := start("ade|owner")
	post(url+"/v1/invite/prepare", fmt.Sprintf(`{"endpoint":%q,"namespace":"team","room":"unapproved","recipient":{"issuer":"ade","subject":"member"},"ttlSeconds":86400}`, broker), proof("owner"), 403)
	claim := post(url+"/v1/invite/prepare", fmt.Sprintf(`{"endpoint":%q,"namespace":"team","room":"research","recipient":{"issuer":"ade","subject":"member"},"ttlSeconds":86400}`, broker), proof("owner"), 200)
	stop()
	body := fmt.Sprintf(`{"claim":%s,"attestation":{"token":%q},"projectScope":"local"}`, claim, proof("member"))
	url, stop = start("ade|other")
	post(url+"/v1/invite/redeem", body, "", 404)
	stop()
	extended, err := json.Marshal([]workshopGrant{{member, "team", []string{"research", "unrelated"}, "member", rand.Text()}})
	if err != nil {
		t.Fatal(err)
	}
	rt.Env["AGENT_BUS_WORKSHOP_GRANTS"] = string(extended)
	url, stop = start("ade|owner")
	post(url+"/v1/invite/redeem", body, "", 200)
	stop()
	url, stop = start("ade|owner")
	post(url+"/v1/invite/redeem", body, "", 409)
	stop()
}
