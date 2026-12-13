package protocol

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func verifyDomainCompat(tag string, payload map[string]any, sig, spkiB64 string) bool {
	pub, err := ParseSPKIBase64(spkiB64)
	if err != nil {
		return false
	}
	return crypto.VerifyDomain(tag, payload, sig, pub, "base64", false, true)
}

type goldenProtocolVectors struct {
	V       int `json:"v"`
	Builtin struct {
		Bundle   map[string]any `json:"bundle"`
		Digest   string         `json:"digest"`
		Revision string         `json:"revision"`
	} `json:"builtin"`
	PublisherKey struct {
		PublicHex string `json:"public_hex"`
		SPKIB64   string `json:"spki_der_b64"`
		SPKIPEM   string `json:"spki_pem"`
	} `json:"publisher_key"`
	Namespace string `json:"namespace"`
	Chain     []struct {
		Key              string         `json:"key"`
		Raw              map[string]any `json:"raw"`
		VerifiedRevision string         `json:"verified_revision"`
		Digest           string         `json:"digest"`
	} `json:"chain"`
	StagedAbort struct {
		StageKey      string         `json:"stage_key"`
		StageRow      map[string]any `json:"stage_row"`
		StageRevision string         `json:"stage_revision"`
		AbortKey      string         `json:"abort_key"`
		AbortRow      map[string]any `json:"abort_row"`
	} `json:"staged_abort"`
	Enforcement struct {
		Bundle            map[string]any     `json:"bundle"`
		ValidEnvelope     *envelope.Envelope `json:"valid_envelope"`
		InvalidEnvelope   *envelope.Envelope `json:"invalid_envelope"`
		ExpectedErrorCode string             `json:"expected_error_code"`
	} `json:"enforcement"`
	MarkdownCodec struct {
		Confluence struct {
			Input struct {
				URL         string `json:"url"`
				PageVersion int    `json:"page_version"`
				Title       string `json:"title"`
				Markdown    string `json:"markdown"`
			} `json:"input"`
			Compiled struct {
				Bundle            map[string]any `json:"bundle"`
				Digest            string         `json:"digest"`
				HasRulesBlock     bool           `json:"has_rules_block"`
				RuleCount         int            `json:"rule_count"`
				InstructionsBytes int            `json:"instructions_bytes"`
			} `json:"compiled"`
			RenderedRev1 struct {
				Markdown string `json:"markdown"`
				Revision string `json:"revision"`
				Sequence int    `json:"sequence"`
				Digest   string `json:"digest"`
				Title    string `json:"title"`
			} `json:"rendered_rev1"`
		} `json:"confluence"`
		MarkdownYAML struct {
			Input struct {
				Title    string         `json:"title"`
				Source   map[string]any `json:"source"`
				Markdown string         `json:"markdown"`
			} `json:"input"`
			Compiled struct {
				Bundle            map[string]any `json:"bundle"`
				Digest            string         `json:"digest"`
				HasRulesBlock     bool           `json:"has_rules_block"`
				RuleCount         int            `json:"rule_count"`
				InstructionsBytes int            `json:"instructions_bytes"`
				Format            string         `json:"format"`
			} `json:"compiled"`
		} `json:"markdown_yaml"`
	} `json:"markdown_codec"`
}

func readGoldenProtocolVectors(t *testing.T) goldenProtocolVectors {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "protocol.json"))
	if err != nil {
		t.Fatalf("read protocol.json: %v", err)
	}
	var v goldenProtocolVectors
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("decode protocol.json: %v", err)
	}
	return v
}

