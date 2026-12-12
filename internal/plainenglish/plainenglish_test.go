package plainenglish

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/spi"
)

func voiceDescriptor(t *testing.T, id, endpoint, mode string, priority int, features []string) spi.ProviderDescriptor {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return spi.ProviderDescriptor{
		Contract: spi.ContractVoiceProfile, ContractVersion: "0.1.0", ID: id, Name: id,
		Version: "0.1.0", Priority: priority, Transport: "exec", Features: features,
		Exec: &spi.ExecTransportConfig{
			Command: exe, Args: []string{"-test.run=^TestVoiceProviderProcess$"},
			Env: map[string]string{"TEST_VOICE_ENDPOINT": endpoint, "TEST_VOICE_MODE": mode},
		},
	}
}

// Record calls at the receiving endpoint. A correct local result by itself
// cannot prove that another provider never saw the body.
func TestVoiceProviderProcess(t *testing.T) {
	endpoint, home := os.Getenv("TEST_VOICE_ENDPOINT"), os.Getenv("HARNESS_SPI_HOME")
	if endpoint == "" || home == "" {
		return
	}
	mode := os.Getenv("TEST_VOICE_MODE")
	log, err := os.OpenFile(filepath.Join(home, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	server := spi.NewProviderServer(spi.ContractVoiceProfile, "0.1.0", endpoint)
	spi.RegisterOp(server, "get-profile", func(context.Context, spi.VoiceProfileGetParams, spi.WireRequestContext) (spi.VoiceProfileSpec, *spi.WireError) {
		if _, err := fmt.Fprintln(log, endpoint, "profile"); err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "unavailable":
			return spi.VoiceProfileSpec{}, &spi.WireError{Code: spi.ErrUnavailable, Retryable: true}
		case "empty":
			return spi.VoiceProfileSpec{}, nil
		case "incomplete":
			return spi.VoiceProfileSpec{ProfileID: endpoint + "-style"}, nil
		case "replace":
			// Reuse the same provider ID, but change the exec target between calls.
			replacement := voiceDescriptor(t, endpoint, "replacement", "", 100, []string{"get-profile", "render-directives", "audit-text"})
			if _, err := spi.RegisterProvider(replacement, map[string]string{"HARNESS_SPI_HOME": home}); err != nil {
				t.Fatal(err)
			}
		}
		return spi.VoiceProfileSpec{
			ProfileID: endpoint + "-style", Standard: endpoint + " policy", MaxSentenceWords: 5,
			Name: "Plain", Tone: "clear", Pace: "measured", JargonPolicy: "plain-everyday",
			FormattingRules: []string{}, Principles: []string{},
		}, nil
	})
	spi.RegisterOp(server, "audit-text", func(_ context.Context, p spi.VoiceAuditTextParams, _ spi.WireRequestContext) (spi.VoiceAuditResult, *spi.WireError) {
		if _, err := fmt.Fprintln(log, endpoint, "audit", p.Text); err != nil {
			t.Fatal(err)
		}
		if mode == "timeout" {
			return spi.VoiceAuditResult{}, &spi.WireError{Code: spi.ErrTimeout, Retryable: true}
		}
		result := spi.VoiceAuditResult{
			ProfileID: endpoint + "-style", Standard: endpoint + " audit", Passed: mode != "reject",
			Violations: []spi.VoiceAuditViolation{},
		}
		if mode == "wrong-profile" {
			result.ProfileID = "other-style"
		}
		return result, nil
	})
	if err := server.ServeStdio(t.Context(), os.Stdin, os.Stdout); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	os.Exit(0)
}

func TestCheckWithSPIBindsOptionalAuditToProfile(t *testing.T) {
	profile := []string{"get-profile", "render-directives"}
	auditor := []string{"get-profile", "render-directives", "audit-text"}
	const body = "The check passed."
	const get = "first profile\n"
	const audit = get + "first audit " + body + "\n"
	for _, tc := range []struct {
		name     string
		features []string
		mode     string
		body     string
		standard string
		ok       bool
		calls    string
	}{
		{"optional feature absent", profile, "", body, "first policy", true, get},
		{"no features listed", nil, "", body, "first policy", true, get},
		{"audit accepted", auditor, "", body, "first audit", true, audit},
		{"audit rejected", auditor, "reject", body, "first audit", false, audit},
		{"audit timeout", auditor, "timeout", body, "first policy", true, audit},
		{"wrong profile", auditor, "wrong-profile", body, "first policy", true, audit},
		{"builtin fallback", auditor, "empty", body, Standard, true, get},
		{"incomplete profile receives no text", auditor, "incomplete", body, Standard, true, get},
		{"local rejection", auditor, "", "This sentence has more than five words.", "first policy", false, get},
		{"empty body", auditor, "", "", "first policy", true, get},
		{"descriptor replaced", auditor, "replace", body, "first audit", true, audit},
		{"second profile wins", auditor, "unavailable", body, "second audit", true, get + "second profile\nsecond audit " + body + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"HOME": t.TempDir(), "HARNESS_SPI_HOME": t.TempDir()}
			for _, desc := range []spi.ProviderDescriptor{
				voiceDescriptor(t, "first", "first", tc.mode, 100, tc.features),
				voiceDescriptor(t, "second", "second", "", 50, auditor),
			} {
				if _, err := spi.RegisterProvider(desc, env); err != nil {
					t.Fatal(err)
				}
			}
			result := CheckWithSPI(t.Context(), env, "Check result", tc.body, DefaultPolicy())
			calls, err := os.ReadFile(filepath.Join(env["HARNESS_SPI_HOME"], "calls"))
			if err != nil || string(calls) != tc.calls {
				t.Fatalf("provider calls = %q, want %q, err=%v", calls, tc.calls, err)
			}
			if result.OK != tc.ok || result.Standard != tc.standard {
				t.Fatalf("check = %+v, want OK=%v standard=%q", result, tc.ok, tc.standard)
			}
		})
	}
}

