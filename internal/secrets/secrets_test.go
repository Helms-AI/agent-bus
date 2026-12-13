package secrets

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/canonical"
)

type secretsVectorFile struct {
	RuleCases []struct {
		Rule            string   `json:"rule"`
		Parts           []string `json:"parts"`
		WrapperPrefix   string   `json:"wrapper_prefix"`
		WrapperSuffix   string   `json:"wrapper_suffix"`
		ExpectedHits    []string `json:"expected_hits"`
		ExpectedScrubbed string  `json:"expected_scrubbed"`
	} `json:"rule_cases"`
	CleanCases []struct {
		Text            string   `json:"text"`
		ExpectedHits    []string `json:"expected_hits"`
		ExpectedScrubbed string  `json:"expected_scrubbed"`
	} `json:"clean_cases"`
	RegisteredCase struct {
		SecretParts       []string   `json:"secret_parts"`
		PemParts          []string   `json:"pem_parts"`
		ProbeParts        []string   `json:"probe_parts"`
		ExpectedHits      []string   `json:"expected_hits"`
		ExpectedScrubbed  string     `json:"expected_scrubbed"`
		ScanFieldsExpected []FieldHit `json:"scan_fields_expected"`
	} `json:"registered_case"`
	RedactDeep struct {
		InputJSONParts []string `json:"input_json_parts"`
		ExpectedB64    string   `json:"expected_b64"`
	} `json:"redact_deep"`
}

func TestGoldenSecretsVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "secrets.json"))
	if err != nil {
		t.Fatalf("read golden secrets.json: %v", err)
	}
	var vec secretsVectorFile
	if err := json.Unmarshal(raw, &vec); err != nil {
		t.Fatalf("decode secrets.json: %v", err)
	}

	reg := NewRegistry()
	for _, c := range vec.RuleCases {
		t.Run(c.Rule, func(t *testing.T) {
			input := c.WrapperPrefix + strings.Join(c.Parts, "") + c.WrapperSuffix
			hits := reg.Scan(input)
			if !reflect.DeepEqual(hits, c.ExpectedHits) {
				t.Fatalf("Scan hits mismatch for %s: got %v want %v", c.Rule, hits, c.ExpectedHits)
			}
			scrubbed := reg.ScrubText(input)
			if scrubbed != c.ExpectedScrubbed {
				t.Fatalf("ScrubText mismatch for %s: got %q want %q", c.Rule, scrubbed, c.ExpectedScrubbed)
			}
		})
	}

	for _, c := range vec.CleanCases {
		hits := reg.Scan(c.Text)
		if !reflect.DeepEqual(hits, c.ExpectedHits) {
			t.Fatalf("clean Scan mismatch for %q: got %v want %v", c.Text, hits, c.ExpectedHits)
		}
		scrubbed := reg.ScrubText(c.Text)
		if scrubbed != c.ExpectedScrubbed {
			t.Fatalf("clean ScrubText mismatch for %q: got %q want %q", c.Text, scrubbed, c.ExpectedScrubbed)
		}
	}

	reg.RegisterSecret(strings.Join(vec.RegisteredCase.SecretParts, ""))
	reg.RegisterSecret(strings.Join(vec.RegisteredCase.PemParts, ""))
	probe := strings.Join(vec.RegisteredCase.ProbeParts, "")
	if hits := reg.Scan(probe); !reflect.DeepEqual(hits, vec.RegisteredCase.ExpectedHits) {
		t.Fatalf("registered Scan mismatch: got %v want %v", hits, vec.RegisteredCase.ExpectedHits)
	}
	if scrubbed := reg.ScrubText(probe); scrubbed != vec.RegisteredCase.ExpectedScrubbed {
		t.Fatalf("registered ScrubText mismatch: got %q want %q", scrubbed, vec.RegisteredCase.ExpectedScrubbed)
	}
	fieldHits := reg.ScanFields(map[string]any{
		"subject": "ok",
		"body":    "val=" + strings.Join(vec.RegisteredCase.SecretParts, ""),
	})
	if !reflect.DeepEqual(fieldHits, vec.RegisteredCase.ScanFieldsExpected) {
		t.Fatalf("ScanFields mismatch: got %+v want %+v", fieldHits, vec.RegisteredCase.ScanFieldsExpected)
	}

	var deepInput any
	if err := json.Unmarshal([]byte(strings.Join(vec.RedactDeep.InputJSONParts, "")), &deepInput); err != nil {
		t.Fatalf("decode deep input: %v", err)
	}
	cleanDeep := reg.RedactDeep(deepInput)
	gotCanon, err := canonical.Encode(cleanDeep, true)
	if err != nil {
		t.Fatalf("canonicalize RedactDeep: %v", err)
	}
	wantBytes, err := base64.StdEncoding.DecodeString(vec.RedactDeep.ExpectedB64)
	if err != nil {
		t.Fatalf("decode expected_b64: %v", err)
	}
	if gotCanon != string(wantBytes) {
		t.Fatalf("RedactDeep mismatch:\n got: %s\nwant: %s", gotCanon, string(wantBytes))
	}

	// Cycle safety check
	cyclic := map[string]any{"safe": "ok"}
	cyclic["self"] = cyclic
	cyclicClean := reg.RedactDeep(cyclic).(map[string]any)
	if cyclicClean["self"] != "[circular]" {
		t.Fatalf("expected [circular] sentinel, got %v", cyclicClean["self"])
	}
}

