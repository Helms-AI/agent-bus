package enroll

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/state"
)

func TestCredentialStoresSecurityAndMockKeychain(t *testing.T) {
	// EnvStore read-only contract
	es := &EnvStore{
		Env: map[string]string{"MY_VAR": "val-one"},
		Map: map[string]string{"chat/token": "MY_VAR"},
	}
	v, ok, err := es.Get("chat/token")
	if err != nil || !ok || v != "val-one" {
		t.Fatalf("EnvStore.Get: v=%q ok=%v err=%v", v, ok, err)
	}
	if err := es.Set("chat/token", "x"); !buserr.HasCode(err, "store_readonly") {
		t.Fatalf("expected store_readonly on EnvStore.Set, got %v", err)
	}

	// FileStore inside git worktree is refused
	home := t.TempDir()
	repo := filepath.Join(home, "work")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewFileStore(filepath.Join(repo, "creds"), home); !buserr.HasCode(err, "store_in_repo") {
		t.Fatalf("expected store_in_repo, got %v", err)
	}

	// FileStore stores atomic 0600 file in 0700 dir
	credDir := filepath.Join(t.TempDir(), "creds")
	fs, err := NewFileStore(credDir, home)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	if err := fs.Set("bus/api_key", "mock-credential-payload"); err != nil {
		t.Fatalf("FileStore.Set: %v", err)
	}
	got, ok, err := fs.Get("bus/api_key")
	if err != nil || !ok || got != "mock-credential-payload" {
		t.Fatalf("FileStore.Get: got=%q ok=%v err=%v", got, ok, err)
	}
	if runtime.GOOS != "windows" {
		st, _ := os.Stat(filepath.Join(credDir, "bus", "api_key"))
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("expected 0600 file perms, got %o", st.Mode().Perm())
		}
	}

	// KeychainStore handles multiline values via b64: marker without passing secret in args
	items := map[string]string{}
	kc := NewKeychainStore("tester", func(args []string, stdin string) CommandResult {
		if len(args) > 0 && args[0] == "help" {
			return CommandResult{Status: 0}
		}
		if len(args) > 0 && args[0] == "-i" {
			// Verify stdin add-generic-password -U -a ... -s ... -X <hex>
			fields := strings.Fields(stdin)
			svc := ""
			hexVal := ""
			for i := 0; i+1 < len(fields); i++ {
				if fields[i] == "-s" {
					svc = fields[i+1]
				}
				if fields[i] == "-X" {
					hexVal = fields[i+1]
				}
			}
			raw, _ := hex.DecodeString(hexVal)
			items[svc] = string(raw)
			return CommandResult{Status: 0}
		}
		if len(args) >= 6 && args[0] == "find-generic-password" {
			val, exists := items[args[4]]
			if !exists {
				return CommandResult{Status: 44}
			}
			return CommandResult{Status: 0, Stdout: val + "\n"}
		}
		return CommandResult{Status: 0}
	})
	multiline := "line-one\nline-two\n"
	if err := kc.Set("enroll-key/alpha", multiline); err != nil {
		t.Fatalf("Keychain.Set: %v", err)
	}
	if !strings.HasPrefix(items["agent-bus/enroll-key/alpha"], B64Marker) {
		t.Fatalf("expected b64 marker in keychain payload, got %q", items["agent-bus/enroll-key/alpha"])
	}
	back, ok, err := kc.Get("enroll-key/alpha")
	if err != nil || !ok || back != multiline {
		t.Fatalf("Keychain.Get roundtrip failed: back=%q ok=%v err=%v", back, ok, err)
	}
}