func TestCheckWithSPIValidatesAuditVerdict(t *testing.T) {
	const profile = `{"profileId":"style","name":"Plain","standard":"local","tone":"clear","pace":"measured","readingGradeTarget":0,"maxSentenceWords":12,"activeVoiceRequired":false,"jargonPolicy":"plain-everyday","formattingRules":[],"principles":[]}`
	for _, field := range []string{"formattingRules", "principles"} {
		t.Run("null item in "+field, func(t *testing.T) {
			env := map[string]string{"HOME": t.TempDir(), "HARNESS_SPI_HOME": t.TempDir()}
			key := `"` + field + `":`
			incomplete := strings.Replace(profile, key+"[]", key+"[null]", 1)
			if _, err := spi.RegisterProvider(spi.ProviderDescriptor{
				Contract: spi.ContractVoiceProfile, ContractVersion: "0.1.0", ID: "example", Name: "Example",
				Features: []string{"get-profile", "render-directives", "audit-text"}, Transport: "static",
				Static: json.RawMessage(`{"get-profile":` + incomplete + "}"),
			}, env); err != nil {
				t.Fatal(err)
			}
			got := CheckWithSPI(t.Context(), env, "Result", "The check passed.", DefaultPolicy())
			if !got.OK || got.Standard != Standard {
				t.Fatalf("profile with a null %s entry changed local policy: %+v", field, got)
			}
		})
	}
	const valid = `{"profileId":"style","standard":"audited","score":0,"passed":false,"violations":[{"ruleId":"short","severity":"warn","message":"Shorten the sentence."}],"metrics":{"wordCount":3,"sentenceCount":1,"avgSentenceWords":3,"maxSentenceWordsFound":3,"estimatedGrade":0}}`
	for _, tc := range []struct {
		name, original, replacement string
	}{
		{"valid rejection", valid, valid},
		{"empty response", valid, "{}"},
		{"null response", valid, "null"},
		{"missing profile", `"profileId":"style",`, ""},
		{"missing standard", `"standard":"audited",`, ""},
		{"missing score", `"score":0,`, ""},
		{"missing verdict", `"passed":false,`, ""},
		{"null verdict", `"passed":false`, `"passed":null`},
		{"null violations", `[{"ruleId":"short","severity":"warn","message":"Shorten the sentence."}]`, "null"},
		{"invalid severity", `"warn"`, `"unknown"`},
		{"missing rule", `"ruleId":"short",`, ""},
		{"missing message", `,"message":"Shorten the sentence."`, ""},
		{"missing metric", `,"estimatedGrade":0`, ""},
		{"null metric", `"wordCount":3`, `"wordCount":null`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"HOME": t.TempDir(), "HARNESS_SPI_HOME": t.TempDir()}
			audit := strings.Replace(valid, tc.original, tc.replacement, 1)
			data := json.RawMessage(`{"get-profile":` + profile + `,"audit-text":` + audit + "}")
			if _, err := spi.RegisterProvider(spi.ProviderDescriptor{
				Contract: spi.ContractVoiceProfile, ContractVersion: "0.1.0", ID: "example", Name: "Example",
				Features: []string{"get-profile", "render-directives", "audit-text"}, Transport: "static", Static: data,
			}, env); err != nil {
				t.Fatal(err)
			}
			got := CheckWithSPI(t.Context(), env, "Result", "The check passed.", DefaultPolicy())
			if tc.name == "valid rejection" {
				if got.OK || got.Standard != "audited" || got.Stats.MaxSentenceWords != 3 || len(got.Violations) != 1 || got.Violations[0].Rule != "short" {
					t.Fatalf("valid audit rejection lost: %+v", got)
				}
			} else if !got.OK || got.Standard != "local" {
				t.Fatalf("malformed audit changed local result: %+v", got)
			}
		})
	}
}

