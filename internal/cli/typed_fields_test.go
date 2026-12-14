package cli

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func TestCLIFieldOptionsPreserveBooleanIntegerAndTextValues(t *testing.T) {
	fixture := newAdminFixture(t, map[string]map[string]any{"local": {"type": "local"}})
	fixture.Env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	receiver := adminFixture{Root: fixture.Root, Env: maps.Clone(fixture.Env)}
	receiver.Env["AGENT_BUS_AGENT"] = "reader"
	receiver.Env["AGENT_BUS_SESSION_ID"] = "field-reader"
	for _, peer := range []adminFixture{fixture, receiver} {
		if identity := adminJSON[cliThreadIdentity](t, peer, "identity", "ensure"); identity.Address == "" {
			t.Fatal("missing identity address")
		}
	}
	base := []string{"send", "reader", "PROGRESS", "Review", "Ready for review"}
	args := append(base,
		"--fields-json", `{"stage":"review","approved":"old"}`,
		"--field", "approved=true", "--field", "blocked=false", "--field", "attempt=-2",
		"--field", "serial=001", "--field", "label=alpha=beta", "--field", "empty=",
	)
	sent := adminJSON[cliSendSummary](t, fixture, args...)
	expected := map[string]any{
		"stage": "review", "approved": true, "blocked": false, "attempt": float64(-2),
		"serial": "001", "label": "alpha=beta", "empty": "",
	}
	if !maps.Equal(sent.Envelope.ProtocolFields, expected) {
		t.Fatalf("typed fields changed on send: %+v", sent.Envelope.ProtocolFields)
	}

	for _, tc := range []struct {
		opt  string
		arg  string
		want string
	}{
		{"--fields", "[1]", "must be valid JSON object"},
		{"--fields-json", "{", "must be valid JSON object"},
		{"--field", "missing-equals", "expects KEY=VALUE"},
		{"--field", "=missing-key", "expects KEY=VALUE"},
	} {
		code, out, stderr := runCLITest(t, fixture.Root, fixture.Env, "", append(base, tc.opt, tc.arg)...)
		if code != ExitUsage || !strings.Contains(out+stderr, tc.want) {
			t.Fatalf("%s returned %d: %q %q", tc.opt, code, out, stderr)
		}
	}

	onlyFields := adminJSON[cliSendSummary](t, fixture, append(base, "--field", "revision=3")...)
	encoded, err := json.Marshal(onlyFields.Envelope.ProtocolFields)
	if err != nil || string(encoded) != `{"revision":3}` {
		t.Fatalf("standalone --field changed the protocol fields: %s (%v)", encoded, err)
	}
}
