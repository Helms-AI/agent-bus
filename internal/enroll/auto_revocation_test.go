package enroll

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func testDeviceFP(label string) string {
	sum := sha256.Sum256([]byte("test-device-key:" + label))
	return hex.EncodeToString(sum[:])
}

func TestAutoRuleRefusesRedemptionAfterIssuerRevoked(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, _, _, _ := newTestEnrollerPair(t, func() time.Time { return now })

	issuerFP := testDeviceFP("owner-device-1")
	rule, err := RuleTemplate("agent-*", []AuthIdentity{{Source: "github", ID: "alice"}}, []string{"chat"}, "", "30d", now)
	if err != nil {
		t.Fatalf("RuleTemplate: %v", err)
	}
	if err := StampRuleIssuer(rule, IssuerProof{Actor: "owner", DeviceKeyFP: issuerFP}); err != nil {
		t.Fatalf("StampRuleIssuer: %v", err)
	}
	reg := approver.router.RawConfig["registry"].(map[string]any)
	reg["auto_approve"] = []any{rule}

	// 1. While issuer is active and in approvers, auto-approve succeeds.
	noPost := false
	reqRes, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost})
	if err != nil {
		t.Fatalf("requester.Request: %v", err)
	}
	line := reqRes["blob"].(string)
	approved, err := approver.AutoApprove(ctx, AutoApproveOptions{
		Request:  line,
		Identity: &AuthIdentity{Source: "github", ID: "alice"},
	})
	if err != nil {
		t.Fatalf("expected active issuer auto-approve to succeed, got %v", err)
	}
	if approved["grant_id"] == "" {
		t.Fatalf("expected grant_id in approval result: %+v", approved)
	}

	// 2. Revoke the issuer's device key -> next auto-approve MUST fail with inviter_revoked (CategoryAuth).
	if err := approver.RevokeDeviceKey(issuerFP); err != nil {
		t.Fatalf("RevokeDeviceKey: %v", err)
	}
	_, _ = approver.AutoRelease("agent-new")
	reqRes2, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost, Replace: true})
	if err != nil {
		t.Fatalf("requester.Request 2: %v", err)
	}
	_, err = approver.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqRes2["blob"].(string),
		Identity: &AuthIdentity{Source: "github", ID: "alice"},
	})
	if !buserr.HasCode(err, "inviter_revoked") {
		t.Fatalf("expected inviter_revoked after device key revocation, got %v", err)
	}
	if be, ok := buserr.AsBusError(err); !ok || be.Category != buserr.CategoryAuth {
		t.Fatalf("expected inviter_revoked category auth, got %+v", be)
	}

	// 3. Remove issuer from registry.approvers -> fails with inviter_revoked even with unrevoked device key.
	otherFP := testDeviceFP("owner-device-2")
	if err := StampRuleIssuer(rule, IssuerProof{Actor: "owner", DeviceKeyFP: otherFP}); err != nil {
		t.Fatalf("StampRuleIssuer 2: %v", err)
	}
	reg["approvers"] = []string{"other-approver"}
	_, err = approver.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqRes2["blob"].(string),
		Identity: &AuthIdentity{Source: "github", ID: "alice"},
	})
	if !buserr.HasCode(err, "inviter_revoked") {
		t.Fatalf("expected inviter_revoked after issuer removed from approvers, got %v", err)
	}

	// 4. Legacy rule without issued_by remains valid under legacy mode.
	delete(rule, "issued_by")
	reg["approvers"] = []string{"owner"}
	if _, err := approver.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqRes2["blob"].(string),
		Identity: &AuthIdentity{Source: "github", ID: "alice"},
	}); err != nil {
		t.Fatalf("expected legacy rule without issued_by to remain valid, got %v", err)
	}
}

func TestGrantRedemptionStampsIssuedByAndRefusesRevokedIssuer(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, time.June, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, _, _, _ := newTestEnrollerPair(t, func() time.Time { return now })

	pub, err := approver.ApproverPublicKey()
	if err != nil {
		t.Fatalf("ApproverPublicKey: %v", err)
	}
	noPost := false
	reqRes, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &noPost})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	reqLine := reqRes["blob"].(string)
	words := reqRes["words"].(string)

	appRes, err := approver.Approve(ctx, words, ApproveOptions{
		RequestBlob: &reqLine,
		Adapters:    []string{"chat"},
		Blob:        true,
		Post:        &noPost,
	})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	grantLine := appRes["blob"].(string)
	blob, err := DecodeGrant(grantLine)
	if err != nil {
		t.Fatalf("DecodeGrant: %v", err)
	}
	var hdr EnrollGrant
	if err := json.Unmarshal([]byte(blob.H), &hdr); err != nil {
		t.Fatalf("unmarshal EnrollGrant: %v", err)
	}
	if hdr.IssuedBy == nil || hdr.IssuedBy.Actor != "owner" || len(hdr.IssuedBy.DeviceKeyFP) != 64 {
		t.Fatalf("expected newly created grant to stamp issued_by, got %+v", hdr.IssuedBy)
	}

	// Revoke the issuer's device key on the requester's enroller before Accept.
	if err := requester.RevokeDeviceKey(hdr.IssuedBy.DeviceKeyFP); err != nil {
		t.Fatalf("RevokeDeviceKey: %v", err)
	}
	_, err = requester.Accept(ctx, AcceptOptions{
		Blob:        &grantLine,
		ApproverKey: pub["public_key"].(string),
	})
	if !buserr.HasCode(err, "inviter_revoked") {
		t.Fatalf("expected inviter_revoked on grant redemption after issuer revocation, got %v", err)
	}
}

