package mcp

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/protocol"
)

func TestProtocolStatusSelectsHighestSequenceReceiptPerSession(t *testing.T) {
	ctx := context.Background()
	cwd, _, envAlpha := setupMCPEnv(t)
	srv := NewServer(ServerOptions{CWD: cwd, Env: envAlpha})

	// Clone environment for a second visible session (agent-beta) sharing the same root/config.
	envBeta := make(map[string]string, len(envAlpha))
	for k, v := range envAlpha {
		envBeta[k] = v
	}
	envBeta["AGENT_BUS_AGENT"] = "agent-beta"
	envBeta["AGENT_BUS_SESSION_ID"] = "mcp-test-session-beta"

	// Ensure both sessions exist in the shared identity directory.
	bcAlpha, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: envAlpha, NeedProtocol: true})
	if err != nil {
		t.Fatalf("bus.Open(alpha): %v", err)
	}
	defer func() { _ = bcAlpha.Close() }()

	bcBeta, err := bus.Open(ctx, bus.OpenOptions{CWD: cwd, Env: envBeta, NeedProtocol: true})
	if err != nil {
		t.Fatalf("bus.Open(beta): %v", err)
	}
	defer func() { _ = bcBeta.Close() }()

	// Initialize publisher keys and publish v1 then v2.
	if _, err := protocol.InitKeys(bcAlpha.Config.Root(), nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}

	b1 := protocol.BuiltinProtocol()
	b1.Title = "Status Coverage v1"
	v1, err := bcAlpha.Registry.Publish(ctx, b1, protocol.PublishOptions{Actor: bcAlpha.Principal})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}

	// Both alpha and beta emit receipts for v1 (seq=1).
	if _, err := bcAlpha.Registry.Receipt(ctx, bcAlpha.Identity.Address, bcAlpha.Principal, v1.Revision, "delivered"); err != nil {
		t.Fatalf("alpha receipt v1: %v", err)
	}
	if _, err := bcBeta.Registry.Receipt(ctx, bcBeta.Identity.Address, bcBeta.Principal, v1.Revision, "delivered"); err != nil {
		t.Fatalf("beta receipt v1: %v", err)
	}

	// Publish v2 (seq=2).
	b2 := protocol.BuiltinProtocol()
	b2.Title = "Status Coverage v2"
	v2, err := bcAlpha.Registry.Publish(ctx, b2, protocol.PublishOptions{Actor: bcAlpha.Principal, ExpectedRevision: v1.Revision})
	if err != nil {
		t.Fatalf("Publish v2: %v", err)
	}

	// Alpha loads v2 (loaded -> delivered); beta stays at v1.
	if _, err := bcAlpha.Registry.Receipt(ctx, bcAlpha.Identity.Address, bcAlpha.Principal, v2.Revision, "loaded"); err != nil {
		t.Fatalf("alpha receipt v2 loaded: %v", err)
	}

	checkCoverage := func(wantAlphaStatus, wantAlphaRev, wantBetaStatus, wantBetaRev string) {
		t.Helper()
		txt, isErr, rpcErr := callToolJSON(t, srv, envAlpha, "protocol_status", map[string]any{"agents": true})
		if rpcErr != nil || isErr {
			t.Fatalf("protocol_status failed: isErr=%v rpcErr=%+v txt=%s", isErr, rpcErr, txt)
		}
		var payload struct {
			Coverage []struct {
				Session      string `json:"session"`
				Agent        string `json:"agent"`
				Status       string `json:"status"`
				LastRevision string `json:"last_revision"`
			} `json:"coverage"`
		}
		if err := json.Unmarshal([]byte(txt), &payload); err != nil {
			t.Fatalf("decode protocol_status: %v (%s)", err, txt)
		}
		bySession := map[string]struct {
			status string
			rev    string
		}{}
		for _, c := range payload.Coverage {
			bySession[c.Session] = struct {
				status string
				rev    string
			}{status: c.Status, rev: c.LastRevision}
		}
		gotA, okA := bySession[bcAlpha.Identity.Address]
		if !okA {
			t.Fatalf("alpha session %q missing from coverage: %+v", bcAlpha.Identity.Address, payload.Coverage)
		}
		if gotA.status != wantAlphaStatus || gotA.rev != wantAlphaRev {
			t.Fatalf("alpha coverage mismatch: got status=%q rev=%q, want status=%q rev=%q",
				gotA.status, gotA.rev, wantAlphaStatus, wantAlphaRev)
		}
		gotB, okB := bySession[bcBeta.Identity.Address]
		if !okB {
			t.Fatalf("beta session %q missing from coverage: %+v", bcBeta.Identity.Address, payload.Coverage)
		}
		if gotB.status != wantBetaStatus || gotB.rev != wantBetaRev {
			t.Fatalf("beta coverage mismatch: got status=%q rev=%q, want status=%q rev=%q",
				gotB.status, gotB.rev, wantBetaStatus, wantBetaRev)
		}
	}

	// After alpha loads v2, alpha MUST report v2 "loaded" (not stuck on v1!), while beta is "pending" at v1.
	checkCoverage("loaded", v2.Revision, "pending", v1.Revision)

	// Upgrade alpha to "delivered" at v2 -> coverage reports "delivered" at v2.
	if _, err := bcAlpha.Registry.Receipt(ctx, bcAlpha.Identity.Address, bcAlpha.Principal, v2.Revision, "delivered"); err != nil {
		t.Fatalf("alpha receipt v2 delivered: %v", err)
	}
	checkCoverage("delivered", v2.Revision, "pending", v1.Revision)

	// Subsequent "loaded" at v2 must not downgrade "delivered".
	if _, err := bcAlpha.Registry.Receipt(ctx, bcAlpha.Identity.Address, bcAlpha.Principal, v2.Revision, "loaded"); err != nil {
		t.Fatalf("alpha receipt v2 loaded after delivered: %v", err)
	}
	checkCoverage("delivered", v2.Revision, "pending", v1.Revision)
}