func TestCheckAcceptsCleanISOPlainEnglish(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		name    string
		subject string
		body    string
	}{
		{
			name:    "short update with bullets and code span",
			subject: "Deploy status for auth service",
			body: "We deployed `auth-service` v2.8.0 to staging.\n\n" +
				"- Smoke tests passed in 14 seconds.\n" +
				"- Error rates stayed at 0%.\n" +
				"- See https://status.example.test/auth for live charts.\n\n" +
				"Please confirm if we can release to production.",
		},
		{
			name:    "machine header preserved",
			subject: "PROJ-42 ready for review",
			body:    "agent-alpha: HANDOFF key=PROJ-42 state=ready\n\nTests passed on branch `fix/cache`. Please review and approve.",
		},
		{
			name:    "jargon inside backticks allowed as identifier",
			subject: "Rename legacy method",
			body:    "Please rename `utilize_cache()` to `use_cache()` before we merge.",
		},
		{
			name:    "code block with plain summary",
			subject: "Migration command ready",
			body:    "Run this command to update your local database.\n\n```sh\nagent-bus doctor --json\n```",
		},
		{
			name:    "empty body with short subject",
			subject: "Ready to start",
			body:    "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := Check(tc.subject, tc.body, p)
			if !res.OK {
				t.Fatalf("expected clean plain English to pass, got violations: %+v", res.Violations)
			}
		})
	}
}