func TestGoldenProtocolVectors(t *testing.T) {
	vec := readGoldenProtocolVectors(t)

	// 1. Builtin bundle digest and genesis revision
	genesis, err := BuiltinGenesis(BuiltinProtocol())
	if err != nil {
		t.Fatalf("BuiltinGenesis: %v", err)
	}
	if genesis.Digest != vec.Builtin.Digest || genesis.Revision != vec.Builtin.Revision {
		t.Fatalf("builtin mismatch:\ngot  dig=%s rev=%s\nwant dig=%s rev=%s",
			genesis.Digest, genesis.Revision, vec.Builtin.Digest, vec.Builtin.Revision)
	}

	// 2. Signed activation chain verification
	pubKey, err := ParseSPKIBase64(vec.PublisherKey.SPKIB64)
	if err != nil {
		t.Fatalf("ParseSPKIBase64: %v", err)
	}
	prev := genesis
	var rev1 *ActivationRecord
	for _, entry := range vec.Chain {
		rec, err := VerifyActivationRow(entry.Raw, prev, pubKey, ValidateBundle)
		if err != nil {
			t.Fatalf("VerifyActivationRow(%s): %v", entry.Key, err)
		}
		if rec.Revision != entry.VerifiedRevision || rec.Digest != entry.Digest {
			t.Fatalf("chain(%s) mismatch: got rev=%s dig=%s, want rev=%s dig=%s",
				entry.Key, rec.Revision, rec.Digest, entry.VerifiedRevision, entry.Digest)
		}
		if rec.Sequence == 1 {
			rev1 = rec
		}
		prev = rec
	}

	// 3. Staged & Abort verification against store + registry
	ctx := context.Background()
	memState := NewMemoryStoreState()
	store := NewMemoryProtocolStore(memState, vec.Namespace)
	for _, entry := range vec.Chain {
		ok, err := store.Create(ctx, entry.Key, entry.Raw)
		if err != nil || !ok {
			t.Fatalf("seed %s: ok=%v err=%v", entry.Key, ok, err)
		}
	}
	reg, err := OpenRegistry(RegistryOptions{
		Store:        store,
		Verification: pubKey,
	})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	head, err := reg.Current(ctx)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}
	if head.Sequence != 3 || head.Revision != vec.Chain[2].VerifiedRevision {
		t.Fatalf("unexpected head after golden chain: seq=%d rev=%s", head.Sequence, head.Revision)
	}

	_, err = store.Create(ctx, vec.StagedAbort.StageKey, vec.StagedAbort.StageRow)
	if err != nil {
		t.Fatalf("seed stage: %v", err)
	}
	staged, err := reg.Staged(ctx)
	if err != nil || staged == nil || staged.Sequence != 4 || staged.Revision != vec.StagedAbort.StageRevision {
		t.Fatalf("expected active staged sequence 4 rev=%s, got %+v err=%v", vec.StagedAbort.StageRevision, staged, err)
	}
	_, err = store.Create(ctx, vec.StagedAbort.AbortKey, vec.StagedAbort.AbortRow)
	if err != nil {
		t.Fatalf("seed abort: %v", err)
	}
	abortMap := vec.StagedAbort.AbortRow["abort"].(map[string]any)
	abortSig := vec.StagedAbort.AbortRow["signature"].(string)
	if !verifyDomainCompat(AbortSignDomain, abortMap, abortSig, vec.PublisherKey.SPKIB64) {
		t.Fatalf("abort_row signature verification failed against %s", AbortSignDomain)
	}
	stagedAfterAbort, err := reg.Staged(ctx)
	if err != nil || stagedAfterAbort != nil {
		t.Fatalf("expected nil staged after abort, got %+v err=%v", stagedAfterAbort, err)
	}

	// 4. Enforcement pass + fail
	enforcedBundle, err := ValidateBundle(vec.Enforcement.Bundle)
	if err != nil {
		t.Fatalf("ValidateBundle(enforcement): %v", err)
	}
	if err := EnforceBundle(enforcedBundle, vec.Enforcement.ValidEnvelope); err != nil {
		t.Fatalf("EnforceBundle valid failed: %v", err)
	}
	if err := EnforceBundle(enforcedBundle, vec.Enforcement.InvalidEnvelope); !buserr.HasCode(err, vec.Enforcement.ExpectedErrorCode) {
		t.Fatalf("EnforceBundle invalid expected %s, got %v", vec.Enforcement.ExpectedErrorCode, err)
	}

	// 5. Markdown & Confluence compilation + backup page round-trip
	confRes, err := CompileConfluencePage(ConfluenceCompileOptions{
		URL:         vec.MarkdownCodec.Confluence.Input.URL,
		PageVersion: vec.MarkdownCodec.Confluence.Input.PageVersion,
		Title:       vec.MarkdownCodec.Confluence.Input.Title,
		Markdown:    vec.MarkdownCodec.Confluence.Input.Markdown,
	})
	if err != nil {
		t.Fatalf("CompileConfluencePage: %v", err)
	}
	if confRes.Digest != vec.MarkdownCodec.Confluence.Compiled.Digest ||
		!confRes.HasRulesBlock ||
		confRes.RuleCount != vec.MarkdownCodec.Confluence.Compiled.RuleCount ||
		confRes.InstructionsBytes != vec.MarkdownCodec.Confluence.Compiled.InstructionsBytes {
		t.Fatalf("confluence compile mismatch: %+v", confRes)
	}
	wantConfCanon, _ := canonical.Bytes(vec.MarkdownCodec.Confluence.Compiled.Bundle, true)
	gotConfCanon, _ := canonical.Bytes(confRes.Bundle.CanonicalMap(), true)
	if string(wantConfCanon) != string(gotConfCanon) {
		t.Fatalf("confluence bundle mismatch:\ngot:  %s\nwant: %s", gotConfCanon, wantConfCanon)
	}

	yamlRes, err := ParseProtocolMarkdown(vec.MarkdownCodec.MarkdownYAML.Input.Markdown, MarkdownCompileOptions{
		Title:  vec.MarkdownCodec.MarkdownYAML.Input.Title,
		Source: vec.MarkdownCodec.MarkdownYAML.Input.Source,
	})
	if err != nil {
		t.Fatalf("ParseProtocolMarkdown(YAML): %v", err)
	}
	if yamlRes.Digest != vec.MarkdownCodec.MarkdownYAML.Compiled.Digest ||
		yamlRes.Format != vec.MarkdownCodec.MarkdownYAML.Compiled.Format ||
		yamlRes.InstructionsBytes != vec.MarkdownCodec.MarkdownYAML.Compiled.InstructionsBytes {
		t.Fatalf("YAML compile mismatch: %+v", yamlRes)
	}

	// Rendered backup page compiles cleanly back into identical bundle digest & preserves backup metadata
	renderedPage := RenderProtocolPage(rev1)
	if renderedPage.Revision != rev1.Revision || renderedPage.Digest != rev1.Digest || renderedPage.Sequence != 1 {
		t.Fatalf("unexpected renderedPage metadata: %+v", renderedPage)
	}
	roundTrip, err := ParseProtocolMarkdown(renderedPage.Markdown, MarkdownCompileOptions{
		Title: rev1.Bundle.Title,
	})
	if err != nil {
		t.Fatalf("round-trip ParseProtocolMarkdown: %v", err)
	}
	// Strip source for comparison because backup render intentionally records imported_from inside backup JSON.
	origNoSrc := rev1.Bundle.Clone()
	origNoSrc.Source = nil
	origDig, _ := origNoSrc.Digest()
	if roundTrip.Digest != origDig || roundTrip.Backup["revision"] != rev1.Revision {
		t.Fatalf("rendered round-trip digest/backup mismatch: gotDig=%s origDig=%s backup=%v", roundTrip.Digest, origDig, roundTrip.Backup)
	}
}