func TestBlobCodecAndSmartQuotes(t *testing.T) {
	kp, _ := crypto.GenerateX25519KeyPair()
	pubHex := hex.EncodeToString(kp.PublicKey)
	words, err := crypto.FingerprintWords(crypto.FingerprintHash(kp.PublicKey))
	if err != nil {
		t.Fatal(err)
	}
	line, err := EncodeBlob("request", RequestBlob{
		ID:          "req-1",
		Agent:       "agent-beta",
		PublicKey:   pubHex,
		Fingerprint: words,
		To:          "owner",
		Adapters:    []string{"bus"},
		At:          "2026-06-01T12:00:00.000Z",
	})
	if err != nil {
		t.Fatalf("EncodeBlob: %v", err)
	}
	pasted := "```\n> \u201c" + strings.ReplaceAll(line, `"`, "\u201d") + "\n```"
	dec, err := DecodeRequest(pasted)
	if err != nil {
		t.Fatalf("DecodeRequest with fences/smart-quotes: %v", err)
	}
	if dec.Agent != "agent-beta" || dec.PublicKey != pubHex {
		t.Fatalf("unexpected decoded request: %+v", dec)
	}
	if _, err := DecodeGrant(line); !buserr.HasCode(err, "blob_wrong_kind") {
		t.Fatalf("expected blob_wrong_kind, got %v", err)
	}
	if _, err := DecodeRequest(line + "\n" + line); !buserr.HasCode(err, "blob_ambiguous") {
		t.Fatalf("expected blob_ambiguous, got %v", err)
	}
}

type fakeEnrollAdapter struct {
	*adapters.FakeAdapter
	issueCred string
}

func (f *fakeEnrollAdapter) CredentialSpec() []adapters.CredentialSpec {
	return []adapters.CredentialSpec{
		{Name: "API_TOKEN", Kind: "token", Env: "TEST_API_TOKEN", Required: true, Scope: "shared", Description: "Test bearer token"},
	}
}

func (f *fakeEnrollAdapter) Issue(_ string, _ string, lookup func(string) string) (*adapters.IssueResult, error) {
	v := ""
	if lookup != nil {
		v = lookup("API_TOKEN")
	}
	if v == "" {
		v = f.issueCred
	}
	return &adapters.IssueResult{
		Credentials: map[string]string{"API_TOKEN": v},
		Config:      map[string]any{"channel": "#test-bus"},
	}, nil
}

func (f *fakeEnrollAdapter) OnEnroll(_ string, cfg map[string]any) (map[string]any, error) {
	return map[string]any{"channel": cfg["channel"]}, nil
}

func (f *fakeEnrollAdapter) Revoke(agent string) (*adapters.RevokeGuidance, error) {
	return &adapters.RevokeGuidance{
		Rotate: []string{"TEST_API_TOKEN"},
		Notes:  []string{"revoke " + agent},
	}, nil
}