func runConcurrentSpendSuite(t *testing.T, store SpendStore) {
	t.Helper()
	ctx := context.Background()
	const workers = 24
	const tokenID = "one-time-grant-token-1"

	start := make(chan struct{})
	var winners atomic.Int32
	var alreadySpent atomic.Int32
	var otherErrors atomic.Int32
	var winReceipt SpendReceipt
	var winMu sync.Mutex

	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			claimant := "claimant-" + hex.EncodeToString([]byte{byte(idx)})
			receipt, err := store.ClaimOnce(ctx, tokenID, claimant)
			if err == nil {
				winners.Add(1)
				winMu.Lock()
				winReceipt = receipt
				winMu.Unlock()
				return
			}
			if buserr.HasCode(err, "already_spent") {
				alreadySpent.Add(1)
				return
			}
			otherErrors.Add(1)
			t.Errorf("unexpected error from ClaimOnce: %v", err)
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || alreadySpent.Load() != workers-1 || otherErrors.Load() != 0 {
		t.Fatalf("concurrent ClaimOnce: winners=%d already_spent=%d other=%d (want 1, %d, 0)",
			winners.Load(), alreadySpent.Load(), otherErrors.Load(), workers-1)
	}

	if err := store.Finalize(ctx, winReceipt); err != nil {
		t.Fatalf("Finalize winner: %v", err)
	}
	// Abort after Finalize must NEVER un-spend a finalized token.
	if err := store.Abort(ctx, winReceipt); err != nil {
		t.Fatalf("Abort after Finalize: %v", err)
	}
	if _, err := store.ClaimOnce(ctx, tokenID, "late-claimant"); !buserr.HasCode(err, "already_spent") {
		t.Fatalf("expected already_spent after Finalize, got %v", err)
	}

	// Abort on an unfinalized claim releases the token for a subsequent claimant.
	const retryToken = "retryable-token-2"
	r1, err := store.ClaimOnce(ctx, retryToken, "first-claimant")
	if err != nil {
		t.Fatalf("ClaimOnce retryToken: %v", err)
	}
	if err := store.Abort(ctx, r1); err != nil {
		t.Fatalf("Abort unfinalized claim: %v", err)
	}
	r2, err := store.ClaimOnce(ctx, retryToken, "second-claimant")
	if err != nil {
		t.Fatalf("ClaimOnce after Abort failed: %v", err)
	}
	if err := store.Finalize(ctx, r2); err != nil {
		t.Fatalf("Finalize retryToken: %v", err)
	}
}

func TestConcurrentOneUseSpendAllowsExactlyOneWinner(t *testing.T) {
	t.Run("local_file_o_excl", func(t *testing.T) {
		store := NewFileSpendStore(t.TempDir(), nil)
		runConcurrentSpendSuite(t, store)
	})

	t.Run("nats_kv_cas", func(t *testing.T) {
		srv, err := natsserver.NewServer(&natsserver.Options{
			Host:      "127.0.0.1",
			Port:      -1,
			JetStream: true,
			StoreDir:  t.TempDir(),
		})
		if err != nil {
			t.Fatalf("start nats server: %v", err)
		}
		go srv.Start()
		t.Cleanup(srv.Shutdown)
		if !srv.ReadyForConnections(5 * time.Second) {
			t.Fatal("nats server not ready")
		}

		nc, err := nats.Connect(srv.ClientURL())
		if err != nil {
			t.Fatalf("nats connect: %v", err)
		}
		t.Cleanup(nc.Close)
		js, err := nc.JetStream()
		if err != nil {
			t.Fatalf("jetstream: %v", err)
		}
		kv, err := js.CreateKeyValue(&nats.KeyValueConfig{
			Bucket:  "ABSPEND_TEST",
			Storage: nats.FileStorage,
			History: 1,
		})
		if err != nil {
			t.Fatalf("create kv: %v", err)
		}
		store := NewKVSpendStore(kv, "spend.", nil)
		runConcurrentSpendSuite(t, store)
	})
}
