package envelope

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

// MachineFields is the production validator at the CLI/JSON boundary. Keep
// the heterogeneous decoded input local and validate it before any use.
func adeMachineDecode(t *testing.T, raw string, pattern ...string) (*MachineLineFields, error) {
	t.Helper()
	var input map[string]any
	if err := json.Unmarshal([]byte(raw), &input); err != nil {
		t.Fatal(err)
	}
	return MachineFields(input, pattern...)
}

func TestADEMachineFields(t *testing.T) {
	for _, raw := range []string{`{}`, `{"key":" ", "state":null, "unrelated":"value"}`} {
		if f, err := adeMachineDecode(t, raw); err != nil || f != nil {
			t.Fatalf("absent metadata: %+v %v", f, err)
		}
	}
	// CLI decoders can supply native integers instead of JSON floats. Pass
	// those types directly to the same input validator at its map boundary.
	fields, err := MachineFields(map[string]any{
		"key": " PROJ-42 ", "state": " pass ", "pr": 23, "head": " ABCDEF0 ",
		"asof": int64(9007199254740993), "re": float64(81), "refId": "003", "turn": " team.one ",
	}, "")
	if err != nil || fields == nil {
		t.Fatalf("native numbers: %v", err)
	}
	const want = "builder: PROGRESS key=PROJ-42 pr=23 head=abcdef0 state=pass asof=9007199254740993 re=81 jira=003 turn=team.one"
	if got := FormatLine("builder", "PROGRESS", *fields); got != want {
		t.Fatalf("normalized header: %q", got)
	}
	custom, err := adeMachineDecode(t, `{"key":"run.51","state":"ready","jira":"9","refId":"10"}`, `^run[.][0-9]+$`)
	if err != nil || custom == nil || custom.Key != "run.51" || custom.PR != nil || custom.Head != nil || !maps.Equal(custom.Extra, map[string]string{"jira": "9"}) {
		t.Fatalf("custom key or comment precedence: %+v %v", custom, err)
	}
}

func TestADEMachineRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct{ name, raw, pattern, hint string }{
		{"missing key", `{"state":"pass"}`, "", "--key and --state"},
		{"missing state", `{"key":"PROJ-1"}`, "", "--key and --state"},
		{"invalid pattern", `{"key":"PROJ-1","state":"pass"}`, "[", "invalid key pattern"},
		{"key mismatch", `{"key":"task","state":"pass"}`, "", "--key"},
		{"state mismatch", `{"key":"PROJ-1","state":"stopped"}`, "", "--state"},
		{"fractional pull request", `{"key":"PROJ-1","state":"ready","pr":1.5}`, "", "--pr"},
		{"boolean pull request", `{"key":"PROJ-1","state":"ready","pr":true}`, "", "--pr"},
		{"short commit", `{"key":"PROJ-1","state":"ready","head":"abc123"}`, "", "--head"},
		{"message reference", `{"key":"PROJ-1","state":"ready","asof":"00000000-0000-0000-0000-000000000000"}`, "", "--asof"},
		{"nonnumeric comment", `{"key":"PROJ-1","state":"ready","re":"latest"}`, "", "--re"},
		{"invalid turn", `{"key":"PROJ-1","state":"ready","turn":"two people"}`, "", "--turn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields, err := adeMachineDecode(t, tc.raw, tc.pattern)
			if fields != nil || !buserr.HasCode(err, "invalid_machine_line") || !strings.Contains(err.Error(), tc.hint) {
				t.Fatalf("expected %s validation error: %+v %v", tc.hint, fields, err)
			}
		})
	}
}

