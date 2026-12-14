package cli

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

func TestCLINatsProvisionUsesConfiguredNamesPerNamespace(t *testing.T) {
	broker, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)
	f := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	cases := []struct {
		namespace, directory, expected string
	}{
		{"canonical", `"directory":{"bucket":"canonical_identities"},"identity":{"directory":{"bucket":"unused_identities"}}`, "canonical_identities"},
		{"compatibility", `"identity":{"directory":{"bucket":"compat_identities"}}`, "compat_identities"},
	}
	for _, tc := range cases {
		t.Run(tc.namespace, func(t *testing.T) {
			protocolBucket := "protocol_" + tc.namespace
			ns := "fixture-" + tc.namespace
			config := fmt.Sprintf(`{"agent":"reviewer","root":%q,"routes":["local"],
			  "adapters":{"local":{"type":"local"},"nats":{"servers":[%q],"namespace":%q}},
			  "protocol":{"registry":{"bucket":%q}},%s}`, f.Root, broker, ns, protocolBucket, tc.directory)
			if err := os.WriteFile(f.Env["AGENT_BUS_CONFIG"], []byte(config), 0o600); err != nil {
				t.Fatal(err)
			}
			provisioned := adminJSON[struct {
				Namespace string `json:"namespace"`
				Events    string `json:"event_stream"`
				Identity  string `json:"identity_bucket"`
				Protocol  string `json:"protocol_bucket"`
			}](t, f, "nats", "provision")
			subjects, err := natsutil.Subjects(ns)
			if err != nil {
				t.Fatal(err)
			}
			if provisioned.Namespace != ns || provisioned.Events != subjects.Stream ||
				provisioned.Identity != tc.expected || provisioned.Protocol != protocolBucket {
				t.Fatalf("namespace/bucket precedence lost: %+v", provisioned)
			}
			js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{Servers: []string{broker}, Namespace: ns}, f.Env)
			if err != nil {
				t.Fatal(err)
			}
			defer js.Close()
			for _, bucket := range []string{tc.expected, protocolBucket} {
				if _, err := js.KV(bucket, false); err != nil {
					t.Fatalf("named bucket was not provisioned on the selected broker: %s (%v)", bucket, err)
				}
			}
			if _, err := js.KV("unused_identities", false); err == nil {
				t.Fatal("provision created a shadowed identity bucket")
			}
		})
	}
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "nats", "provision", "--namespace", "bad.namespace")
	if code == ExitOK || stdout != "" || !strings.Contains(stderr, "namespace") {
		t.Fatalf("invalid explicit namespace accepted: %d %q %q", code, stdout, stderr)
	}
}
