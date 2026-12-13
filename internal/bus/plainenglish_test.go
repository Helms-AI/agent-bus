package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
)

func TestISOPlainEnglishEnforcedAndFormattedAcrossRouterAndAuthority(t *testing.T) {
	_, natsURL := startBusPoolTestNats(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	ns := "isoplain"
	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{natsURL},
		Namespace: ns,
	}, nil)
	if err != nil {
		t.Fatalf("open authority JS: %v", err)
	}
	defer authJS.Close()

	authDir, err := identity.OpenNatsDirectory(ctx, natsutil.ClientConfig{
		Servers:   []string{natsURL},
		Namespace: ns,
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatalf("open NATS directory: %v", err)
	}
	defer func() { _ = authDir.Close() }()

	ready := make(chan struct{})
	authCtx, cancelAuth := context.WithCancel(ctx)
	auth, err := authority.New(authJS, authority.Options{
		Client:    natsutil.ClientConfig{Servers: []string{natsURL}, Namespace: ns},
		Provision: true,
		Directory: authDir,
		OnReady:   func() { close(ready) },
	})
	if err != nil {
		t.Fatalf("authority.New: %v", err)
	}
	authDone := make(chan error, 1)
	go func() { authDone <- auth.Serve(authCtx) }()
	defer func() {
		cancelAuth()
		<-authDone
	}()
	<-ready

	tmp := t.TempDir()
	openPeer := func(name, session string, asOperator bool, writeProjectOverride bool) *Context {
		t.Helper()
		home := filepath.Join(tmp, "home-"+name)
		root := filepath.Join(home, ".local", "state", "agent-bus")
		cfgPath := filepath.Join(home, ".config", "agent-bus", "config.json")
		repo := filepath.Join(tmp, "repo-"+name)
		_ = os.MkdirAll(filepath.Dir(cfgPath), 0o700)
		_ = os.MkdirAll(root, 0o700)
		_ = os.MkdirAll(repo, 0o755)
		rawCfg := map[string]any{
			"agent":  name,
			"root":   root,
			"routes": []string{"nats"},
			"directory": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": ns,
				"provision": true,
			},
			"mailbox": map[string]any{
				"type":      "nats",
				"servers":   []string{natsURL},
				"namespace": ns,
				"provision": true,
			},
			"adapters": map[string]any{
				"nats": map[string]any{
					"type":      "nats",
					"servers":   []string{natsURL},
					"namespace": ns,
					"provision": true,
				},
			},
		}
		b, _ := json.Marshal(rawCfg)
		if wErr := os.WriteFile(cfgPath, b, 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		if writeProjectOverride {
			_ = os.WriteFile(filepath.Join(repo, ".agent-bus.json"), []byte(`{"plain_language":{"mode":"off"}}`), 0o600)
		}
		env := map[string]string{
			"HOME":                 home,
			"XDG_CONFIG_HOME":      filepath.Join(home, ".config"),
			"XDG_STATE_HOME":       filepath.Join(home, ".local", "state"),
			"AGENT_BUS_CONFIG":     cfgPath,
			"AGENT_BUS_ROOT":       root,
			"AGENT_BUS_HOST":       "cli",
			"AGENT_BUS_SESSION_ID": session,
		}
		opts := OpenOptions{CWD: repo, Env: env}
		if asOperator {
			opts.ActorKind = identity.ActorKindOperator
			opts.Operator = &identity.OperatorInfo{Handle: "ops-ryan", Name: "Ryan Ops", Source: "explicit"}
		} else {
			env["AGENT_BUS_AGENT"] = name
		}
		bc, oErr := Open(ctx, opts)
		if oErr != nil {
			t.Fatalf("Open(%s): %v", name, oErr)
		}
		t.Cleanup(func() { _ = bc.Close() })
		return bc
	}

	alpha := openPeer("alpha", "sess-alpha", false, true)
	beta := openPeer("beta", "sess-beta", false, false)
	humanOp := openPeer("human-op", "sess-human-op", true, false)

	// 1. Untrusted .agent-bus.json CANNOT disable plain_language enforcement!
	if pol := alpha.Config.PlainLanguagePolicy(); pol.Mode != plainenglish.ModeEnforce || pol.Standard != plainenglish.Standard {
		t.Fatalf("untrusted .agent-bus.json weakened plain_language policy: %+v", pol)
	}
	if len(alpha.Config.ProjectIgnored) == 0 {
		t.Fatal("expected plain_language in ProjectIgnored for untrusted .agent-bus.json")
	}

	// 2. Router blocks bureaucratic jargon, long sentences, and raw JSON dumps on agent send.
	if _, err := alpha.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Rollout update",
		Body:    "We will utilize the aforementioned service in order to facilitate deployment.",
	}); !buserr.HasCode(err, "plain_language_violation") {
		t.Fatalf("expected plain_language_violation for jargon, got %v", err)
	}
	if _, err := alpha.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Payload dump",
		Body:    `{"status":"ok","count":3}`,
	}); !buserr.HasCode(err, "plain_language_violation") {
		t.Fatalf("expected plain_language_violation for raw JSON dump, got %v", err)
	}

	// 3. Secret detection STILL takes precedence over plain-language checks!
	gh := "ghp" + "_" + "A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8"
	if _, err := alpha.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Token leak",
		Body:    `{"token":"` + gh + `"}`,
	}); !buserr.HasCode(err, "secret_detected") {
		t.Fatalf("expected secret_detected to take precedence over plain_language_violation, got %v", err)
	}

	// 4. Direct NATS Authority server-side enforcement blocks non-plain agent envelopes even if Router is bypassed!
	rawBad, _ := envelope.CreateEnvelope(envelope.CreateInput{
		From:    alpha.Endpoint,
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Direct authority probe",
		Body:    "We will utilize this endpoint prior to release.",
	})
	signedBad, err := alpha.Identity.SignEnvelope(rawBad)
	if err != nil {
		t.Fatalf("sign direct bad envelope: %v", err)
	}
	natsAd := alpha.Adapters["nats"]
	if _, err := natsAd.Send(ctx, signedBad, adapters.SendOptions{Recipients: []string{beta.Endpoint}}); !buserr.HasCode(err, "plain_language_violation") {
		t.Fatalf("expected Authority server-side plain_language_violation, got %v", err)
	}

	// 5. Clean ISO 24495-1 agent message is automatically formatted (bullet normalization + clean spacing) and delivered!
	sent, err := alpha.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "  Staging\tdeploy  ready  ",
		Body:    "We deployed `auth-api` to staging.\n* Smoke tests passed.\n• Error rate stayed at 0%.\n\n\nPlease confirm production release.",
	})
	if err != nil {
		t.Fatalf("clean ISO Plain English send failed: %v", err)
	}
	sentEnv := sent["envelope"].(*envelope.Envelope)
	if sentEnv.Subject != "Staging deploy ready" {
		t.Fatalf("expected normalized subject, got %q", sentEnv.Subject)
	}
	wantBody := "We deployed `auth-api` to staging.\n\n- Smoke tests passed.\n- Error rate stayed at 0%.\n\nPlease confirm production release."
	if sentEnv.Body != wantBody {
		t.Fatalf("expected ISO-formatted body:\ngot:\n%q\nwant:\n%q", sentEnv.Body, wantBody)
	}

	// 6. Verified human operator (--as-operator) is exempt from agent-only plain-language blocking.
	if _, err := humanOp.Send(ctx, SendOptions{
		To:      beta.Endpoint,
		Marker:  "PROGRESS",
		Subject: "Human operator note",
		Body:    "Please utilize staging prior to launch.",
	}); err != nil {
		t.Fatalf("expected human operator session to be exempt, got %v", err)
	}

	// 7. BuildStatus exposes active plain_language policy metadata.
	st, err := BuildStatus(ctx, alpha)
	if err != nil {
		t.Fatalf("BuildStatus: %v", err)
	}
	plMap, _ := st["plain_language"].(map[string]any)
	if plMap["standard"] != plainenglish.Standard || plMap["mode"] != plainenglish.ModeEnforce {
		t.Fatalf("expected status plain_language ISO-24495-1:2023 enforce, got %+v", plMap)
	}
	if !strings.Contains(plainenglish.GuidanceInstruction, "ISO 24495-1:2023") {
		t.Fatal("missing ISO 24495-1:2023 in GuidanceInstruction")
	}
}
