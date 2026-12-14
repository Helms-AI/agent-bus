package natsutil

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestBrokerDeploymentRoutesLoginPermissionsWithinAssignedNamespaces(t *testing.T) {
	disabled := false
	port := 5222
	root := t.TempDir()
	spec := BrokerSpec{
		Namespaces: []string{"review", "support"}, Ops: &disabled, Port: &port, Host: "127.0.0.1",
		StoreDir: filepath.Join(root, "jetstream"),
		TLS:      &TLSSpec{CertFile: filepath.Join(root, "cert.pem"), KeyFile: filepath.Join(root, "key.pem")},
		Buckets:  &BucketSpec{Mailbox: "FIXTURE_MAIL", Identity: "FIXTURE_ID", Protocol: "FIXTURE_PROTOCOL"},
		People: []PrincipalSpec{
			{Login: "reviewer", Agents: []string{"reviewer"}, Namespaces: []string{"review"}, Publisher: true},
			{Login: "viewer", Role: "extension", Namespaces: []string{"support"}},
		},
		Extensions: []PrincipalSpec{{Login: "relay", Bridge: true, Agents: []string{"relay"}, Namespaces: []string{"support"}}},
	}
	got, order, err := LoginGrants(spec)
	if err != nil || !slices.Equal(order, []string{"authority", "reviewer", "viewer", "relay"}) {
		t.Fatalf("normalized login ordering = %v (%v)", order, err)
	}
	if _, exists := got["ops"]; exists {
		t.Fatal("disabled operator login retained privileged broker access")
	}
	review := got["reviewer"]
	relay := got["relay"]
	view := got["viewer"]
	if review == nil || relay == nil || view == nil {
		t.Fatalf("missing configured login grants: %+v", got)
	}
	reviewTopic := AgentToken("reviewer")
	relayTopic := AgentToken("relay")
	if !slices.Contains(review.Publish.Allow, "review.rpc."+reviewTopic) ||
		slices.Contains(review.Publish.Allow, "support.rpc."+reviewTopic) {
		t.Fatalf("person login scope expanded beyond review: %v", review.Publish.Allow)
	}
	if !slices.Contains(relay.Publish.Allow, "support.rpc."+relayTopic) ||
		slices.Contains(relay.Publish.Allow, "review.rpc."+relayTopic) {
		t.Fatalf("relay login scope expanded beyond support: %v", relay.Publish.Allow)
	}
	if !slices.Contains(view.Subscribe.Allow, "support.events") || slices.Contains(view.Subscribe.Allow, "review.events") {
		t.Fatalf("observer event channel exceeded configured namespace: %v", view.Subscribe.Allow)
	}
	for _, subject := range view.Publish.Allow {
		if strings.Contains(subject, ".rpc.") {
			t.Fatalf("read-only extension gained RPC publishing: %s", subject)
		}
	}

	hints, err := ClientSettings(spec)
	if err != nil {
		t.Fatal(err)
	}
	addresses, typed := hints["relay"]["agents"].(map[string]string)
	if !typed || addresses["relay"] != relayTopic || hints["relay"]["bridge"] != true ||
		hints["viewer"]["agents"] != nil {
		t.Fatalf("client hints blurred relay and observer privileges: %+v", hints)
	}
	rendered, err := RenderBrokerConfig(spec)
	if err != nil || !strings.Contains(rendered, "host: 127.0.0.1") || !strings.Contains(rendered, "port: 5222") ||
		!strings.Contains(rendered, spec.TLS.CertFile) || !strings.Contains(rendered, "$"+PasswordVariable("relay")) ||
		strings.Contains(rendered, "user: \"ops\"") {
		t.Fatalf("broker rendering omitted scoped deployment settings (%v):\n%s", err, rendered)
	}
}

func TestBrokerDeploymentRejectsAmbiguousPrincipalAndEndpointAssignments(t *testing.T) {
	for _, tc := range []struct {
		name, detail string
		edit         func(*BrokerSpec)
	}{
		{"invalid port", "between 1 and 65535", func(s *BrokerSpec) { p := 65536; s.Port = &p }},
		{"invalid bucket", "valid KV bucket name", func(s *BrokerSpec) { s.Buckets = &BucketSpec{Mailbox: "not a bucket"} }},
		{"relative key", "tls.key_file", func(s *BrokerSpec) { s.TLS = &TLSSpec{KeyFile: "relative.pem"} }},
		{"unknown role", "unknown role", func(s *BrokerSpec) { s.People[0].Role = "viewer" }},
		{"invalid login", "invalid login", func(s *BrokerSpec) { s.People[0].Login = "invalid login" }},
		{"unknown namespace", "subset", func(s *BrokerSpec) { s.People[0].Namespaces = []string{"outside"} }},
		{"invalid agent", "invalid agent id", func(s *BrokerSpec) { s.People[0].Agents = []string{"invalid agent"} }},
		{"duplicate agent ownership", "two logins", func(s *BrokerSpec) {
			s.People = append(s.People, PrincipalSpec{Login: "other", Agents: []string{"reader"}})
		}},
		{"invalid extension namespace", "subset", func(s *BrokerSpec) {
			s.Extensions = []PrincipalSpec{{Login: "relay", Namespaces: []string{"outside"}}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := BrokerSpec{Namespace: "review", People: []PrincipalSpec{{Login: "reader", Agents: []string{"reader"}}}}
			tc.edit(&spec)
			if hints, err := ClientSettings(spec); hints != nil || !buserr.HasCode(err, "bad_config") ||
				!strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("invalid spec produced client settings: %+v (%v)", hints, err)
			}
			if rendered, err := RenderBrokerConfig(spec); rendered != "" || !buserr.HasCode(err, "bad_config") {
				t.Fatalf("invalid spec produced broker configuration: %q (%v)", rendered, err)
			}
		})
	}
}