func newTestEnrollerPair(t *testing.T, nowFn func() time.Time) (*Enroller, *Enroller, CredentialStore, CredentialStore, string, string) {
	t.Helper()
	hub := adapters.NewFakeHub()

	appStore, err := NewFileStore(filepath.Join(t.TempDir(), "creds-app"), "")
	if err != nil {
		t.Fatal(err)
	}
	if err := appStore.Set("chat/API_TOKEN", "test-issued-secret-value"); err != nil {
		t.Fatal(err)
	}
	reqStore, err := NewFileStore(filepath.Join(t.TempDir(), "creds-req"), "")
	if err != nil {
		t.Fatal(err)
	}

	appRegPath := filepath.Join(t.TempDir(), "app-registry.json")
	reqRegPath := filepath.Join(t.TempDir(), "req-registry.json")
	reqCfgPath := filepath.Join(t.TempDir(), "req-config.json")

	appState := state.NewFileState(filepath.Join(t.TempDir(), "app-state"))
	reqState := state.NewFileState(filepath.Join(t.TempDir(), "req-state"))

	appAd := &fakeEnrollAdapter{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "chat", Agent: "owner", Hub: hub})}
	reqAd := &fakeEnrollAdapter{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: "chat", Agent: "agent-new", Hub: hub})}

	appRouter := router.New(router.Options{
		Self:     "owner",
		Adapters: map[string]adapters.Adapter{"chat": appAd},
		Routes:   []string{"chat"},
		State:    appState,
		Events:   events.NewBus(),
		Now:      nowFn,
		RawConfig: map[string]any{
			"registry": map[string]any{
				"approvers": []string{"owner"},
				"agents": map[string]any{
					"owner": map[string]any{"may_send": "*", "kind": "person"},
				},
			},
			"adapters": map[string]any{"chat": map[string]any{"type": "fake"}},
		},
	})
	reqRouter := router.New(router.Options{
		Self:     "agent-new",
		Adapters: map[string]adapters.Adapter{"chat": reqAd},
		Routes:   []string{"chat"},
		State:    reqState,
		Events:   events.NewBus(),
		Now:      nowFn,
		RawConfig: map[string]any{
			"registry": map[string]any{
				"approvers": []string{"owner"},
				"agents": map[string]any{
					"owner": map[string]any{"may_send": "*", "kind": "person"},
				},
			},
			"adapters": map[string]any{"chat": map[string]any{"type": "fake"}},
		},
	})

	appEn, err := New(Options{
		Router:       appRouter,
		Store:        appStore,
		StateDir:     appState.Root(),
		RegistryPath: appRegPath,
		Now:          nowFn,
		AdapterFactory: func(name, _, agent string) (adapters.Adapter, error) {
			return &fakeEnrollAdapter{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: name, Agent: agent, Hub: hub})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	pubInfo, err := appEn.ApproverPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	pubHex := pubInfo["public_key"].(string)

	reqEn, err := New(Options{
		Router:         reqRouter,
		Store:          reqStore,
		StateDir:       reqState.Root(),
		RegistryPath:   reqRegPath,
		UserConfigPath: reqCfgPath,
		ApproverKeys:   map[string][]string{"owner": {pubHex}},
		Now:            nowFn,
		AdapterFactory: func(name, _, agent string) (adapters.Adapter, error) {
			return &fakeEnrollAdapter{FakeAdapter: adapters.NewFakeAdapter(adapters.FakeOptions{Name: name, Agent: agent, Hub: hub})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return appEn, reqEn, appStore, reqStore, reqCfgPath, reqRegPath
}

func TestEndToEndEnrollmentOverBusAndReplayProtection(t *testing.T) {
	secrets.ForgetSecrets()
	defer secrets.ForgetSecrets()

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	appEn, reqEn, _, reqStore, reqCfgPath, reqRegPath := newTestEnrollerPair(t, nowFn)

	ctx := context.Background()
	reqRes, err := reqEn.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}})
	if err != nil {
		t.Fatalf("Request: %v", err)
	}
	words := reqRes["words"].(string)

	openReqs, err := appEn.Requests(ctx)
	if err != nil || len(openReqs) != 1 || openReqs[0].Words != words {
		t.Fatalf("Requests: %v %+v", err, openReqs)
	}

	apRes, err := appEn.Approve(ctx, words, ApproveOptions{Role: "worker", Ticket: "PROJ-42", Blob: true})
	if err != nil {
		t.Fatalf("Approve: %v", err)
	}
	grantBlob := apRes["blob"].(string)

	accRes, err := reqEn.Accept(ctx, AcceptOptions{})
	if err != nil || accRes == nil {
		t.Fatalf("Accept over bus: err=%v res=%+v", err, accRes)
	}

	// Verify credential landed cleanly inside requester's store
	val, ok, err := reqStore.Get("chat/API_TOKEN")
	if err != nil || !ok || val != "test-issued-secret-value" {
		t.Fatalf("expected stored secret on requester, got %q ok=%v err=%v", val, ok, err)
	}

	// Verify private request key was deleted after Accept completed
	if _, hasPriv, _ := reqStore.Get("enroll-key/agent-new"); hasPriv {
		t.Fatal("expected temporary enroll private key to be removed")
	}

	// Verify requester written user config & registry entry
	cfgRaw, err := os.ReadFile(reqCfgPath)
	if err != nil {
		t.Fatalf("read written user config: %v", err)
	}
	var cfgJSON map[string]any
	_ = json.Unmarshal(cfgRaw, &cfgJSON)
	if cfgJSON["agent"] != "agent-new" {
		t.Fatalf("expected agent-new in user config, got %+v", cfgJSON)
	}
	regRaw, _ := os.ReadFile(reqRegPath)
	var regJSON map[string]any
	_ = json.Unmarshal(regRaw, &regJSON)
	agents := regJSON["agents"].(map[string]any)
	if agents["agent-new"] == nil {
		t.Fatalf("expected agent-new in requester registry: %+v", regJSON)
	}

	// Replay attempt via pasted grant blob must be rejected with grant_replayed
	if _, err := reqEn.Accept(ctx, AcceptOptions{Blob: &grantBlob}); !buserr.HasCode(err, "grant_replayed") {
		t.Fatalf("expected grant_replayed, got %v", err)
	}

	// Approver can revoke
	revRes, err := appEn.Revoke("agent-new")
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	revAds := revRes["adapters"].(map[string]any)
	if revAds["chat"] == nil {
		t.Fatalf("expected chat rotation guidance in revoke: %+v", revRes)
	}
}

func TestStandingAutoApproveQuotasKillSwitchAndHold(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time { return now }
	appEn, reqEn, _, _, _, _ := newTestEnrollerPair(t, nowFn)

	reg := appEn.router.RawConfig["registry"].(map[string]any)
	reg["auto_approve"] = []any{
		map[string]any{
			"agent":          "agent-*",
			"identity":       map[string]any{"source": "jira", "id": "user-123"},
			"adapters":       []any{"chat"},
			"role":           "worker",
			"ticket_pattern": `^PROJ-\d+$`,
			"max_per_day":    1,
			"expires":        "2026-12-31",
		},
	}

	ctx := context.Background()
	postFalse := false
	reqOut, err := reqEn.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &postFalse})
	if err != nil {
		t.Fatalf("Request(post=false): %v", err)
	}
	reqBlob := reqOut["blob"].(string)

	// Wrong ticket -> where_not_allowed
	_, err = appEn.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqBlob,
		Identity: &AuthIdentity{Source: "jira", ID: "user-123"},
		Where:    "GENERAL",
	})
	if !buserr.HasCode(err, "where_not_allowed") {
		t.Fatalf("expected where_not_allowed, got %v", err)
	}

	// Valid ticket approves & sets outstanding hold
	res, err := appEn.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqBlob,
		Identity: &AuthIdentity{Source: "jira", ID: "user-123"},
		Where:    "PROJ-7",
	})
	if err != nil {
		t.Fatalf("AutoApprove valid: %v", err)
	}
	if res["blob"] == "" {
		t.Fatal("expected grant blob from AutoApprove")
	}

	// New request while first grant is still held -> competing_key
	reqOut2, err := reqEn.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &postFalse, Replace: true})
	if err != nil {
		t.Fatalf("Request #2: %v", err)
	}
	if _, err := appEn.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqOut2["blob"].(string),
		Identity: &AuthIdentity{Source: "jira", ID: "user-123"},
		Where:    "PROJ-8",
	}); !buserr.HasCode(err, "competing_key") {
		t.Fatalf("expected competing_key, got %v", err)
	}

	// Release hold -> next auto-approve hits max_per_day=1 rate_limited
	rel, err := appEn.AutoRelease("agent-new")
	if err != nil || rel["released"] == nil {
		t.Fatalf("AutoRelease: %v %+v", err, rel)
	}
	if _, err := appEn.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqOut2["blob"].(string),
		Identity: &AuthIdentity{Source: "jira", ID: "user-123"},
		Where:    "PROJ-8",
	}); !buserr.HasCode(err, "rate_limited") {
		t.Fatalf("expected rate_limited after hold release, got %v", err)
	}

	// Kill switch blocks auto approval even for matching requests
	if _, err := appEn.SetAutoPaused(true); err != nil {
		t.Fatalf("SetAutoPaused(true): %v", err)
	}
	if _, err := appEn.AutoApprove(ctx, AutoApproveOptions{
		Request:  reqOut2["blob"].(string),
		Identity: &AuthIdentity{Source: "jira", ID: "user-123"},
		Where:    "PROJ-8",
	}); !buserr.HasCode(err, "auto_disabled") {
		t.Fatalf("expected auto_disabled when paused, got %v", err)
	}
}