type hmacReceiptID struct {
	addr  string
	agent string
	key   []byte
}

func (h *hmacReceiptID) Address() string   { return h.addr }
func (h *hmacReceiptID) AgentName() string { return h.agent }
func (h *hmacReceiptID) SignProtocolReceipt(data map[string]any) (any, error) {
	b, _ := canonical.Bytes(data, true)
	mac := hmac.New(sha256.New, h.key)
	mac.Write(b)
	return hex.EncodeToString(mac.Sum(nil)), nil
}
func (h *hmacReceiptID) VerifyProtocolReceipt(data map[string]any, proof any) bool {
	s, ok := proof.(string)
	if !ok {
		return false
	}
	expected, _ := h.SignProtocolReceipt(data)
	return expected.(string) == s
}

func TestRegistryCASRollbackAntiRewindReceiptsAndRuntime(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	keyBytes := make([]byte, 32)
	_, _ = rand.Read(keyBytes)
	id := &hmacReceiptID{addr: "session-one", agent: "alice", key: keyBytes}

	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("idempotent InitKeys: %v", err)
	}

	regA, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Publishers: []string{"admin"},
		Identity:   id,
	})
	if err != nil {
		t.Fatalf("OpenRegistry A: %v", err)
	}
	regB, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Publishers: []string{"admin"},
		Identity:   id,
	})
	if err != nil {
		t.Fatalf("OpenRegistry B: %v", err)
	}

	genesis, err := regA.Current(ctx)
	if err != nil || genesis.Sequence != 0 {
		t.Fatalf("unexpected genesis: %+v err=%v", genesis, err)
	}

	// Forbidden publisher rejected
	b1 := BuiltinProtocol()
	b1.Title = "Protocol 1"
	b1.Instructions = "Rule 1"
	if _, err := regA.Publish(ctx, b1, PublishOptions{Actor: "alice", ExpectedRevision: genesis.Revision}); !buserr.HasCode(err, "protocol_forbidden") {
		t.Fatalf("expected protocol_forbidden, got %v", err)
	}

	// Concurrent CAS publish: only one wins
	b2 := BuiltinProtocol()
	b2.Title = "Protocol 2"
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = regA.Publish(ctx, b1, PublishOptions{Actor: "admin", ExpectedRevision: genesis.Revision})
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = regB.Publish(ctx, b2, PublishOptions{Actor: "admin", ExpectedRevision: genesis.Revision})
	}()
	wg.Wait()
	okCount, conflictCount := 0, 0
	for _, e := range errs {
		if e == nil {
			okCount++
		} else if buserr.HasCode(e, "protocol_conflict") || buserr.HasCode(e, "protocol_staged") {
			conflictCount++
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("expected 1 success + 1 conflict, got errs=%v", errs)
	}

	head1, err := regA.Current(ctx)
	if err != nil || head1.Sequence != 1 {
		t.Fatalf("expected seq 1: %v", err)
	}
	b3 := BuiltinProtocol()
	b3.Title = "Protocol 3"
	b3.Rules = map[string]RuleSpec{"PROGRESS": {Required: []string{"body"}}}
	head2, err := regA.Publish(ctx, b3, PublishOptions{Actor: "admin", ExpectedRevision: head1.Revision})
	if err != nil || head2.Sequence != 2 {
		t.Fatalf("publish v2: %v", err)
	}

	// Rollback to head1 creates sequence 3 with head1's digest
	back, err := regA.Rollback(ctx, head1.Revision, PublishOptions{Actor: "admin", ExpectedRevision: head2.Revision})
	if err != nil || back.Sequence != 3 || back.Digest != head1.Digest {
		t.Fatalf("rollback failed: %+v err=%v", back, err)
	}

	// Receipts preserve "delivered" over subsequent "loaded" and filter tampered entries
	if _, err := regA.Receipt(ctx, id.Address(), id.AgentName(), back.Revision, "delivered"); err != nil {
		t.Fatalf("Receipt delivered: %v", err)
	}
	if _, err := regA.Receipt(ctx, id.Address(), id.AgentName(), back.Revision, "loaded"); err != nil {
		t.Fatalf("Receipt loaded: %v", err)
	}
	receipts, err := regA.Receipts(ctx)
	if err != nil || len(receipts) != 1 || receipts[0].Data.Status != "delivered" {
		t.Fatalf("expected delivered receipt preserved, got %+v err=%v", receipts, err)
	}

	// Deleting version file triggers anti-rewind error
	v3Path := filepath.Join(root, "protocol-registry", "versions", "000000000003.json")
	if err := os.Remove(v3Path); err != nil {
		t.Fatalf("remove v3 file: %v", err)
	}
	if _, err := regB.Current(ctx); !buserr.HasCode(err, "protocol_rewind") {
		t.Fatalf("expected protocol_rewind after deleting anchored version, got %v", err)
	}
}

