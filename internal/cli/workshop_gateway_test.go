package cli

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"github.com/Helms-AI/agent-bus/internal/invitation"
	"strings"
	"testing"
)

func TestWorkshopUnconfiguredGatewayCannotIssuePlaceholder(t *testing.T) {
	_, err := (localGatewayCredentialIssuer{}).IssueOperatorCredential(context.Background(), invitation.CredentialGrantRequest{Principal: invitation.PrincipalRef{Issuer: "ade", Subject: "operator"}, Namespace: "ops", Room: "one"})
	if err == nil {
		t.Fatal("gateway claimed success without a scoped broker grant")
	}
}

func TestWorkshopBindsBrokerAndPrincipal(t *testing.T) {
	gateway, err := workshopIssuer("tls://second.example:4222", "", "["+`{"principal":{"issuer":"ade","subject":"recipient"},"namespace":"team","rooms":["build"],"login":"worker","password":"fixture"}`+"]")
	if err != nil {
		t.Fatal(err)
	}
	request := invitation.CredentialGrantRequest{Principal: invitation.PrincipalRef{Issuer: "ade", Subject: "recipient"}, Namespace: "team", Room: "build", DevicePublicKey: "device", ProjectScope: "project"}
	checkWorkshopGrant(t, gateway, request.Principal)
	grant, err := gateway.IssueOperatorCredential(context.Background(), request)
	if err != nil || !strings.HasPrefix(grant.CredentialRef, "ade-bootstrap:") {
		t.Fatal("missing usable Workshop bootstrap")
	}
	checkAccountPeers(t, grant)
	for _, changed := range []string{"room", "issuer", "subject", "namespace"} {
		copy := request
		switch changed {
		case "room":
			copy.Room = "private"
		case "issuer":
			copy.Principal.Issuer = "github"
		case "subject":
			copy.Principal.Subject = "another"
		case "namespace":
			copy.Namespace = "separate"
		}
		if _, err = gateway.IssueOperatorCredential(context.Background(), copy); err == nil {
			t.Fatalf("wrong %s accepted", changed)
		}
	}
}

func TestAccountGrantNamesMustBeUnambiguous(t *testing.T) {
	for _, names := range [][]string{{"Uppercase"}, {"guest-a", "guest_a"}} {
		entries := make([]workshopGrant, 0, len(names))
		for _, name := range names {
			entries = append(entries, workshopGrant{invitation.PrincipalRef{Issuer: "ade", Subject: name}, "demo", []string{"review"}, name, rand.Text()})
		}
		raw, err := json.Marshal(entries)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := workshopIssuer("tls://test.invalid:4222", "", string(raw)); err == nil {
			t.Fatal("accepted invalid operator or overlapping inbox scope")
		}
	}
}