func TestADEMachineRoundTrip(t *testing.T) {
	fields := MachineLineFields{Key: "PROJ-8", State: "queued", Extra: map[string]string{
		"zone": "east", "alpha": "first", "turn": "builder", "re": "15", "jira": "", "empty": "",
	}}
	const header = "worker: PROTOCOL CHANGE key=PROJ-8 state=queued re=15 turn=builder alpha=first zone=east"
	if got := FormatLine("worker", "PROTOCOL CHANGE", fields); got != header {
		t.Fatalf("unstable extras: %s", got)
	}
	parsed := ParseLine(header + ". See details below.\r\nworker: PROGRESS key=PROJ-9 state=fail")
	if parsed == nil || parsed.Sender != "worker" || parsed.Marker != "PROTOCOL CHANGE" || parsed.Key != fields.Key || parsed.State != fields.State || parsed.PR != nil || parsed.Head != nil || !maps.Equal(parsed.Extra, map[string]string{"re": "15", "turn": "builder", "alpha": "first", "zone": "east"}) {
		t.Fatalf("multi-word marker or first-line parsing: %+v", parsed)
	}
	parsed = ParseLine("bot: CUSTOM key=PROJ-9 state=merged head=ABCDEF0123456789 pr=41.")
	if parsed == nil || parsed.Marker != "CUSTOM" || parsed.Head == nil || *parsed.Head != "abcdef012345" || parsed.PR == nil || *parsed.PR != 41 {
		t.Fatalf("custom marker and abbreviated commit: %+v", parsed)
	}
	for _, state := range []string{"queued", "running", "pass", "fail", "ready", "merged"} {
		minimal := MachineLineFields{Key: "PROJ-8", State: state}
		line := FormatLine("worker", "PROGRESS", minimal)
		if line != "worker: PROGRESS key=PROJ-8 state="+state {
			t.Fatalf("minimal line: %q", line)
		}
		if got := ParseLine(line); got == nil || got.State != state || got.Key != minimal.Key || len(got.Extra) != 0 {
			t.Fatalf("minimal round trip: %+v", got)
		}
	}
}

func TestADEMachineMalformedHeaders(t *testing.T) {
	const prefix = "bot: PROGRESS key=PROJ-7 state=running"
	for _, body := range []string{
		"", "bot: PROGRESS", "bot: PROGRESS   ", "bot: lowercase key=PROJ-7 state=running",
		"bot: PROGRESS state=ready", "bot: PROGRESS key=PROJ-7",
		"bot: PROGRESS key=PROJ-7 state=unknown",
		"bot: PROGRESS key=PROJ-7 prose state=ready",
		prefix + " state=pass", prefix + " pr=0", prefix + " head=invalid",
		prefix + " jira=last", prefix + " turn=-invalid", prefix + " x=1 x=2",
	} {
		if got := ParseLine(body); got != nil {
			t.Errorf("malformed header %q parsed as %+v", body, got)
		}
	}
}

func TestADEMachineWithHeader(t *testing.T) {
	const body = "Details follow."
	const sender = "builder"
	const marker = "PROGRESS"
	const header = "builder: PROGRESS key=PROJ-5 state=running"
	minimal := &MachineLineFields{Key: "PROJ-5", State: "running"}
	for _, tc := range []struct {
		body   string
		fields *MachineLineFields
		want   string
	}{
		{body, nil, body},
		{" \n", minimal, header},
		{body, minimal, header + "\n\n" + body},
		{header + "\r\n" + body, minimal, header + "\r\n" + body},
	} {
		if got, err := WithMachineLine(tc.body, sender, marker, tc.fields); err != nil || got != tc.want {
			t.Fatalf("prepend: got %q %v, want %q", got, err, tc.want)
		}
	}

	pr, head := 12, "abcdef0"
	fields := &MachineLineFields{Key: "PROJ-5", State: "running", PR: &pr, Head: &head, Extra: map[string]string{"turn": "a"}}
	const existing = "builder: PROGRESS key=PROJ-5 pr=12 head=abcdef0 state=running turn=a\n\nDetails follow."
	if got, err := WithMachineLine(existing, sender, marker, fields); err != nil || got != existing {
		t.Fatalf("identical header rewritten: %q %v", got, err)
	}
	for _, tc := range []struct{ from, to string }{
		{"builder", "other"}, {"PROGRESS", "ANSWER"}, {"PROJ-5", "PROJ-6"}, {"running", "queued"},
		{" pr=12", ""}, {"pr=12", "pr=13"}, {" head=abcdef0", ""}, {"abcdef0", "abcdef1"},
		{" turn=a", ""}, {"turn=a", "turn=b"}, {"turn=a", "owner=a"},
	} {
		changed := strings.Replace(existing, tc.from, tc.to, 1)
		if ParseLine(changed) == nil {
			t.Fatalf("expected a valid conflicting header: %q", changed)
		}
		if got, err := WithMachineLine(changed, sender, marker, fields); got != "" || !buserr.HasCode(err, "invalid_machine_line") {
			t.Errorf("conflict %q: got %q %v", changed, got, err)
		}
	}
}