type customFSM string

type nestedDetail struct {
	Note         string `json:"note"`
	SharedSecret string `json:"shared_secret"`
	Count        int    `json:"count"`
}

type sampleSupervisorState struct {
	Name         string            `json:"name"`
	FSMState     customFSM         `json:"fsm_state"`
	LastError    string            `json:"last_error"`
	RecentStderr []string          `json:"recent_stderr"`
	Health       map[string]any    `json:"health"`
	Meta         map[string]string `json:"meta"`
	Credentials  string
	KeyMaterial  string         `json:"private_key"`
	PrivateKey   string         // matches SecretFields case-insensitively (privateKey)
	Plaintext    any            `json:"plaintext"`
	Bundle       []byte         `json:"bundle"`
	SessionKey   int            `json:"session_key"`
	EmptySecret  string         `json:"derived_key,omitempty"`
	Nested       *nestedDetail  `json:"nested"`
	UpdatedAt    time.Time      `json:"updated_at"`
	unexported   string
}

type cyclicStruct struct {
	Label   string
	Next    *cyclicStruct
	SelfAny any
}

func TestRedactDeepStructTraversalAndCycles(t *testing.T) {
	reg := NewRegistry()
	customSec := "custom-runtime-secret-xyz987654"
	reg.RegisterSecret(customSec)
	ghTok := "ghp" + "_" + "0123456789abcdef0123456789abcdef0123"
	credKey := "cred" + "entials"
	privKey := "private" + "_key"
	now := time.Date(2026, 12, 11, 8, 0, 0, 0, time.UTC)

	orig := sampleSupervisorState{
		Name:         "demo-bridge",
		FSMState:     customFSM("ready"),
		LastError:    "auth failed with " + ghTok + " and " + customSec,
		RecentStderr: []string{"ok line", "leaked " + customSec},
		Health: map[string]any{
			"ok":     true,
			credKey:  "raw-health-creds",
			"detail": "token=" + ghTok,
			"nested_map": map[string]any{
				privKey: "raw-nested-key",
				"msg":   "saw " + customSec,
			},
		},
		Meta: map[string]string{
			"safe":  "hello",
			credKey: "raw-meta-creds",
			"note":  "val " + customSec,
		},
		Credentials: "raw-struct-creds",
		KeyMaterial: "raw-key-material",
		PrivateKey:  "raw-camel-key",
		Plaintext:   map[string]any{"a": "b"},
		Bundle:      []byte("raw-bundle-bytes"),
		SessionKey:  42,
		EmptySecret: "",
		Nested: &nestedDetail{
			Note:         "nested " + ghTok,
			SharedSecret: "raw-shared",
			Count:        7,
		},
		UpdatedAt:  now,
		unexported: "internal-unexported",
	}

	// 1. Struct passed by value preserves concrete type and redacts all secrets without mutating input.
	redactedAny := reg.RedactDeep(orig)
	got, ok := redactedAny.(sampleSupervisorState)
	if !ok {
		t.Fatalf("expected sampleSupervisorState value, got %T", redactedAny)
	}
	if got.Name != "demo-bridge" || got.FSMState != customFSM("ready") || !got.UpdatedAt.Equal(now) {
		t.Fatalf("clean fields altered: %+v", got)
	}
	if strings.Contains(got.LastError, ghTok) || strings.Contains(got.LastError, customSec) {
		t.Fatalf("LastError was not scrubbed: %q", got.LastError)
	}
	if len(got.RecentStderr) != 2 || got.RecentStderr[0] != "ok line" || strings.Contains(got.RecentStderr[1], customSec) {
		t.Fatalf("RecentStderr was not scrubbed: %+v", got.RecentStderr)
	}
	if got.Health["ok"] != true || got.Health["credentials"] != "[redacted]" {
		t.Fatalf("Health top-level redaction failed: %+v", got.Health)
	}
	if detail, _ := got.Health["detail"].(string); strings.Contains(detail, ghTok) {
		t.Fatalf("Health detail not scrubbed: %q", detail)
	}
	nestedMap, _ := got.Health["nested_map"].(map[string]any)
	if nestedMap["private_key"] != "[redacted]" || strings.Contains(nestedMap["msg"].(string), customSec) {
		t.Fatalf("Health nested_map not scrubbed: %+v", nestedMap)
	}
	if got.Meta["safe"] != "hello" || got.Meta["credentials"] != "[redacted]" || strings.Contains(got.Meta["note"], customSec) {
		t.Fatalf("Meta map not scrubbed: %+v", got.Meta)
	}
	if got.Credentials != "[redacted]" || got.KeyMaterial != "[redacted]" || got.PrivateKey != "[redacted]" {
		t.Fatalf("SecretFields struct strings not redacted: creds=%q key=%q pkey=%q", got.Credentials, got.KeyMaterial, got.PrivateKey)
	}
	if got.Plaintext != "[redacted]" {
		t.Fatalf("SecretFields any field not redacted: %#v", got.Plaintext)
	}
	if len(got.Bundle) != 0 || got.SessionKey != 0 {
		t.Fatalf("SecretFields non-string fields should be zeroed: bundle=%q sessionKey=%d", got.Bundle, got.SessionKey)
	}
	if got.EmptySecret != "" {
		t.Fatalf("empty omitempty SecretField should stay empty, got %q", got.EmptySecret)
	}
	if got.Nested == nil || strings.Contains(got.Nested.Note, ghTok) || got.Nested.SharedSecret != "[redacted]" || got.Nested.Count != 7 {
		t.Fatalf("Nested struct not redacted properly: %+v", got.Nested)
	}
	if orig.Credentials != "raw-struct-creds" || orig.Health["credentials"] != "raw-health-creds" {
		t.Fatalf("RedactDeep mutated original struct")
	}

	// 2. Pointer to struct preserves *T type and redacts recursively.
	ptrRedacted := reg.RedactDeep(&orig)
	gotPtr, ok := ptrRedacted.(*sampleSupervisorState)
	if !ok || gotPtr == nil {
		t.Fatalf("expected *sampleSupervisorState, got %T", ptrRedacted)
	}
	if gotPtr == &orig {
		t.Fatalf("expected deep copy pointer, got same pointer")
	}
	if gotPtr.Credentials != "[redacted]" || gotPtr.Health["credentials"] != "[redacted]" {
		t.Fatalf("pointer struct not redacted: %+v", gotPtr)
	}

	// 3. Struct nested inside map[string]any (Control Bus response shape).
	resp := map[string]any{"ok": true, "state": orig}
	rawJSON, err := json.Marshal(reg.RedactDeep(resp))
	if err != nil {
		t.Fatalf("marshal redacted resp: %v", err)
	}
	s := string(rawJSON)
	for _, leaked := range []string{ghTok, customSec, "raw-health-creds", "raw-struct-creds", "raw-key-material", "raw-camel-key", "raw-shared", "raw-nested-key"} {
		if strings.Contains(s, leaked) {
			t.Fatalf("redacted JSON leaked %q: %s", leaked, s)
		}
	}

	// 4. Cyclic pointer-to-struct must terminate without panic.
	cyc := &cyclicStruct{Label: "tok " + ghTok}
	cyc.Next = cyc
	cyc.SelfAny = cyc
	cycClean, ok := reg.RedactDeep(cyc).(*cyclicStruct)
	if !ok || cycClean == nil {
		t.Fatalf("expected *cyclicStruct, got %T", reg.RedactDeep(cyc))
	}
	if strings.Contains(cycClean.Label, ghTok) {
		t.Fatalf("cyclic struct Label not scrubbed: %q", cycClean.Label)
	}
	if cycClean.Next != nil {
		t.Fatalf("expected cyclic Next pointer cleared to nil, got %+v", cycClean.Next)
	}
	if cycClean.SelfAny != "[circular]" {
		t.Fatalf("expected cyclic SelfAny to be [circular], got %#v", cycClean.SelfAny)
	}

	// 5. Structured protocol-like Bundle struct field is preserved and scrubbed recursively (not zeroed to nil).
	type protoBundle struct {
		ID    string `json:"id"`
		Title string `json:"title"`
	}
	type protoActivation struct {
		Revision string       `json:"revision"`
		Bundle   *protoBundle `json:"bundle"`
	}
	act := protoActivation{
		Revision: "rev-1",
		Bundle:   &protoBundle{ID: "team-v1", Title: "Rules with leak " + ghTok},
	}
	actRedacted, ok := reg.RedactDeep(act).(protoActivation)
	if !ok || actRedacted.Bundle == nil {
		t.Fatalf("expected structured Bundle pointer preserved, got %+v", actRedacted)
	}
	if actRedacted.Bundle.ID != "team-v1" || strings.Contains(actRedacted.Bundle.Title, ghTok) {
		t.Fatalf("expected structured Bundle fields preserved and scrubbed, got %+v", actRedacted.Bundle)
	}
}
