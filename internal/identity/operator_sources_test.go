package identity

import (
	"reflect"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestOperatorSourceBoundaryNormalizesAndCopiesExplicitMetadata(t *testing.T) {
	for _, empty := range []any{nil, map[string]any{}} {
		if info, err := OperatorFromMap(empty); info != nil || err != nil {
			t.Fatalf("omitted operator returned %v, %v", info, err)
		}
	}
	if _, err := OperatorFromMap([]string{"unexpected"}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("non-object operator metadata returned %v", err)
	}
	input := map[string]any{
		"handle": " Fixture ", "name": " Fixture User ", "email": " fixture@example.test ", "source": " GIT ",
	}
	resolved, err := OperatorFromMap(input)
	want := &OperatorInfo{Handle: "fixture", Name: "Fixture User", Email: "fixture@example.test", Source: "git"}
	if err != nil || !reflect.DeepEqual(resolved, want) {
		t.Fatalf("explicit identity: %+v, %v", resolved, err)
	}
	exported := OperatorToMap(resolved)
	exported["name"] = "Changed"
	if resolved.Name != want.Name || OperatorToMap(nil) != nil {
		t.Fatal("encoded metadata aliased the verified operator")
	}
	if _, hasEmail := OperatorToMap(&OperatorInfo{Handle: "fixture", Name: "Fixture"})["email"]; hasEmail {
		t.Fatal("missing email was added to the projection")
	}
	if _, err := ValidateOperator(&OperatorInfo{
		Handle: "fixture", Name: strings.Repeat("x", 121), Source: "env",
	}); !buserr.HasCode(err, "invalid_operator") {
		t.Fatalf("out-of-bounds display name returned %v", err)
	}
	if _, err := ValidateOperator(&OperatorInfo{
		Handle: "fixture", Name: "Fixture", Email: strings.Repeat("x", 250) + "@example.test",
	}); !buserr.HasCode(err, "invalid_operator") {
		t.Fatalf("out-of-bounds email returned %v", err)
	}
}

func TestOperatorEnvironmentUsesOnlyExplicitHints(t *testing.T) {
	for _, env := range []map[string]string{nil, {"AGENT_BUS_HOST": "codex"}} {
		if info, err := OperatorFromEnv(env); info != nil || err != nil {
			t.Fatalf("related harness metadata was treated as operator identity: %+v, %v", info, err)
		}
	}
	for _, tc := range []struct {
		env  map[string]string
		want OperatorInfo
	}{
		{map[string]string{"AGENT_BUS_OPERATOR_HANDLE": "fixture"}, OperatorInfo{Handle: "fixture", Name: "fixture", Source: "env"}},
		{map[string]string{"AGENT_BUS_OPERATOR_NAME": "Fixture User"}, OperatorInfo{Handle: "fixture-user", Name: "Fixture User", Source: "env"}},
		{
			map[string]string{"AGENT_BUS_OPERATOR_NAME": "雪", "AGENT_BUS_OPERATOR_EMAIL": "fixture@example.test"},
			OperatorInfo{Handle: "fixture", Name: "雪", Email: "fixture@example.test", Source: "env"},
		},
	} {
		got, err := OperatorFromEnv(tc.env)
		if err != nil || got == nil || *got != tc.want {
			t.Fatalf("explicit environment identity: %+v, %v", got, err)
		}
	}
}

func TestTransportHostedSessionHintsDoNotReplaceExplicitIdentity(t *testing.T) {
	explicit := map[string]string{"AGENT_BUS_HOST": "codex", "AGENT_BUS_SESSION_ID": "selected"}
	metadata := map[string]any{"claude/session-id": "background"}
	hints := IdentityEnvironment(metadata, explicit)
	if !reflect.DeepEqual(hints, explicit) {
		t.Fatalf("metadata overrode explicit session: %v", hints)
	}
	hints["AGENT_BUS_SESSION_ID"] = "changed"
	if explicit["AGENT_BUS_SESSION_ID"] != "selected" {
		t.Fatal("merged hints mutated caller's environment")
	}
	onlyHost := IdentityEnvironment(metadata, map[string]string{"AGENT_BUS_HOST": "claude"})
	if onlyHost["AGENT_BUS_SESSION_ID"] != "background" {
		t.Fatalf("missing session hint was not filled: %v", onlyHost)
	}
	if got := MCPHostEnvironment(map[string]any{"name": " Fixture Client "}, nil); got["AGENT_BUS_HOST"] == "" {
		t.Fatalf("unregistered client dropped its stable host hint: %v", got)
	}
}