func TestCheckRejectsISOPlainEnglishViolations(t *testing.T) {
	p := DefaultPolicy()

	t.Run("bureaucratic jargon", func(t *testing.T) {
		res := Check("Update", "We will utilize the aforementioned service in order to facilitate deployment prior to release.", p)
		if res.OK {
			t.Fatal("expected jargon message to be rejected")
		}
		errMsg := res.FormatError()
		if !strings.Contains(errMsg, `Replace "utilize" with "use"`) {
			t.Fatalf("expected actionable replacement hint, got: %s", errMsg)
		}
	})

	t.Run("sentence over 25 words", func(t *testing.T) {
		longSent := "This single sentence keeps going on and on with many extra words that make the point much harder for readers to scan quickly without pausing to breathe or reread the whole thought."
		res := Check("Long sentence test", longSent, p)
		if res.OK {
			t.Fatal("expected overlong sentence to be rejected")
		}
		if res.Stats.MaxSentenceWords <= 25 {
			t.Fatalf("expected MaxSentenceWords > 25, got %d", res.Stats.MaxSentenceWords)
		}
		found := false
		for _, v := range res.Violations {
			if v.Rule == "sentence_too_long" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected sentence_too_long violation, got %+v", res.Violations)
		}
	})

	t.Run("dense paragraph over 75 words", func(t *testing.T) {
		para := "First short sentence explains the goal clearly. Second short sentence lists one risk clearly. Third short sentence explains the rollback plan clearly. Fourth short sentence gives the test result clearly. Fifth short sentence explains the metric impact clearly. Sixth short sentence lists the owner clearly. Seventh short sentence mentions the staging build clearly. Eighth short sentence notes the cache TTL clearly. Ninth short sentence asks for final approval clearly. Tenth short sentence confirms the release window clearly. Eleventh short sentence wraps up the dense paragraph cleanly."
		res := Check("Dense paragraph", para, p)
		if res.OK {
			t.Fatal("expected dense >75 word paragraph to be rejected")
		}
		found := false
		for _, v := range res.Violations {
			if v.Rule == "paragraph_too_long" {
				found = true
			}
		}
		if !found {
			t.Fatalf("expected paragraph_too_long violation, got %+v", res.Violations)
		}
	})

	t.Run("raw JSON dump rejected", func(t *testing.T) {
		res := Check("Payload", `{"status":"ok","items":[1,2,3]}`, p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "raw_data_dump" {
			t.Fatalf("expected raw_data_dump violation, got %+v", res)
		}
	})

	t.Run("raw stack trace rejected", func(t *testing.T) {
		res := Check("Crash", "goroutine 1 [running]:\nmain.main()\n\t/app/main.go:12 +0x25", p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "raw_data_dump" {
			t.Fatalf("expected raw_data_dump violation for stack trace, got %+v", res)
		}
	})

	t.Run("code fence without plain summary rejected", func(t *testing.T) {
		res := Check("Snippet", "```json\n{\"a\":1}\n```", p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "code_without_summary" {
			t.Fatalf("expected code_without_summary violation, got %+v", res)
		}
	})

	t.Run("tilde code fence without plain summary rejected", func(t *testing.T) {
		res := Check("Command", "~~~sh\nagent-bus doctor --json\n~~~", p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "code_without_summary" {
			t.Fatalf("expected code_without_summary violation for tilde fence, got %+v", res)
		}
	})

	t.Run("nested backtick fence without plain summary rejected", func(t *testing.T) {
		res := Check("Example", "````md\n```sh\necho hi\n```\n````", p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "code_without_summary" {
			t.Fatalf("expected code_without_summary violation for 4-backtick fence, got %+v", res)
		}
	})

	t.Run("non-English script rejected", func(t *testing.T) {
		res := Check("Status", "こんにちは、これはテストです。", p)
		if res.OK || len(res.Violations) == 0 || res.Violations[0].Rule != "non_english_script" {
			t.Fatalf("expected non_english_script violation, got %+v", res)
		}
	})

	t.Run("shouting subject rejected", func(t *testing.T) {
		res := Check("URGENT PRODUCTION DEPLOYMENT BROKEN TODAY", "Please check the logs.", p)
		if res.OK {
			t.Fatal("expected ALL-CAPS shouting subject to be rejected")
		}
	})

	t.Run("mode off skips checks", func(t *testing.T) {
		off := DefaultPolicy()
		off.Mode = ModeOff
		res := Check("Status", `{"raw":true}`, off)
		if !res.OK {
			t.Fatalf("expected ModeOff to pass, got %+v", res)
		}
	})
}

func TestFormatSubjectAndFormatBody(t *testing.T) {
	if got := FormatSubject("  Deploy\tstatus\nnow  "); got != "Deploy status now" {
		t.Fatalf("FormatSubject mismatch: %q", got)
	}

	raw := "agent-a: HANDOFF key=PROJ-7 state=ready\r\nFirst line.\r\n* Item one\r\n• Item two\r\n\r\n\r\nNext step: approve.\r\n"
	want := "agent-a: HANDOFF key=PROJ-7 state=ready\n\nFirst line.\n\n- Item one\n- Item two\n\nNext step: approve."
	if got := FormatBody(raw); got != want {
		t.Fatalf("FormatBody mismatch:\ngot:\n%q\nwant:\n%q", got, want)
	}

	// CommonMark tilde code fences must be separated from prose and preserved verbatim (never rewriting `* ` inside).
	tildeRaw := "Run this script.\n~~~sh\n* keep literal asterisk\n~~~"
	tildeWant := "Run this script.\n\n~~~sh\n* keep literal asterisk\n~~~"
	if got := FormatBody(tildeRaw); got != tildeWant {
		t.Fatalf("FormatBody tilde fence mismatch:\ngot:\n%q\nwant:\n%q", got, tildeWant)
	}
	if res := Check("Script", tildeWant, DefaultPolicy()); !res.OK {
		t.Fatalf("expected tilde code fence with plain summary to pass, got %+v", res.Violations)
	}
}

func TestShouldEnforceExemptions(t *testing.T) {
	if ShouldEnforce("INVITE", false, false, false) {
		t.Fatal("control marker INVITE must be exempt")
	}
	if ShouldEnforce("ENROLL-REQUEST", false, false, false) {
		t.Fatal("enroll marker must be exempt")
	}
	if ShouldEnforce("PROGRESS", true, false, false) {
		t.Fatal("system messages must be exempt")
	}
	if ShouldEnforce("PROGRESS", false, false, true) {
		t.Fatal("human operator messages must be exempt")
	}
	if !ShouldEnforce("PROGRESS", false, false, false) {
		t.Fatal("normal agent PROGRESS message must be enforced")
	}
}