func TestEnrollmentInspectionAndStatusExposeOnlyReviewMetadata(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	approver, requester, _, requesterStore, _, _ := newTestEnrollerPair(t, func() time.Time { return now })
	ctx := context.Background()

	if initial := requester.Status(); initial["pending"] != nil || initial["approvers"] != 1 || initial["store"] != requesterStore.Describe() {
		t.Fatalf("unexpected initial status: %+v", initial)
	}
	post := false
	request, err := requester.Request(ctx, RequestOptions{To: "owner", Adapters: []string{"chat"}, Post: &post})
	if err != nil {
		t.Fatal(err)
	}
	blob, ok := request["blob"].(string)
	if !ok || blob == "" {
		t.Fatal("offline request did not return a review blob")
	}
	status := requester.Status()
	pending, ok := status["pending"].(map[string]any)
	if !ok || len(pending) != 3 || pending["to"] != "owner" || pending["fingerprint"] != request["words"] || pending["expires_at"] == "" {
		t.Fatalf("pending status did not match request metadata: %+v", status)
	}

	review, err := approver.InspectRequest(blob)
	if err != nil {
		t.Fatal(err)
	}
	names, ok := review["adapters"].([]string)
	if len(review) != 4 || review["agent"] != "agent-new" || review["words"] != request["words"] ||
		!ok || len(names) != 1 || names[0] != "chat" || review["requested_at"] != "2026-06-01T12:00:00.000Z" {
		t.Fatalf("unexpected request review metadata: %+v", review)
	}
	if _, err := requester.InspectRequest(blob); !buserr.HasCode(err, "not_approver") {
		t.Fatalf("requester inspection returned %v", err)
	}
	if _, err := approver.InspectRequest("malformed request"); !buserr.HasCode(err, "blob_none") {
		t.Fatalf("malformed inspection returned %v", err)
	}
	now = now.Add(time.Hour + time.Second)
	if _, err := approver.InspectRequest(blob); !buserr.HasCode(err, "request_expired") {
		t.Fatalf("expired request inspection returned %v", err)
	}
}

func TestEnrollmentCredentialEnvHonorsExistingEnvironmentAndMissingCredentials(t *testing.T) {
	secrets.ForgetSecrets()
	t.Cleanup(secrets.ForgetSecrets)
	approver, requester, _, _, _, _ := newTestEnrollerPair(t, time.Now)
	approver.env = map[string]string{}
	requester.env = map[string]string{}

	credentials, err := requester.CredentialEnv()
	if err != nil || len(credentials) != 0 {
		t.Fatalf("unenrolled requester should have no credential values: %v", err)
	}
	credentials, err = approver.CredentialEnv()
	if err != nil || len(credentials) != 1 || credentials["TEST_API_TOKEN"] != "test-issued-secret-value" {
		t.Fatalf("stored credential was not loaded into its declared environment key: %v", err)
	}
	approver.env["TEST_API_TOKEN"] = "override"
	credentials, err = approver.CredentialEnv()
	if err != nil || len(credentials) != 0 {
		t.Fatalf("existing environment should take precedence over stored credentials: %v", err)
	}
}