func TestFileProtocolStoreConcurrencyAndLimits(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	sA := NewFileProtocolStore(dir, false)
	sB := NewFileProtocolStore(dir, false)

	// Invalid key rejected
	if _, err := sA.Read(ctx, "versions.1"); !buserr.HasCode(err, "protocol_invalid") {
		t.Fatalf("expected protocol_invalid, got %v", err)
	}
	// Too large record rejected
	big := map[string]any{"pad": strings.Repeat("x", ProtocolRecordLimit)}
	if _, err := sA.Create(ctx, "versions."+SeqStr(9), big); !buserr.HasCode(err, "protocol_too_large") {
		t.Fatalf("expected protocol_too_large, got %v", err)
	}

	// Concurrent creates: exactly 1 writer wins
	const n = 8
	var wg sync.WaitGroup
	wins := make([]bool, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		i := i
		go func() {
			defer wg.Done()
			st := sA
			if i%2 == 1 {
				st = sB
			}
			ok, err := st.Create(ctx, "versions."+SeqStr(2), map[string]any{"writer": i})
			if err != nil {
				t.Errorf("concurrent create error: %v", err)
			}
			wins[i] = ok
		}()
	}
	wg.Wait()
	count := 0
	for _, w := range wins {
		if w {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 create win, got %d", count)
	}
}

func TestProtocolRuntimeLifecycleAndEnforcement(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	_, _ = InitKeys(root, nil)
	regAdmin, _ := OpenRegistry(RegistryOptions{Root: root, Publishers: []string{"admin"}})
	gen, _ := regAdmin.Current(ctx)

	rtReader := OpenRuntime(regAdmin, "reader-sess-1")
	if _, err := rtReader.Reload(ctx); err != nil {
		t.Fatalf("initial reload: %v", err)
	}

	// Admin publishes strict rule requiring PROGRESS body
	strictB := BuiltinProtocol()
	strictB.Title = "Strict Rules"
	strictB.Rules = map[string]RuleSpec{
		"PROGRESS": {Required: []string{"body"}},
	}
	v1, err := regAdmin.Publish(ctx, strictB, PublishOptions{Actor: "admin", ExpectedRevision: gen.Revision})
	if err != nil {
		t.Fatalf("Publish v1: %v", err)
	}

	env, _ := envelope.CreateEnvelope(envelope.CreateInput{
		From:    "reader",
		To:      "coord",
		Marker:  "PROGRESS",
		Subject: "status",
		Body:    "",
	})

	// Before reload -> protocol_context_required
	if _, err := rtReader.Prepare(ctx, env); !buserr.HasCode(err, "protocol_context_required") {
		t.Fatalf("expected protocol_context_required before reload, got %v", err)
	}

	// Reload aligns session
	if _, err := rtReader.Reload(ctx); err != nil {
		t.Fatalf("reload v1: %v", err)
	}
	// Missing required body -> protocol_rule
	if _, err := rtReader.Prepare(ctx, env); !buserr.HasCode(err, "protocol_rule") {
		t.Fatalf("expected protocol_rule on empty body, got %v", err)
	}

	goodEnv, _ := env.WithChanges(func(e *envelope.Envelope) { e.Body = "done step" })
	prepared, err := rtReader.Prepare(ctx, goodEnv)
	if err != nil {
		t.Fatalf("Prepare failed: %v", err)
	}
	if prepared.Protocol == nil || prepared.Protocol.Revision != v1.Revision {
		t.Fatalf("expected stamped protocol revision %s, got %+v", v1.Revision, prepared.Protocol)
	}
	if _, err := rtReader.Accept(ctx, prepared); err != nil {
		t.Fatalf("Accept failed: %v", err)
	}
	if _, err := rtReader.Admit(ctx, prepared); err != nil {
		t.Fatalf("Admit failed: %v", err)
	}

	staleEnv, _ := prepared.WithChanges(func(e *envelope.Envelope) {
		e.Protocol.Revision = gen.Revision
	})
	if _, err := rtReader.Admit(ctx, staleEnv); !buserr.HasCode(err, "protocol_stale") {
		t.Fatalf("expected protocol_stale, got %v", err)
	}
	if _, err := rtReader.Accept(ctx, staleEnv); !buserr.HasCode(err, "protocol_revision") {
		t.Fatalf("expected protocol_revision on mismatched metadata, got %v", err)
	}
}

func TestRuntimeWatch(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	root := t.TempDir()
	_, _ = InitKeys(root, nil)
	reg, _ := OpenRegistry(RegistryOptions{Root: root, Publishers: []string{"admin"}})
	rt := OpenRuntime(reg)

	var seen []int
	var mu sync.Mutex
	stop, err := rt.Watch(ctx, func(rec *ActivationRecord) {
		mu.Lock()
		seen = append(seen, rec.Sequence)
		mu.Unlock()
	}, WatchOptions{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	defer stop()

	cur, _ := reg.Current(ctx)
	b := BuiltinProtocol()
	b.Title = "Watched"
	if _, err := reg.Publish(ctx, b, PublishOptions{Actor: "admin", ExpectedRevision: cur.Revision}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := reflect.DeepEqual(seen, []int{0, 1})
		mu.Unlock()
		if done {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	mu.Lock()
	t.Fatalf("watch did not observe [0 1], saw %v (ed25519 pub len=%d)", seen, ed25519.PublicKeySize)
}

func TestConfluenceURLErrors(t *testing.T) {
	for _, tc := range []struct {
		url    string
		pageID string
		code   string
	}{
		{"", "", "usage"},
		{"http://wiki.example.test/wiki/spaces/BP/pages/1/X", "", "usage"},
		{"https://" + "someone" + ":" + "secret@wiki.example.test/wiki/spaces/BP/pages/1/X", "", "usage"},
		{"https://wiki.example.test/wiki/x/AYDwAQ", "", "usage"},
		{"https://wiki.example.test/wiki/spaces/BP/pages/42/X", "999", "usage"},
	} {
		if _, err := ParseConfluenceURL(tc.url, tc.pageID); !buserr.HasCode(err, tc.code) {
			t.Fatalf("expected %s for url=%q pageID=%q, got %v", tc.code, tc.url, tc.pageID, err)
		}
	}
	if !strings.Contains(fmt.Sprint(SupportedCapabilities), "message-rules-v1") {
		t.Fatal("missing message-rules-v1")
	}
}

func TestWireCodecValidationAndCanonicalSerialization(t *testing.T) {
	if !slices.Contains(SupportedCapabilities, CapWireProtobufV2) {
		t.Fatalf("SupportedCapabilities must include %q: %v", CapWireProtobufV2, SupportedCapabilities)
	}

	// BuiltinProtocol must stay bit-for-bit compatible with v1.4.0 golden baseline and omit wire_codec.
	builtin := BuiltinProtocol()
	if slices.Contains(builtin.Capabilities, CapWireProtobufV2) {
		t.Fatalf("BuiltinProtocol must keep v1.4.0 baseline capabilities, got %v", builtin.Capabilities)
	}
	if _, hasKey := builtin.CanonicalMap()["wire_codec"]; hasKey {
		t.Fatal("BuiltinProtocol CanonicalMap must omit empty wire_codec")
	}
	rawJSON, err := json.Marshal(builtin)
	if err != nil {
		t.Fatalf("json.Marshal(builtin): %v", err)
	}
	if strings.Contains(string(rawJSON), "wire_codec") {
		t.Fatalf("BuiltinProtocol JSON must omit empty wire_codec, got %s", rawJSON)
	}

	// Empty wire_codec in raw map validates cleanly and preserves exact builtin digest.
	withEmpty := builtin.CanonicalMap()
	withEmpty["wire_codec"] = ""
	parsedEmpty, err := ValidateBundle(withEmpty)
	if err != nil {
		t.Fatalf("ValidateBundle empty wire_codec: %v", err)
	}
	if parsedEmpty.WireCodec != "" {
		t.Fatalf("expected empty WireCodec, got %q", parsedEmpty.WireCodec)
	}
	digBuiltin, _ := builtin.Digest()
	digEmpty, _ := parsedEmpty.Digest()
	if digEmpty != digBuiltin {
		t.Fatalf("empty wire_codec changed digest: got %s want %s", digEmpty, digBuiltin)
	}

	// protobuf-v2 without wire-protobuf-v2 capability is rejected.
	noCap := BuiltinProtocol()
	noCap.WireCodec = WireCodecProtobufV2
	if _, err := ValidateBundle(noCap); !buserr.HasCode(err, "invalid_protocol") {
		t.Fatalf("expected invalid_protocol when protobuf-v2 lacks capability, got %v", err)
	}

	// protobuf-v2 with wire-protobuf-v2 capability validates cleanly, clones, and serializes wire_codec.
	withCap := BuiltinProtocol()
	withCap.Capabilities = append(withCap.Capabilities, CapWireProtobufV2)
	withCap.WireCodec = WireCodecProtobufV2
	validated, err := ValidateBundle(withCap)
	if err != nil {
		t.Fatalf("ValidateBundle(protobuf-v2 with cap): %v", err)
	}
	if validated.WireCodec != WireCodecProtobufV2 {
		t.Fatalf("expected WireCodec=%q, got %q", WireCodecProtobufV2, validated.WireCodec)
	}
	if err := CheckCapabilities(validated); err != nil {
		t.Fatalf("CheckCapabilities(protobuf-v2): %v", err)
	}
	cloned := validated.Clone()
	if cloned.WireCodec != WireCodecProtobufV2 {
		t.Fatalf("Clone() dropped WireCodec: %+v", cloned)
	}
	if got := validated.CanonicalMap()["wire_codec"]; got != WireCodecProtobufV2 {
		t.Fatalf("CanonicalMap wire_codec mismatch: %v", got)
	}
	v2JSON, err := json.Marshal(validated)
	if err != nil {
		t.Fatalf("json.Marshal(validated): %v", err)
	}
	if !strings.Contains(string(v2JSON), `"wire_codec":"protobuf-v2"`) {
		t.Fatalf("expected wire_codec in JSON, got %s", v2JSON)
	}

	// json-v1 and auto validate cleanly without requiring wire-protobuf-v2 capability.
	for _, allowed := range []string{WireCodecJSONV1, WireCodecAuto} {
		b := BuiltinProtocol()
		b.WireCodec = allowed
		res, err := ValidateBundle(b)
		if err != nil || res.WireCodec != allowed {
			t.Fatalf("ValidateBundle(%q) failed: res=%+v err=%v", allowed, res, err)
		}
	}

	// Invalid values (unknown strings or non-strings) are rejected.
	for _, bad := range []any{"msgpack", "protobuf-v1", "v2", "PROTOBUF-V2", 123, true} {
		m := BuiltinProtocol().CanonicalMap()
		m["wire_codec"] = bad
		if _, err := ValidateBundle(m); !buserr.HasCode(err, "invalid_protocol") {
			t.Fatalf("expected invalid_protocol for wire_codec=%#v, got %v", bad, err)
		}
	}
}

func TestSwitchWireCodecAndRuntimeActiveWireCodec(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	if _, err := InitKeys(root, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}

	var barrierTransitions []string
	reg, err := OpenRegistry(RegistryOptions{
		Root:       root,
		Publishers: []string{"admin"},
		BeforeActivate: func(ctx context.Context, prev, next *ActivationRecord, staged map[string]any) error {
			if staged == nil || staged["signature"] == "" {
				return fmt.Errorf("missing signature on staged row")
			}
			barrierTransitions = append(barrierTransitions, fmt.Sprintf("%d:%s", next.Sequence, next.Bundle.WireCodec))
			return nil
		},
	})
	if err != nil {
		t.Fatalf("OpenRegistry: %v", err)
	}
	rt := OpenRuntime(reg, "sess-wire")

	// Genesis has no wire_codec override.
	if got := rt.ActiveWireCodec(ctx); got != "" {
		t.Fatalf("expected empty ActiveWireCodec at genesis, got %q", got)
	}
	genesis, err := reg.Current(ctx)
	if err != nil {
		t.Fatalf("Current: %v", err)
	}

	// Invalid codec & unauthorized publisher rejected.
	if _, err := reg.SwitchWireCodec(ctx, "bogus", false, PublishOptions{Actor: "admin"}); !buserr.HasCode(err, "invalid_protocol") {
		t.Fatalf("expected invalid_protocol for bogus codec, got %v", err)
	}
	if _, err := reg.SwitchWireCodec(ctx, "", false, PublishOptions{Actor: "admin"}); !buserr.HasCode(err, "invalid_protocol") {
		t.Fatalf("expected invalid_protocol for empty codec without clear, got %v", err)
	}
	if _, err := reg.SwitchWireCodec(ctx, WireCodecProtobufV2, false, PublishOptions{Actor: "intruder"}); !buserr.HasCode(err, "protocol_forbidden") {
		t.Fatalf("expected protocol_forbidden for unauthorized actor, got %v", err)
	}

	// Switch to protobuf-v2 publishes signed activation with wire-protobuf-v2 capability.
	v1, err := reg.SwitchWireCodec(ctx, WireCodecProtobufV2, false, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("SwitchWireCodec(protobuf-v2): %v", err)
	}
	if v1.Sequence != 1 || v1.Bundle.WireCodec != WireCodecProtobufV2 {
		t.Fatalf("unexpected v1 activation: seq=%d codec=%q", v1.Sequence, v1.Bundle.WireCodec)
	}
	if !slices.Contains(v1.Bundle.Capabilities, CapWireProtobufV2) {
		t.Fatalf("expected %q capability on v1, got %v", CapWireProtobufV2, v1.Bundle.Capabilities)
	}
	if got := rt.ActiveWireCodec(ctx); got != WireCodecProtobufV2 {
		t.Fatalf("expected ActiveWireCodec=%q, got %q", WireCodecProtobufV2, got)
	}

	// Stale ExpectedRevision triggers protocol_conflict.
	if _, err := reg.SwitchWireCodec(ctx, WireCodecJSONV1, false, PublishOptions{
		Actor:            "admin",
		ExpectedRevision: genesis.Revision,
	}); !buserr.HasCode(err, "protocol_conflict") {
		t.Fatalf("expected protocol_conflict on stale ExpectedRevision, got %v", err)
	}

	// Switch to json-v1 updates codec and removes wire-protobuf-v2 gate.
	v2, err := reg.SwitchWireCodec(ctx, WireCodecJSONV1, false, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("SwitchWireCodec(json-v1): %v", err)
	}
	if v2.Sequence != 2 || v2.Bundle.WireCodec != WireCodecJSONV1 {
		t.Fatalf("unexpected v2 activation: seq=%d codec=%q", v2.Sequence, v2.Bundle.WireCodec)
	}
	if slices.Contains(v2.Bundle.Capabilities, CapWireProtobufV2) {
		t.Fatalf("expected %q removed when switching to json-v1, got %v", CapWireProtobufV2, v2.Bundle.Capabilities)
	}
	if got := rt.ActiveWireCodec(ctx); got != WireCodecJSONV1 {
		t.Fatalf("expected ActiveWireCodec=%q, got %q", WireCodecJSONV1, got)
	}

	// Rollback to v1 restores protobuf-v2 on Runtime.ActiveWireCodec.
	v3, err := reg.Rollback(ctx, v1.Revision, PublishOptions{Actor: "admin", ExpectedRevision: v2.Revision})
	if err != nil {
		t.Fatalf("Rollback to v1: %v", err)
	}
	if v3.Sequence != 3 || rt.ActiveWireCodec(ctx) != WireCodecProtobufV2 {
		t.Fatalf("expected ActiveWireCodec=%q after rollback, got %q", WireCodecProtobufV2, rt.ActiveWireCodec(ctx))
	}

	// clear=true clears wire_codec and omits wire_codec from canonical serialization.
	v4, err := reg.SwitchWireCodec(ctx, "", true, PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("SwitchWireCodec(clear=true): %v", err)
	}
	if v4.Sequence != 4 || v4.Bundle.WireCodec != "" {
		t.Fatalf("expected cleared WireCodec on v4, got seq=%d codec=%q", v4.Sequence, v4.Bundle.WireCodec)
	}
	if slices.Contains(v4.Bundle.Capabilities, CapWireProtobufV2) {
		t.Fatalf("expected %q removed on clear=true, got %v", CapWireProtobufV2, v4.Bundle.Capabilities)
	}
	if _, hasKey := v4.Bundle.CanonicalMap()["wire_codec"]; hasKey {
		t.Fatal("cleared bundle CanonicalMap must omit wire_codec")
	}
	if got := rt.ActiveWireCodec(ctx); got != "" {
		t.Fatalf("expected empty ActiveWireCodec after clear, got %q", got)
	}

	wantTransitions := []string{"1:protobuf-v2", "2:json-v1", "3:protobuf-v2", "4:"}
	if !reflect.DeepEqual(barrierTransitions, wantTransitions) {
		t.Fatalf("BeforeActivate barrier transitions mismatch:\ngot:  %v\nwant: %v", barrierTransitions, wantTransitions)
	}

	// Nil runtime safety.
	var nilRT *Runtime
	if got := nilRT.ActiveWireCodec(ctx); got != "" {
		t.Fatalf("expected empty ActiveWireCodec for nil runtime, got %q", got)
	}
}
