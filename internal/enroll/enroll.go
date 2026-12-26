package enroll

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/state"
)

const (
	RequestTTLS       = 3600
	SkewWindow        = 5 * time.Minute
	MaxCredBytes      = 8192
	noticeKindGrant   = "grant_posted"
)

var (
	credNameRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	envNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	entryKeys  = []string{"may_send", "may_join", "hours", "addresses", "identities"}
)

// MintableAdapter is optionally implemented by adapters supporting per-agent credential minting.
type MintableAdapter interface {
	Mint(agent, role string, credLookup func(name string) string) (*adapters.IssueResult, error)
}

// AdapterFactory instantiates an adapter on the requester machine before local config exists.
type AdapterFactory func(name, adapterType, agent string) (adapters.Adapter, error)

// EnrollGrant captures the signed header fields of an enrollment grant,
// including optional IssuedBy provenance for redemption-time authority checks.
type EnrollGrant struct {
	V           int          `json:"v"`
	GrantID     string       `json:"grant_id"`
	RequestID   string       `json:"request_id"`
	Agent       string       `json:"agent"`
	Approver    string       `json:"approver"`
	ApproverKey string       `json:"approver_key"`
	Fingerprint string       `json:"fingerprint"`
	IssuedAt    string       `json:"issued_at"`
	ExpiresAt   string       `json:"expires_at"`
	Adapters    []string     `json:"adapters"`
	IssuedBy    *IssuerProof `json:"issued_by,omitempty"`
}

// Options configures an Enroller instance.
type Options struct {
	Router         *router.Router
	Store          CredentialStore
	StateDir       string
	RegistryPath   string
	UserConfigPath string
	Env            map[string]string
	ProjectFiles   []string
	Now            func() time.Time
	NewID          func() string
	GenerateKeys   func() (*crypto.X25519KeyPair, error)
	Ephemeral      func() (*crypto.X25519KeyPair, error)
	AdapterFactory AdapterFactory
	ApproverKeys   map[string][]string
	SpendStore     SpendStore
	IssuerCheck    IssuerAuthorityCheck
}

// LastNoticeInfo records metadata from a short out-of-band `grant_posted` notice.
type LastNoticeInfo struct {
	Approver  string  `json:"approver"`
	Where     *string `json:"where"`
	ExpiresAt *string `json:"expires_at"`
}

// Enroller coordinates zero-trust public-key enrollment over any Channel Adapter or pasted blob.
type Enroller struct {
	mu             sync.Mutex
	router         *router.Router
	store          CredentialStore
	registryPath   string
	userConfigPath string
	env            map[string]string
	projectFiles   []string
	dir            string
	auto           *AutoState
	spendStore     SpendStore
	issuerCheck    IssuerAuthorityCheck
	now            func() time.Time
	newID          func() string
	generateKeys   func() (*crypto.X25519KeyPair, error)
	ephemeral      func() (*crypto.X25519KeyPair, error)
	adapterFactory AdapterFactory
	approverKeys   map[string][]string
	LastNotice     *LastNoticeInfo
}

// New constructs an Enroller.
func New(opts Options) (*Enroller, error) {
	if opts.Router == nil {
		return nil, buserr.New("bad_config", "enroller requires a router")
	}
	if opts.Store == nil {
		return nil, buserr.New("bad_config", "enroller requires a credential store")
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = opts.Router.Now
		if nowFn == nil {
			nowFn = time.Now
		}
	}
	newIDFn := opts.NewID
	if newIDFn == nil {
		newIDFn = newUUID
	}
	genKeysFn := opts.GenerateKeys
	if genKeysFn == nil {
		genKeysFn = crypto.GenerateX25519KeyPair
	}
	stateDir := opts.StateDir
	if stateDir == "" {
		if fs, ok := opts.Router.State.(*state.FileState); ok && fs != nil {
			stateDir = fs.Root()
		}
	}
	if stateDir == "" {
		return nil, buserr.New("bad_config", "enroller requires StateDir or FileState")
	}
	dir := filepath.Join(stateDir, "enroll")
	spendStore := opts.SpendStore
	if spendStore == nil {
		spendStore = NewFileSpendStore(filepath.Join(dir, "spends"), nowFn)
	}
	return &Enroller{
		router:         opts.Router,
		store:          opts.Store,
		registryPath:   opts.RegistryPath,
		userConfigPath: opts.UserConfigPath,
		env:            opts.Env,
		projectFiles:   slices.Clone(opts.ProjectFiles),
		dir:            dir,
		auto:           NewAutoState(filepath.Join(dir, "auto"), nowFn),
		spendStore:     spendStore,
		issuerCheck:    opts.IssuerCheck,
		now:            nowFn,
		newID:          newIDFn,
		generateKeys:   genKeysFn,
		ephemeral:      opts.Ephemeral,
		adapterFactory: opts.AdapterFactory,
		approverKeys:   opts.ApproverKeys,
	}, nil
}

// SpendStore returns the active two-phase SpendStore used by this Enroller.
func (e *Enroller) SpendStore() SpendStore {
	return e.spendStore
}

// RevokeDeviceKey marks an issuer's Ed25519 device key fingerprint as revoked so
// standing rules and unspent grants issued by that key fail redemption with inviter_revoked.
func (e *Enroller) RevokeDeviceKey(deviceKeyFP string) error {
	return e.auto.RevokeDeviceKey(deviceKeyFP)
}

func (e *Enroller) issuerProofFor(actor, fallbackKeyHex string) *IssuerProof {
	if !envelope.AgentRe.MatchString(actor) {
		return nil
	}
	fp := ""
	if e.router != nil && e.router.Identity != nil && deviceKeyFPRe.MatchString(e.router.Identity.Device) {
		fp = e.router.Identity.Device
	} else if fallbackKeyHex != "" {
		sum := sha256.Sum256([]byte(fallbackKeyHex))
		fp = hex.EncodeToString(sum[:])
	}
	if !deviceKeyFPRe.MatchString(fp) {
		return nil
	}
	return &IssuerProof{
		Actor:       actor,
		DeviceKeyFP: fp,
	}
}

func (e *Enroller) isDeviceKeyRevoked(fp string) bool {
	norm := strings.ToLower(strings.TrimSpace(fp))
	if !deviceKeyFPRe.MatchString(norm) {
		return false
	}
	if e.auto != nil && e.auto.IsDeviceKeyRevoked(norm) {
		return true
	}
	if e.router == nil || e.router.RawConfig == nil {
		return false
	}
	for _, section := range []string{"enroll", "registry"} {
		if m, _ := e.router.RawConfig[section].(map[string]any); m != nil {
			for _, candidate := range toAnySliceStrings(m["revoked_device_keys"]) {
				if strings.EqualFold(strings.TrimSpace(candidate), norm) {
					return true
				}
			}
		}
	}
	return false
}

// verifyIssuerAuthority double-checks at redemption time whether the issuer of a rule
// or grant is still authorized and whether their device key has been revoked.
// Nil proofs pass under legacy mode for backward compatibility.
func (e *Enroller) verifyIssuerAuthority(ctx context.Context, proof *IssuerProof) error {
	if proof == nil {
		return nil
	}
	if err := ValidateIssuerProof(proof); err != nil {
		return buserr.New("inviter_revoked", "issuer proof is invalid: "+err.Error())
	}
	if e.isDeviceKeyRevoked(proof.DeviceKeyFP) {
		return buserr.New("inviter_revoked", fmt.Sprintf("issuer %s device key has been revoked", proof.Actor))
	}
	if e.router != nil && e.router.RawConfig != nil {
		if reg, _ := e.router.RawConfig["registry"].(map[string]any); reg != nil {
			approvers := toAnySliceStrings(reg["approvers"])
			if len(approvers) > 0 && !slices.Contains(approvers, proof.Actor) {
				return buserr.New("inviter_revoked", fmt.Sprintf("issuer %s is no longer an authorized approver", proof.Actor))
			}
		}
	}
	if e.issuerCheck != nil {
		if err := e.issuerCheck.VerifyIssuer(ctx, *proof); err != nil {
			if buserr.HasCode(err, "inviter_revoked") {
				return err
			}
			return buserr.Wrap("inviter_revoked", fmt.Sprintf("issuer %s authority check failed: %v", proof.Actor, err), err)
		}
	}
	return nil
}

// NoticeOf returns parsed metadata if envelope is an out-of-band `grant_posted` wakeup notice.
func NoticeOf(env *envelope.Envelope) map[string]any {
	if env == nil || env.Body == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(env.Body), &m); err != nil || m == nil {
		return nil
	}
	v, ok := toStrictInt(m["v"])
	if !ok || v != 1 || m["notice"] != noticeKindGrant || m["h"] != nil || m["ct"] != nil {
		return nil
	}
	return m
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

func (e *Enroller) envGet(k string) string {
	if e.env != nil {
		return e.env[k]
	}
	return os.Getenv(k)
}

func (e *Enroller) needSelf() (string, error) {
	if e.router.Self == "" {
		return "", buserr.New("identity", "set an agent id first (--agent <id> or \"agent\" in config)")
	}
	return e.router.Self, nil
}

func (e *Enroller) emit(evType string, data map[string]any, actor string) {
	if e.router.Events == nil {
		return
	}
	var actPtr *string
	if strings.TrimSpace(actor) != "" {
		a := actor
		actPtr = &a
	}
	_, _ = e.router.Events.Emit(events.CreateInput{
		Type:   evType,
		Source: "enroll",
		Actor:  actPtr,
		TS:     e.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		Data:   data,
	})
}

func registerCredentialSecret(val string, spec adapters.CredentialSpec, agent string) {
	if val == "" {
		return
	}
	if agent != "" && val == agent && (spec.Kind == "key" || spec.Name == "AGENT_BUS_NATS_USER" || spec.Name == "NATS_USER") {
		return
	}
	secrets.RegisterSecret(val)
}

func (e *Enroller) approverSigningKey(self string) (*crypto.Ed25519Keypair, error) {
	keyName := "enroll-sign/" + self
	privPEM, ok, err := e.store.Get(keyName)
	if err != nil {
		return nil, err
	}
	var kp *crypto.Ed25519Keypair
	if !ok || privPEM == "" {
		kp, err = crypto.GenerateSigningKeyPair()
		if err != nil {
			return nil, err
		}
		if err := e.store.Set(keyName, kp.PrivatePEM); err != nil {
			return nil, err
		}
	} else {
		priv, err := crypto.ParseEd25519PrivateKey(privPEM)
		if err != nil {
			return nil, err
		}
		pub := priv.Public().(ed25519.PublicKey)
		kp, err = crypto.FormatEd25519Keypair(priv, pub)
		if err != nil {
			return nil, err
		}
	}
	secrets.RegisterSecret(kp.PrivatePEM)
	return kp, nil
}

// ApproverPublicKey returns (initializing if needed) this approver's non-secret Ed25519 grant signing key.
func (e *Enroller) ApproverPublicKey() (map[string]any, error) {
	self, err := e.needSelf()
	if err != nil {
		return nil, err
	}
	kp, err := e.approverSigningKey(self)
	if err != nil {
		return nil, err
	}
	hash := crypto.FingerprintHash(kp.PublicKey)
	words, err := crypto.FingerprintWords(hash)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"approver":    self,
		"public_key":  kp.PublicHex,
		"fingerprint": words,
	}, nil
}

func (e *Enroller) trustedApproverKeys(approver string, pending map[string]any, explicitKey string) ([]string, error) {
	var keys []string
	add := func(k string) {
		if len(k) == 64 && hexRe.MatchString(k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	if explicitKey != "" {
		if len(explicitKey) != 64 || !hexRe.MatchString(explicitKey) {
			return nil, buserr.New("bad_key", "approver signing key must be 64 lowercase hex characters")
		}
		add(explicitKey)
	}
	if pending != nil {
		if pk, ok := pending["approver_key"].(string); ok {
			add(pk)
		}
	}
	if enCfg, _ := e.router.RawConfig["enroll"].(map[string]any); enCfg != nil {
		if akMap, _ := enCfg["approver_keys"].(map[string]any); akMap != nil {
			switch raw := akMap[approver].(type) {
			case string:
				add(raw)
			case []any:
				for _, item := range raw {
					if s, ok := item.(string); ok {
						add(s)
					}
				}
			}
		}
	}
	for _, k := range e.approverKeys[approver] {
		add(k)
	}
	return keys, nil
}

func (e *Enroller) p(parts ...string) string {
	return filepath.Join(append([]string{e.dir}, parts...)...)
}

func (e *Enroller) readJSON(file string) map[string]any {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func (e *Enroller) writeJSON(file string, obj any) error {
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(obj, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := fmt.Sprintf("%s.%d.tmp", file, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, file)
}

func (e *Enroller) readPending(agent string) map[string]any {
	return e.readJSON(e.p("pending", agent+".json"))
}

func (e *Enroller) isUsed(agent, grantID string) bool {
	_, err := os.Stat(e.p("used", agent, grantID))
	return err == nil
}

func (e *Enroller) markUsed(agent, grantID string) error {
	dir := e.p("used", agent)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	fd, err := os.OpenFile(filepath.Join(dir, grantID), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil
		}
		return err
	}
	_, _ = fd.WriteString(e.now().UTC().Format(time.RFC3339Nano) + "\n")
	return fd.Close()
}

func (e *Enroller) holders() map[string]any {
	h := e.readJSON(e.p("holders.json"))
	if h == nil {
		return map[string]any{}
	}
	return h
}

// RequestOptions configures Enroller.Request.
type RequestOptions struct {
	To          string
	Adapters    []string
	Post        *bool
	Replace     bool
	ApproverKey string
}

// Request generates an X25519 enrollment keypair, retains the private half, and optionally posts ENROLL-REQUEST.
func (e *Enroller) Request(ctx context.Context, opts RequestOptions) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	agent, err := e.needSelf()
	if err != nil {
		return nil, err
	}
	txFile := e.p("transactions", agent+".json")
	if e.readJSON(txFile) != nil {
		if !opts.Replace {
			return nil, buserr.New("enrollment_in_progress", "resume the verified grant with enroll accept before starting a new request (or pass --replace to abandon it)")
		}
		_ = os.Remove(txFile)
	}

	to := opts.To
	enCfg, _ := e.router.RawConfig["enroll"].(map[string]any)
	if to == "" && enCfg != nil {
		to, _ = enCfg["to"].(string)
	}
	if to == "" {
		return nil, buserr.New("no_approver_address", `say who to ask: --to <approver id>, or "enroll": { "to": ... } in the config`)
	}
	if !envelope.AgentRe.MatchString(to) {
		return nil, buserr.New("bad_approver_address", fmt.Sprintf("%q is not an agent id", to))
	}
	if opts.ApproverKey != "" && (len(opts.ApproverKey) != 64 || !hexRe.MatchString(opts.ApproverKey)) {
		return nil, buserr.New("bad_key", "approver signing key must be 64 lowercase hex characters")
	}

	var dedupedAdapters []string
	if opts.Adapters != nil {
		for _, a := range opts.Adapters {
			if !envelope.AdapterNameRe.MatchString(a) {
				return nil, buserr.New("bad_adapters", "adapters must be names such as slack,teams")
			}
			if !slices.Contains(dedupedAdapters, a) {
				dedupedAdapters = append(dedupedAdapters, a)
			}
		}
	}

	earlier := e.readPending(agent)
	if earlier != nil && !opts.Replace {
		holdS := RequestTTLS + crypto.GrantLifetimeS
		if enCfg != nil {
			if hs, ok := toStrictInt(enCfg["replace_after_s"]); ok && hs > 0 {
				holdS = hs
			}
		}
		if createdStr, _ := earlier["created_at"].(string); createdStr != "" {
			if ct, err := parseExpiresTime(createdStr); err == nil {
				until := ct.Add(time.Duration(holdS) * time.Second)
				if e.now().Before(until) {
					return nil, buserr.New("request_pending",
						fmt.Sprintf("%s already has a request to %v (fingerprint %v, made %s) that has no accepted grant", agent, earlier["to"], earlier["words"], createdStr),
						map[string]any{"fingerprint": earlier["words"], "allowed_after": until.UTC().Format("2006-01-02T15:04:05.000Z")})
				}
			}
		}
	}

	prevKey, hasPrev, _ := e.store.Get("enroll-key/" + agent)
	keys, err := e.generateKeys()
	if err != nil {
		return nil, err
	}
	secrets.RegisterSecret(keys.PrivatePEM)
	hash := crypto.FingerprintHash(keys.PublicKey)
	words, err := crypto.FingerprintWords(hash)
	if err != nil {
		return nil, err
	}
	if err := e.store.Set("enroll-key/"+agent, keys.PrivatePEM); err != nil {
		return nil, err
	}

	created := e.now().UTC()
	pubHex := hex.EncodeToString(keys.PublicKey)
	reqID := e.newID()
	delivered := []string{}
	post := true
	if opts.Post != nil {
		post = *opts.Post
	}
	if post {
		bodyMap := map[string]any{
			"v":           1,
			"agent":       agent,
			"public_key":  pubHex,
			"fingerprint": words,
		}
		if len(dedupedAdapters) > 0 {
			bodyMap["adapters"] = dedupedAdapters
		}
		bodyBytes, _ := json.Marshal(bodyMap)
		ttl := float64(RequestTTLS)
		res, sErr := e.router.Send(ctx, router.SendRequest{
			Enroll:  true,
			From:    agent,
			To:      to,
			Marker:  "ENROLL-REQUEST",
			Subject: agent + " " + words,
			Thread:  "enroll-" + agent,
			TTL:     &ttl,
			Body:    string(bodyBytes),
		})
		if sErr != nil {
			if hasPrev {
				_ = e.store.Set("enroll-key/"+agent, prevKey)
			} else {
				_ = e.store.Delete("enroll-key/" + agent)
			}
			return nil, sErr
		}
		reqID = res.Envelope.ID
		for _, r := range res.Receipts {
			delivered = append(delivered, r.Adapter)
		}
		if e.router.State != nil {
			_ = e.router.State.SetEnrollPending(ctx, agent, true)
		}
	}

	expires := created.Add(RequestTTLS * time.Second).Format("2006-01-02T15:04:05.000Z")
	createdISO := created.Format("2006-01-02T15:04:05.000Z")
	pending := map[string]any{
		"agent":      agent,
		"to":         to,
		"hash":       hash,
		"words":      words,
		"request_id": reqID,
		"created_at": createdISO,
		"expires_at": expires,
	}
	if opts.ApproverKey != "" {
		pending["approver_key"] = opts.ApproverKey
	}
	if err := e.writeJSON(e.p("pending", agent+".json"), pending); err != nil {
		return nil, err
	}

	blobAds := dedupedAdapters
	if blobAds == nil {
		blobAds = []string{}
	}
	blob, err := EncodeBlob("request", RequestBlob{
		ID:          reqID,
		Agent:       agent,
		PublicKey:   pubHex,
		Fingerprint: words,
		To:          to,
		Adapters:    blobAds,
		At:          createdISO,
	})
	if err != nil {
		return nil, err
	}

	e.emit("enroll.requested", map[string]any{
		"agent":       agent,
		"to":          to,
		"request_id":  reqID,
		"fingerprint": hash,
		"adapters":    blobAds,
		"delivered":   delivered,
		"replaced":    earlier != nil,
	}, agent)

	var replaced any = nil
	if earlier != nil {
		replaced = map[string]any{
			"fingerprint": earlier["words"],
			"to":          earlier["to"],
			"created_at":  earlier["created_at"],
			"forced":      opts.Replace,
		}
	}
	out := map[string]any{
		"agent":      agent,
		"to":         to,
		"hash":       hash,
		"words":      words,
		"request_id": reqID,
		"created_at": createdISO,
		"expires_at": expires,
		"delivered":  delivered,
		"blob":       blob,
		"replaced":   replaced,
	}
	if opts.ApproverKey != "" {
		out["approver_key"] = opts.ApproverKey
	}
	return out, nil
}

// OpenRequest represents a received or pasted enrollment request ready for approval.
type OpenRequest struct {
	ID        string   `json:"id"`
	Agent     string   `json:"agent"`
	Hash      string   `json:"hash"`
	Words     string   `json:"words"`
	PublicKey string   `json:"public_key"`
	Adapters  []string `json:"adapters"`
	TS        string   `json:"ts"`
	Granted   bool     `json:"granted"`
}

// Requests returns open enrollment requests addressed to this approver, newest first.
func (e *Enroller) Requests(ctx context.Context) ([]OpenRequest, error) {
	res, err := e.router.Receive(ctx, router.ReceiveFilter{IncludeHandled: true})
	if err != nil {
		return nil, err
	}
	byHash := make(map[string]OpenRequest)
	nowMs := e.now().UnixMilli()
	for _, msg := range res.Messages {
		env := msg.Envelope
		if env == nil || env.Marker != "ENROLL-REQUEST" {
			continue
		}
		if e.router.State != nil {
			if how, err := e.router.State.HandledHow(ctx, e.router.Self, env.ID); err == nil && strings.HasPrefix(how, "rejected:") {
				continue
			}
		}
		if env.TTL != nil {
			if ts, err := parseExpiresTime(env.TS); err == nil && ts.UnixMilli()+int64(*env.TTL*1000) < nowMs {
				continue
			}
		}
		var body map[string]any
		if json.Unmarshal([]byte(env.Body), &body) != nil || body == nil {
			continue
		}
		v, okV := toStrictInt(body["v"])
		ag, _ := body["agent"].(string)
		pubHex, _ := body["public_key"].(string)
		fp, _ := body["fingerprint"].(string)
		if !okV || v != 1 || ag != env.From || len(pubHex) != 64 || !hexRe.MatchString(pubHex) {
			continue
		}
		pubBytes, err := hex.DecodeString(pubHex)
		if err != nil || len(pubBytes) != 32 {
			continue
		}
		hash := crypto.FingerprintHash(pubBytes)
		words, err := crypto.FingerprintWords(hash)
		if err != nil || fp != words {
			continue
		}
		_, grantedErr := os.Stat(e.p("granted", hash+".json"))
		byHash[hash] = OpenRequest{
			ID:        env.ID,
			Agent:     env.From,
			Hash:      hash,
			Words:     words,
			PublicKey: pubHex,
			Adapters:  toStringSlice(body["adapters"]),
			TS:        env.TS,
			Granted:   grantedErr == nil,
		}
	}
	out := make([]OpenRequest, 0, len(byHash))
	for _, req := range byHash {
		out = append(out, req)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].TS > out[j].TS
	})
	return out, nil
}

func (e *Enroller) guardApprover() (string, error) {
	self, err := e.needSelf()
	if err != nil {
		return "", err
	}
	reg, _ := e.router.RawConfig["registry"].(map[string]any)
	approvers := toAnySliceStrings(nil)
	if reg != nil {
		approvers = toAnySliceStrings(reg["approvers"])
	}
	if len(approvers) == 0 {
		return "", buserr.New("no_approvers", "no approvers are configured: list the people who may grant credentials under registry.approvers")
	}
	if !e.router.IsApprover() {
		return "", buserr.New("not_approver", fmt.Sprintf("%s is not an approver: only a person listed under registry.approvers may grant or revoke access", self))
	}
	return self, nil
}

func (e *Enroller) fromBlob(text, self string, checkAge bool) (*OpenRequest, error) {
	o, err := DecodeRequest(text)
	if err != nil {
		return nil, err
	}
	pubBytes, err := hex.DecodeString(o.PublicKey)
	if err != nil {
		return nil, buserr.New("blob_malformed", "invalid public key")
	}
	hash := crypto.FingerprintHash(pubBytes)
	words, err := crypto.FingerprintWords(hash)
	if err != nil || o.Fingerprint != words {
		return nil, buserr.New("blob_malformed", "the words in this request are not the fingerprint of its key: it was changed")
	}
	if o.To != self {
		return nil, buserr.New("wrong_approver", fmt.Sprintf("this request asks %s to approve; %s would issue a grant the new agent refuses", o.To, self))
	}
	atTime, err := parseExpiresTime(o.At)
	if err != nil {
		return nil, buserr.New("blob_malformed", "invalid timestamp")
	}
	age := e.now().Sub(atTime)
	if checkAge && (age > RequestTTLS*time.Second || age < -SkewWindow) {
		return nil, buserr.New("request_expired", "this request is older than an hour: ask the new agent to run `enroll request` again")
	}
	_, grantedErr := os.Stat(e.p("granted", hash+".json"))
	return &OpenRequest{
		ID:        o.ID,
		Agent:     o.Agent,
		Hash:      hash,
		Words:     words,
		PublicKey: o.PublicKey,
		Adapters:  o.Adapters,
		TS:        o.At,
		Granted:   grantedErr == nil,
	}, nil
}

// InspectRequest parses a request blob for display before human approval.
func (e *Enroller) InspectRequest(text string) (map[string]any, error) {
	self, err := e.guardApprover()
	if err != nil {
		return nil, err
	}
	r, err := e.fromBlob(text, self, true)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"agent":        r.Agent,
		"words":        r.Words,
		"adapters":     r.Adapters,
		"requested_at": r.TS,
	}, nil
}

// ApproveOptions configures Enroller.Approve.
type ApproveOptions struct {
	Adapters     []string
	Role         string
	MaySend      []string
	Ticket       string
	Force        bool
	RequestBlob  *string
	Blob         bool
	Post         *bool
	MaxBlobBytes int
}

type autoApprovalTag struct {
	Rule     int
	RuleID   string
	Identity AuthIdentity
}

// Approve validates the fingerprint and approves the pending enrollment request, issuing a signed sealed grant.
func (e *Enroller) Approve(ctx context.Context, typed string, opts ApproveOptions) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	res, err := e.approveLocked(ctx, typed, nil, nil, opts)
	if err != nil {
		if be, ok := buserr.AsBusError(err); ok {
			e.emit("enroll.refused", map[string]any{"stage": "approve", "code": be.Code, "message": be.Message}, e.router.Self)
		}
		return nil, err
	}
	return res, nil
}

func (e *Enroller) approveLocked(ctx context.Context, typed string, preReq *OpenRequest, auto *autoApprovalTag, opts ApproveOptions) (map[string]any, error) {
	var self string
	var err error
	if auto != nil {
		self, err = e.needSelf()
	} else {
		self, err = e.guardApprover()
	}
	if err != nil {
		return nil, err
	}

	matches := func(r OpenRequest) bool {
		want := crypto.NormalizeWords(typed)
		if r.Words == want && want != "" {
			return true
		}
		hx := strings.ToLower(strings.TrimSpace(typed))
		return len(hx) >= 12 && len(hx) <= 64 && hexRe.MatchString(hx) && strings.HasPrefix(r.Hash, hx)
	}

	var req OpenRequest
	if auto != nil && preReq != nil {
		req = *preReq
	} else if opts.RequestBlob != nil {
		parsed, err := e.fromBlob(*opts.RequestBlob, self, true)
		if err != nil {
			return nil, err
		}
		if !matches(*parsed) {
			return nil, buserr.New("fingerprint_mismatch", "the words you typed are not the fingerprint of the key in this request: compare them with the new agent's own screen, and do not approve until they match")
		}
		req = *parsed
	} else {
		list, err := e.Requests(ctx)
		if err != nil {
			return nil, err
		}
		var found []OpenRequest
		for _, item := range list {
			if matches(item) {
				found = append(found, item)
			}
		}
		if len(found) == 0 {
			return nil, buserr.New("no_such_request", "no open request has that fingerprint: check the words on the new agent's screen")
		}
		if len(found) > 1 {
			return nil, buserr.New("ambiguous_request", "more than one open request matches: give more of the fingerprint")
		}
		req = found[0]
	}

	sendOverBus := opts.RequestBlob == nil && auto == nil
	if opts.Post != nil {
		sendOverBus = *opts.Post
	}
	agent := req.Agent
	if agent == self {
		return nil, buserr.New("self_approval", "an agent cannot approve its own request")
	}
	if req.Granted && !opts.Force {
		return nil, buserr.New("already_granted", "this request was already approved (use --force to grant again)")
	}
	if opts.Role != "" && !envelope.AgentRe.MatchString(opts.Role) {
		return nil, buserr.New("bad_role", fmt.Sprintf("%q is not a role name", opts.Role))
	}

	names := dedupeStrings(opts.Adapters)
	if len(names) == 0 {
		names = dedupeStrings(req.Adapters)
	}
	if len(names) == 0 {
		for k := range e.router.Adapters {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	if len(names) == 0 {
		return nil, buserr.New("no_adapters", "no adapters to enroll the agent on")
	}

	enCfg, _ := e.router.RawConfig["enroll"].(map[string]any)
	sendList := opts.MaySend
	if sendList == nil && enCfg != nil {
		sendList = toAnySliceStrings(enCfg["default_may_send"])
	}
	if sendList == nil {
		sendList = []string{"ACK"}
	}
	for _, m := range sendList {
		if !envelope.MarkerBodyRe.MatchString(m) {
			return nil, buserr.New("bad_may_send", "may_send must be a list of markers (no wildcard)")
		}
	}

	bundleAdapters := make(map[string]any, len(names))
	summary := make(map[string]map[string]any, len(names))
	for _, name := range names {
		ad := e.router.Adapters[name]
		if ad == nil {
			return nil, buserr.New("unknown_adapter", "no adapter named "+name+" is configured")
		}
		spec := ad.CredentialSpec()
		if err := CheckCredentialSpec(spec, name); err != nil {
			return nil, err
		}
		lookup := e.credLookup(name, spec)
		issued, err := ad.Issue(agent, opts.Role, lookup)
		if err != nil {
			return nil, err
		}
		creds := map[string]string{}
		var adCfg map[string]any
		if issued != nil {
			for k, v := range issued.Credentials {
				creds[k] = v
			}
			adCfg = issued.Config
		}
		if adCfg == nil {
			adCfg = map[string]any{}
		}
		hasPerAgent := false
		for _, c := range spec {
			if c.Scope == "per-agent" {
				hasPerAgent = true
				break
			}
		}
		var minted []string
		if hasPerAgent {
			if ma, ok := ad.(MintableAdapter); ok {
				mRes, mErr := ma.Mint(agent, opts.Role, lookup)
				if mErr != nil {
					return nil, mErr
				}
				if mRes != nil {
					for k, v := range mRes.Credentials {
						creds[k] = v
						minted = append(minted, k)
					}
				}
			}
		}
		if minted == nil {
			minted = []string{}
		}
		for k, v := range creds {
			idx := slices.IndexFunc(spec, func(s adapters.CredentialSpec) bool { return s.Name == k })
			if idx < 0 {
				return nil, buserr.New("bad_adapter", fmt.Sprintf("%s issued %s, which its credentialSpec does not declare", name, k))
			}
			if v == "" || len(v) > MaxCredBytes {
				return nil, buserr.New("bad_adapter", fmt.Sprintf("%s issued an unusable value for %s", name, k))
			}
			registerCredentialSecret(v, spec[idx], agent)
		}
		for _, c := range spec {
			if c.Required && creds[c.Name] == "" {
				suffix := ""
				if c.Scope == "per-agent" {
					suffix = ", or implement mint()"
				}
				return nil, buserr.New("credential_missing",
					fmt.Sprintf("%s: no value for the required credential %s (%s); set %s or store it as %s/%s%s", name, c.Name, c.Scope, c.Env, name, c.Name, suffix))
			}
		}
		adCfgMap, _ := e.router.RawConfig["adapters"].(map[string]any)
		adType := name
		if adCfgMap != nil {
			if rawAd, _ := adCfgMap[name].(map[string]any); rawAd != nil {
				if ts, ok := rawAd["type"].(string); ok && ts != "" {
					adType = ts
				}
			}
		}
		credMapKey := "cred" + "entials"
		bundleAdapters[name] = map[string]any{
			"type":     adType,
			credMapKey: creds,
			"config":   adCfg,
		}
		scopes := map[string]string{}
		credNames := make([]string, 0, len(creds))
		for k := range creds {
			credNames = append(credNames, k)
		}
		sort.Strings(credNames)
		for _, c := range spec {
			if _, ok := creds[c.Name]; ok {
				scopes[c.Name] = c.Scope
			}
		}
		summary[name] = map[string]any{
			credMapKey: credNames,
			"minted":   minted,
			"scopes":   scopes,
		}
	}

	reg := e.ensureMemRegistry()
	agentsMap := reg["agents"].(map[string]any)
	rolesMap := reg["roles"].(map[string]any)

	existing, hasExisting := agentsMap[agent].(map[string]any)
	issuedAt := e.now().UTC()
	issuedISO := issuedAt.Format("2006-01-02T15:04:05.000Z")
	expiresISO := issuedAt.Add(crypto.GrantLifetimeS * time.Second).Format("2006-01-02T15:04:05.000Z")

	var entry map[string]any
	if hasExisting && existing != nil {
		entry = cloneMap(existing)
		if opts.MaySend != nil {
			entry["may_send"] = opts.MaySend
		}
	} else {
		enMeta := map[string]any{
			"at":          issuedISO,
			"by":          self,
			"fingerprint": req.Hash,
		}
		if auto != nil {
			enMeta["auto"] = true
			enMeta["rule"] = auto.RuleID
		}
		entry = map[string]any{
			"may_send": sendList,
			"enrolled": enMeta,
		}
	}

	_, hasSelf := agentsMap[self]
	addSelf := !hasSelf
	selfKind := "person"
	if auto != nil {
		selfKind = "agent"
	}
	selfEntry := map[string]any{"may_send": "*", "kind": selfKind}

	grantID := e.newID()
	signingKP, err := e.approverSigningKey(self)
	if err != nil {
		return nil, err
	}

	grantHeader := EnrollGrant{
		V:           2,
		GrantID:     grantID,
		RequestID:   req.ID,
		Agent:       agent,
		Approver:    self,
		ApproverKey: signingKP.PublicHex,
		Fingerprint: req.Hash,
		IssuedAt:    issuedISO,
		ExpiresAt:   expiresISO,
		Adapters:    names,
		IssuedBy:    e.issuerProofFor(self, signingKP.PublicHex),
	}
	headerBytes, _ := json.Marshal(grantHeader)
	header := string(headerBytes)

	regSelfView := selfEntry
	if sm, ok := agentsMap[self].(map[string]any); ok && sm != nil {
		regSelfView = sm
	}
	var roleAny any = nil
	if opts.Role != "" {
		roleAny = opts.Role
	}
	bundleObj := map[string]any{
		"v":        1,
		"agent":    agent,
		"role":     roleAny,
		"approver": self,
		"adapters": bundleAdapters,
		"registry": map[string]any{
			"agents": map[string]any{
				agent: pickEntry(entry),
				self:  pickEntry(regSelfView),
			},
		},
	}
	plaintext, _ := json.Marshal(bundleObj)
	recPub, err := hex.DecodeString(req.PublicKey)
	if err != nil {
		return nil, err
	}
	var eph *crypto.X25519KeyPair
	if e.ephemeral != nil {
		eph, err = e.ephemeral()
	} else {
		eph, err = crypto.GenerateX25519KeyPair()
	}
	if err != nil {
		return nil, err
	}
	secrets.RegisterSecret(eph.PrivatePEM)
	if symKey, kErr := crypto.SealEnrollKey(recPub, header, eph); kErr == nil {
		secrets.RegisterSecretBytes(symKey)
	}
	sealed, err := crypto.SealEnroll(recPub, header, plaintext, eph)
	if err != nil {
		return nil, err
	}
	sig, err := crypto.SignGrant(signingKP.PrivateKey, header, sealed)
	if err != nil {
		return nil, err
	}
	grantPayload := GrantBlob{
		V:     2,
		H:     header,
		EPK:   sealed.EPK,
		Nonce: sealed.Nonce,
		CT:    sealed.CT,
		Tag:   sealed.Tag,
		Sig:   sig,
	}
	bodyBytes, _ := json.Marshal(grantPayload)
	line, err := EncodeBlob("grant", grantPayload)
	if err != nil {
		return nil, err
	}
	limit := DefaultMaxBlobBytes
	if opts.MaxBlobBytes > 0 {
		limit = opts.MaxBlobBytes
	} else if enCfg != nil {
		if lb, ok := toStrictInt(enCfg["max_blob_bytes"]); ok && lb > 0 {
			limit = lb
		}
	}
	if opts.Blob && len(line) > limit {
		return nil, buserr.New("blob_too_large",
			fmt.Sprintf("the grant line is %d bytes, over the limit of %d (enroll.max_blob_bytes, or --max-bytes)", len(line), limit))
	}

	hadRole := true
	if opts.Role != "" {
		hadRole = slices.Contains(toAnySliceStrings(rolesMap[opts.Role]), agent)
	}
	applyReg := func(agMap, rlMap map[string]any) {
		if addSelf {
			agMap[self] = selfEntry
		}
		agMap[agent] = entry
		if opts.Role != "" && !hadRole {
			rlMap[opts.Role] = append(toAnySliceStrings(rlMap[opts.Role]), agent)
		}
	}
	undoReg := func(agMap, rlMap map[string]any) {
		if addSelf {
			delete(agMap, self)
		}
		if !hasExisting {
			delete(agMap, agent)
		} else {
			agMap[agent] = existing
		}
		if opts.Role != "" && !hadRole {
			filtered := make([]string, 0)
			for _, a := range toAnySliceStrings(rlMap[opts.Role]) {
				if a != agent {
					filtered = append(filtered, a)
				}
			}
			rlMap[opts.Role] = filtered
		}
	}

	applyReg(agentsMap, rolesMap)
	if e.registryPath != "" {
		if err := e.editRegistryFile(applyReg); err != nil {
			undoReg(agentsMap, rolesMap)
			return nil, err
		}
	}

	var delivered []string
	if sendOverBus {
		res, sErr := e.router.Send(ctx, router.SendRequest{
			Enroll:     true,
			EnrollAuto: auto != nil,
			From:       self,
			To:         agent,
			Marker:     "ENROLL-GRANT",
			Subject:    agent + " " + req.Words,
			Thread:     "enroll-" + agent,
			ReplyTo:    &req.ID,
			Needs:      "ack",
			Body:       string(bodyBytes),
		})
		if sErr != nil {
			undoReg(agentsMap, rolesMap)
			if e.registryPath != "" {
				_ = e.editRegistryFile(undoReg)
			}
			return nil, sErr
		}
		for _, r := range res.Receipts {
			delivered = append(delivered, r.Adapter)
		}
	} else {
		delivered = []string{}
	}

	var noticeRes any = nil
	notes := []string{}
	if !sendOverBus {
		whereDesc := fmt.Sprintf("the channel your request was posted in (or ask %s)", self)
		if opts.Ticket != "" {
			whereDesc = "ticket or channel " + opts.Ticket
		}
		var whereAny any = nil
		if opts.Ticket != "" {
			whereAny = opts.Ticket
		}
		nBody, _ := json.Marshal(map[string]any{
			"v":          1,
			"notice":     noticeKindGrant,
			"grant_id":   grantID,
			"approver":   self,
			"where":      whereAny,
			"expires_at": expiresISO,
			"text":       fmt.Sprintf("grant issued: it will be posted in %s, expires %s. Read the grant line there as soon as it appears and run: agent-bus enroll accept --in <the line>", whereDesc, expiresISO),
		})
		ttl := float64(crypto.GrantLifetimeS)
		nRes, nErr := e.router.Send(ctx, router.SendRequest{
			Enroll:     true,
			EnrollAuto: auto != nil,
			From:       self,
			To:         agent,
			Marker:     "ENROLL-GRANT",
			Subject:    agent + " grant posted",
			Thread:     "enroll-" + agent,
			ReplyTo:    &req.ID,
			TTL:        &ttl,
			Body:       string(nBody),
		})
		if nErr != nil {
			notes = append(notes, fmt.Sprintf(`the grant was issued, but the "grant posted" notice could not be sent to %s`, agent))
		} else {
			nDel := make([]string, 0, len(nRes.Receipts))
			for _, r := range nRes.Receipts {
				nDel = append(nDel, r.Adapter)
			}
			noticeRes = map[string]any{"delivered": nDel}
		}
	}

	_ = e.writeJSON(e.p("granted", req.Hash+".json"), map[string]any{
		"agent":       agent,
		"fingerprint": req.Hash,
		"grant_id":    grantID,
		"approver":    self,
		"issued_at":   issuedISO,
		"expires_at":  expiresISO,
	})
	holders := e.holders()
	holders[agent] = map[string]any{
		"fingerprint": req.Hash,
		"approver":    self,
		"role":        roleAny,
		"issued_at":   issuedISO,
		"adapters":    summary,
	}
	_ = e.writeJSON(e.p("holders.json"), holders)

	thread := opts.Ticket
	if thread == "" {
		thread = "enroll-" + agent
	}
	var credParts []string
	for _, n := range names {
		cs := toAnySliceStrings(summary[n]["credentials"])
		joined := "(none)"
		if len(cs) > 0 {
			joined = strings.Join(cs, " ")
		}
		credParts = append(credParts, n+": "+joined)
	}
	prefixNote := ""
	if auto != nil {
		prefixNote = fmt.Sprintf("standing approval (rule %d): authenticated as %s:%s; ", auto.Rule, auto.Identity.Source, auto.Identity.ID)
	}
	var recordRes map[string]any
	forceRec := true
	apRes, apErr := e.router.Send(ctx, router.SendRequest{
		Enroll:     true,
		EnrollAuto: auto != nil,
		Record:     &forceRec,
		From:       self,
		To:         agent,
		Marker:     "ENROLL-APPROVED",
		Subject:    agent + " " + req.Words,
		Thread:     thread,
		Body:       fmt.Sprintf("%sapproved by %s; adapters %s; credential names (no values) %s; the grant expires %s", prefixNote, self, strings.Join(names, ", "), strings.Join(credParts, "; "), expiresISO),
	})
	if apErr != nil {
		notes = append(notes, fmt.Sprintf("the grant was issued, but the ENROLL-APPROVED message could not be delivered to %s", agent))
	} else if apRes != nil && apRes.Recorded != nil {
		recordRes = map[string]any{"queued": apRes.Recorded["queued"]}
	}

	var ruleAny any = nil
	if auto != nil {
		ruleAny = auto.Rule
	}
	e.emit("enroll.approved", map[string]any{
		"agent":       agent,
		"approver":    self,
		"grant_id":    grantID,
		"fingerprint": req.Hash,
		"role":        roleAny,
		"adapters":    names,
		"auto":        auto != nil,
		"rule":        ruleAny,
		"delivered":   delivered,
	}, self)

	out := map[string]any{
		"agent":      agent,
		"words":      req.Words,
		"hash":       req.Hash,
		"grant_id":   grantID,
		"role":       roleAny,
		"expires_at": expiresISO,
		"adapters":   summary,
		"delivered":  delivered,
		"notice":     noticeRes,
		"record":     recordRes,
		"notes":      notes,
	}
	if opts.Blob {
		out["blob"] = line
		out["blob_bytes"] = len(line)
		out["blob_limit"] = limit
	}
	return out, nil
}

// AutoApproveOptions configures Enroller.AutoApprove.
type AutoApproveOptions struct {
	Request      string
	Identity     *AuthIdentity
	Where        string
	PostedAt     *string
	MaxBlobBytes int
}

// AutoApprove approves a pasted request under a standing rule matched against an authenticated identity.
func (e *Enroller) AutoApprove(ctx context.Context, opts AutoApproveOptions) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	self, err := e.needSelf()
	if err != nil {
		return nil, err
	}
	now := e.now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05.000Z")
	log := map[string]any{
		"at":     nowISO,
		"agent":  nil,
		"source": nil,
		"id":     nil,
		"where":  nil,
	}
	if opts.Identity != nil {
		log["source"] = opts.Identity.Source
		log["id"] = opts.Identity.ID
	}
	if opts.Where != "" {
		log["where"] = opts.Where
	}
	fail := func(err error) (map[string]any, error) {
		if be, ok := buserr.AsBusError(err); ok {
			entry := cloneMap(log)
			entry["outcome"] = be.Code
			e.auto.Attempt(entry)
			e.emit("enroll.refused", map[string]any{
				"stage":  "auto_approve",
				"code":   be.Code,
				"agent":  log["agent"],
				"source": log["source"],
				"where":  log["where"],
			}, self)
		}
		return nil, err
	}

	if strings.EqualFold(e.envGet("AGENT_BUS_ENROLL_AUTO"), "off") || e.auto.Paused() {
		return fail(buserr.New("auto_disabled", "automatic approval is switched off (AGENT_BUS_ENROLL_AUTO=off, or `enroll auto --pause`)"))
	}
	if len(e.projectFiles) > 0 {
		return fail(buserr.New("project_config_present", "automatic approval will not run while a project file shapes the config. Set AGENT_BUS_NO_PROJECT_CONFIG=1 for the approver's tooling"))
	}
	reg, _ := e.router.RawConfig["registry"].(map[string]any)
	var rawRules []map[string]any
	if reg != nil {
		if list, ok := reg["auto_approve"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					rawRules = append(rawRules, m)
				}
			}
		} else if ml, ok := reg["auto_approve"].([]map[string]any); ok {
			rawRules = ml
		}
	}
	if len(rawRules) == 0 {
		return fail(buserr.New("no_rule", "automatic approval is not configured: the owner has not written any rule under registry.auto_approve"))
	}
	if err := ValidateRules(rawRules, now); err != nil {
		return fail(err)
	}
	rules := make([]NormalizedRule, len(rawRules))
	for i, r := range rawRules {
		rules[i] = NormalizeRule(r, i)
	}
	if opts.Identity == nil || opts.Identity.Source == "" || opts.Identity.ID == "" {
		return fail(buserr.New("bad_identity", "no authenticated identity was given: the approver's tooling must pass the provider's own author of the request"))
	}
	who, err := ParseIdentity(opts.Identity.Source + ":" + opts.Identity.ID)
	if err != nil {
		return fail(err)
	}
	req, err := e.fromBlob(opts.Request, self, false)
	if err != nil {
		return fail(err)
	}
	log["agent"] = req.Agent
	rule, err := SelectRule(rules, req.Agent, req.Adapters, who, opts.Where, now)
	if err != nil {
		return fail(err)
	}
	if err := e.verifyIssuerAuthority(ctx, rule.IssuedBy); err != nil {
		return fail(err)
	}

	approvers := []string{}
	if reg != nil {
		approvers = toAnySliceStrings(reg["approvers"])
	}
	if slices.Contains(approvers, req.Agent) {
		return fail(buserr.New("agent_not_enrollable", req.Agent+" is an approver: standing approval never enrols one"))
	}
	if agents, _ := reg["agents"].(map[string]any); agents != nil {
		if existing, ok := agents[req.Agent].(map[string]any); ok && existing != nil {
			en, _ := existing["enrolled"].(map[string]any)
			autoOK, _ := en["auto"].(bool)
			ruleID, _ := en["rule"].(string)
			if existing["kind"] != nil || !autoOK || ruleID != rule.ID {
				return fail(buserr.New("agent_exists", req.Agent+" is already in the registry and was not created by standing approval under this rule"))
			}
		}
	}

	postedTS := req.TS
	if opts.PostedAt != nil {
		postedTS = *opts.PostedAt
	}
	postedTime, err := parseExpiresTime(postedTS)
	if err != nil {
		return fail(buserr.New("bad_posted_at", "postedAt must be an ISO time"))
	}
	age := now.Sub(postedTime)
	if age > time.Duration(rule.MaxAgeS)*time.Second || age < -SkewWindow {
		return fail(buserr.New("request_too_old", fmt.Sprintf("this request is older than the %d seconds the rule for %s allows", rule.MaxAgeS, req.Agent)))
	}
	if req.Granted {
		return fail(buserr.New("already_granted", "a grant was already issued for this request: a request line is used once"))
	}
	if out := e.auto.Outstanding(req.Agent); out != nil {
		return fail(buserr.New("competing_key", fmt.Sprintf("a grant for %s is still outstanding (until %s)", req.Agent, out.ExpiresAt)))
	}

	handles, full := e.auto.Reserve(rule.ID, req.Agent, rule.MaxPerDay, rule.MaxTotalPerDay)
	if full != "" {
		if full == "agent" {
			return fail(buserr.New("rate_limited", fmt.Sprintf("%s has had its %d automatic approvals for today (rule %d)", req.Agent, rule.MaxPerDay, rule.Index)))
		}
		return fail(buserr.New("rate_limited", fmt.Sprintf("rule %d has made its %d approvals for today across every agent it covers", rule.Index, rule.MaxTotalPerDay)))
	}

	useAdapters := req.Adapters
	if len(useAdapters) == 0 {
		useAdapters = rule.Adapters
	}
	role := ""
	if rule.Role != nil {
		role = *rule.Role
	}
	spendReceipt, spendErr := e.spendStore.ClaimOnce(ctx, "request:"+req.Hash, req.Agent)
	if spendErr != nil {
		e.auto.Release(handles)
		return fail(spendErr)
	}
	res, err := e.approveLocked(ctx, "", req, &autoApprovalTag{Rule: rule.Index, RuleID: rule.ID, Identity: who}, ApproveOptions{
		Adapters:     useAdapters,
		Role:         role,
		MaySend:      rule.MaySend,
		Ticket:       opts.Where,
		Blob:         true,
		MaxBlobBytes: opts.MaxBlobBytes,
	})
	if err != nil {
		_ = e.spendStore.Abort(ctx, spendReceipt)
		e.auto.Release(handles)
		return fail(err)
	}
	if err := e.spendStore.Finalize(ctx, spendReceipt); err != nil {
		e.auto.Release(handles)
		return fail(err)
	}

	e.auto.SetOutstanding(req.Agent, OutstandingGrant{
		Fingerprint: req.Hash,
		GrantID:     res["grant_id"].(string),
		ExpiresAt:   res["expires_at"].(string),
	})
	sumMap := res["adapters"].(map[string]map[string]any)
	adNames := make([]string, 0, len(sumMap))
	for k := range sumMap {
		adNames = append(adNames, k)
	}
	sort.Strings(adNames)
	var whereAny any = nil
	if opts.Where != "" {
		whereAny = opts.Where
	}
	e.auto.Audit(map[string]any{
		"at":          nowISO,
		"agent":       req.Agent,
		"source":      who.Source,
		"id":          who.ID,
		"adapters":    adNames,
		"fingerprint": req.Hash,
		"rule":        rule.Index,
		"where":       whereAny,
		"grant_id":    res["grant_id"],
	})
	attemptOK := cloneMap(log)
	attemptOK["outcome"] = "approved"
	attemptOK["rule"] = rule.Index
	e.auto.Attempt(attemptOK)

	res["auto"] = map[string]any{
		"rule":       rule.Index,
		"identity":   who,
		"where":      whereAny,
		"used_today": e.auto.UsedToday(rule.ID, req.Agent),
		"limit":      rule.MaxPerDay,
	}
	return res, nil
}

// AutoStatus summarizes standing rules, daily usage, uncovered agents, and recent audits.
func (e *Enroller) AutoStatus(ctx context.Context) (map[string]any, error) {
	now := e.now().UTC()
	reg, _ := e.router.RawConfig["registry"].(map[string]any)
	var rawRules []map[string]any
	var approvers []string
	if reg != nil {
		approvers = toAnySliceStrings(reg["approvers"])
		if list, ok := reg["auto_approve"].([]any); ok {
			for _, item := range list {
				if m, ok := item.(map[string]any); ok {
					rawRules = append(rawRules, m)
				}
			}
		} else if ml, ok := reg["auto_approve"].([]map[string]any); ok {
			rawRules = ml
		}
	}
	if err := ValidateRules(rawRules, now); err != nil {
		return nil, err
	}
	rules := make([]NormalizedRule, len(rawRules))
	for i, r := range rawRules {
		rules[i] = NormalizeRule(r, i)
	}

	known := map[string]map[string]struct{}{}
	see := func(agent, via string) {
		if known[agent] == nil {
			known[agent] = map[string]struct{}{}
		}
		known[agent][via] = struct{}{}
	}
	if agents, _ := reg["agents"].(map[string]any); agents != nil {
		for id, rawEntry := range agents {
			if id == e.router.Self || slices.Contains(approvers, id) {
				continue
			}
			em, _ := rawEntry.(map[string]any)
			if em["kind"] != "person" {
				see(id, "registry")
			}
		}
	}
	if reqs, err := e.Requests(ctx); err == nil {
		for _, r := range reqs {
			see(r.Agent, "request on the bus")
		}
	}
	attempts := e.auto.RecentAttempts(200)
	for _, a := range attempts {
		if ag, ok := a["agent"].(string); ok && ag != "" {
			see(ag, "recent attempt")
		}
	}

	uncovered := []map[string]any{}
	knownAgents := make([]string, 0, len(known))
	for a := range known {
		knownAgents = append(knownAgents, a)
	}
	sort.Strings(knownAgents)
	for _, a := range knownAgents {
		covered := false
		for _, r := range rules {
			if GlobMatch(r.Agent, a) {
				covered = true
				break
			}
		}
		if !covered {
			via := make([]string, 0, len(known[a]))
			for v := range known[a] {
				via = append(via, v)
			}
			sort.Strings(via)
			uncovered = append(uncovered, map[string]any{"agent": a, "seen_as": via})
		}
	}

	ruleRows := make([]map[string]any, len(rules))
	for i, r := range rules {
		idStrs := make([]string, len(r.Identities))
		for j, id := range r.Identities {
			idStrs[j] = id.Source + ":" + id.ID
		}
		coversKnown := []string{}
		for _, a := range knownAgents {
			if GlobMatch(r.Agent, a) {
				coversKnown = append(coversKnown, a)
			}
		}
		var expStr any = nil
		expired := false
		if r.ExpiresUnixNano != nil {
			expStr = time.UnixMilli(*r.ExpiresUnixNano).UTC().Format("2006-01-02T15:04:05.000Z")
			expired = now.UnixMilli() > *r.ExpiresUnixNano
		}
		ruleRows[i] = map[string]any{
			"index":             r.Index,
			"agent":             r.Agent,
			"identities":        idStrs,
			"adapters":          r.Adapters,
			"role":              r.Role,
			"may_send":          r.MaySend,
			"ticket_pattern":    r.TicketPattern,
			"channel":           r.Channel,
			"max_age_s":         r.MaxAgeS,
			"max_per_day":       r.MaxPerDay,
			"max_total_per_day": r.MaxTotalPerDay,
			"expires":           expStr,
			"expired":           expired,
			"used_today":        e.auto.UsedTodayByRule(r.ID),
			"covers_known":      coversKnown,
		}
	}

	refusals := []map[string]any{}
	for _, a := range attempts {
		if a["outcome"] != "approved" {
			refusals = append(refusals, a)
		}
	}
	if len(refusals) > 20 {
		refusals = refusals[len(refusals)-20:]
	}

	return map[string]any{
		"paused":         e.auto.Paused(),
		"env_off":        strings.EqualFold(e.envGet("AGENT_BUS_ENROLL_AUTO"), "off"),
		"rules":          ruleRows,
		"uncovered":      uncovered,
		"last_approvals": e.auto.LastAudit(20),
		"last_releases":  e.auto.LastReleases(20),
		"last_refusals":  refusals,
	}, nil
}

// AutoRelease clears a standing-approval single-live-grant hold for agent.
func (e *Enroller) AutoRelease(agent string) (map[string]any, error) {
	self, err := e.guardApprover()
	if err != nil {
		return nil, err
	}
	if !envelope.AgentRe.MatchString(agent) {
		return nil, buserr.New("bad_agent", "name the agent whose standing-approval hold to release")
	}
	held := e.auto.ClearOutstanding(agent)
	if held == nil {
		return map[string]any{"agent": agent, "released": nil}, nil
	}
	at := e.now().UTC().Format("2006-01-02T15:04:05.000Z")
	e.auto.LogRelease(map[string]any{
		"at":               at,
		"agent":            agent,
		"grant_id":         held.GrantID,
		"fingerprint":      held.Fingerprint,
		"grant_expires_at": held.ExpiresAt,
		"released_by":      self,
	})
	e.emit("enroll.auto_released", map[string]any{
		"agent":       agent,
		"released_by": self,
		"grant_id":    held.GrantID,
		"fingerprint": held.Fingerprint,
	}, self)
	return map[string]any{
		"agent": agent,
		"released": map[string]any{
			"grant_id":    held.GrantID,
			"fingerprint": held.Fingerprint,
			"expires_at":  held.ExpiresAt,
		},
		"by": self,
		"at": at,
	}, nil
}

// SetAutoPaused flips the standing-approval kill switch (resuming requires an approver).
func (e *Enroller) SetAutoPaused(on bool) (map[string]any, error) {
	if !on {
		if _, err := e.guardApprover(); err != nil {
			return nil, err
		}
	}
	if err := e.auto.SetPaused(on); err != nil {
		return nil, err
	}
	paused := e.auto.Paused()
	e.emit("enroll.auto_paused", map[string]any{"paused": paused}, e.router.Self)
	return map[string]any{"paused": paused}, nil
}

// AcceptOptions configures Enroller.Accept.
type AcceptOptions struct {
	Blob        *string
	ApproverKey string
}

// Accept locates a pending grant on the bus (or from Blob), verifies signature & bindings,
// installs credentials cleanly into the store, updates local user config & registry entry, and sends ACK.
func (e *Enroller) Accept(ctx context.Context, opts AcceptOptions) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.LastNotice = nil

	self, err := e.needSelf()
	if err != nil {
		return nil, err
	}
	pending := e.readPending(self)
	if opts.Blob != nil {
		body, err := DecodeGrant(*opts.Blob)
		if err != nil {
			if be, ok := buserr.AsBusError(err); ok {
				e.emit("enroll.refused", map[string]any{"stage": "accept_blob", "code": be.Code, "agent": self}, self)
			}
			return nil, err
		}
		var header map[string]any
		if json.Unmarshal([]byte(body.H), &header) != nil || header == nil {
			return nil, buserr.New("grant_malformed", "the grant is not in the expected form")
		}
		approver, _ := header["approver"].(string)
		bodyJSON, _ := json.Marshal(body)
		synth := &envelope.Envelope{From: approver, Body: string(bodyJSON)}
		res, openErr := e.openGrant(ctx, synth, true, pending, opts.ApproverKey)
		if openErr != nil {
			if be, ok := buserr.AsBusError(openErr); ok {
				e.emit("enroll.refused", map[string]any{"stage": "accept_blob", "code": be.Code, "agent": self}, self)
			}
			return nil, openErr
		}
		return res, nil
	}

	rcv, err := e.router.Receive(ctx, router.ReceiveFilter{})
	if err != nil {
		return nil, err
	}
	var notices []router.InboxItem
	var grants []router.InboxItem
	for _, m := range rcv.Messages {
		if m.Envelope == nil || m.Envelope.Marker != "ENROLL-GRANT" {
			continue
		}
		if n := NoticeOf(m.Envelope); n != nil {
			notices = append(notices, m)
		} else {
			grants = append(grants, m)
		}
	}
	if len(notices) > 0 {
		lastItem := notices[len(notices)-1]
		n := NoticeOf(lastItem.Envelope)
		var wherePtr, expPtr *string
		if w, ok := n["where"].(string); ok && w != "" {
			wherePtr = &w
		}
		if ex, ok := n["expires_at"].(string); ok && ex != "" {
			expPtr = &ex
		}
		e.LastNotice = &LastNoticeInfo{
			Approver:  lastItem.Envelope.From,
			Where:     wherePtr,
			ExpiresAt: expPtr,
		}
		_ = e.router.MarkHandled(ctx, notices, "accepted")
	}
	if len(grants) == 0 {
		if pending == nil {
			return nil, buserr.New("no_pending_request", "there is no enrollment request from this agent: run `agent-bus enroll request --to <approver>` first")
		}
		return nil, nil
	}

	var refused []map[string]any
	var lastErr *buserr.BusError
	for _, g := range grants {
		joined, openErr := e.openGrant(ctx, g.Envelope, false, pending, opts.ApproverKey)
		if openErr == nil {
			_ = e.router.MarkHandled(ctx, []router.InboxItem{g}, "accepted")
			return joined, nil
		}
		be, ok := buserr.AsBusError(openErr)
		if !ok || e.readJSON(e.p("transactions", self+".json")) != nil {
			return nil, openErr
		}
		lastErr = be
		refused = append(refused, map[string]any{"id": g.Envelope.ID, "code": be.Code})
		e.emit("enroll.refused", map[string]any{"stage": "accept", "code": be.Code, "agent": self, "message_id": g.Envelope.ID}, self)
		_ = e.router.MarkHandled(ctx, []router.InboxItem{g}, "rejected:"+be.Code)
	}
	return nil, buserr.New(lastErr.Code, lastErr.Message, map[string]any{"refused": refused})
}

func (e *Enroller) openGrant(ctx context.Context, env *envelope.Envelope, fromBlob bool, pending map[string]any, explicitKey string) (map[string]any, error) {
	self := e.router.Self
	malformed := func(why string) error {
		msg := "the grant is not in the expected form"
		if why != "" {
			msg += ": " + why
		}
		return buserr.New("grant_malformed", msg)
	}
	var body GrantBlob
	if err := json.Unmarshal([]byte(env.Body), &body); err != nil || body.V != 2 || body.H == "" || len(body.Sig) != 128 || !hexRe.MatchString(body.Sig) {
		return nil, malformed("")
	}
	var hdr map[string]any
	if err := json.Unmarshal([]byte(body.H), &hdr); err != nil || hdr == nil {
		return nil, malformed("")
	}
	hv, _ := toStrictInt(hdr["v"])
	grantID, _ := hdr["grant_id"].(string)
	hAgent, _ := hdr["agent"].(string)
	hApprover, _ := hdr["approver"].(string)
	hApproverKey, _ := hdr["approver_key"].(string)
	hFingerprint, _ := hdr["fingerprint"].(string)
	hReqID, _ := hdr["request_id"].(string)
	hIssued, _ := hdr["issued_at"].(string)
	hExpires, _ := hdr["expires_at"].(string)
	hAdapters, okAd := toStringSliceChecked(hdr["adapters"])

	issuedTime, iErr := parseExpiresTime(hIssued)
	expiresTime, eErr := parseExpiresTime(hExpires)
	if hv != 2 || !reqIDRe.MatchString(grantID) || hAgent == "" || !envelope.AgentRe.MatchString(hApprover) ||
		len(hApproverKey) != 64 || !hexRe.MatchString(hApproverKey) ||
		len(hFingerprint) != 64 || !hexRe.MatchString(hFingerprint) ||
		hReqID == "" || iErr != nil || eErr != nil || !okAd {
		return nil, malformed("")
	}
	issuedBy, ibErr := ParseIssuerProof(hdr["issued_by"])
	if ibErr != nil {
		return nil, malformed("issued_by")
	}

	txFile := e.p("transactions", self+".json")
	tx := e.readJSON(txFile)
	canonBody, _ := json.Marshal(body)
	h := sha256.New()
	h.Write([]byte(body.H))
	h.Write(canonBody)
	digest := hex.EncodeToString(h.Sum(nil))
	if tx != nil && tx["digest"] != digest {
		return nil, buserr.New("enrollment_in_progress", "only the same verified grant can resume this transaction")
	}
	if tx != nil {
		if resMap, ok := tx["result"].(map[string]any); ok && resMap != nil {
			e.completeAccept(ctx, self, grantID, txFile)
			return resMap, nil
		}
	}
	if e.isUsed(self, grantID) {
		return nil, buserr.New("grant_replayed", "this grant was already used")
	}
	if pending == nil {
		return nil, buserr.New("no_pending_request", "there is no enrollment request from this agent")
	}
	if hAgent != self || hFingerprint != pending["hash"] || hReqID != pending["request_id"] {
		return nil, buserr.New("grant_wrong_recipient", "this grant is not for this agent and key")
	}
	if env.From != hApprover || hApprover != pending["to"] {
		return nil, buserr.New("grant_not_from_approver", fmt.Sprintf("the grant did not come from %v, the approver this agent asked", pending["to"]))
	}

	trustedKeys, err := e.trustedApproverKeys(hApprover, pending, explicitKey)
	if err != nil {
		return nil, err
	}
	if len(trustedKeys) == 0 {
		return nil, buserr.New("approver_key_missing",
			fmt.Sprintf("no trusted signing key is configured for approver %s: configure enroll.approver_keys.%s or pass --approver-key", hApprover, hApprover))
	}
	if !slices.Contains(trustedKeys, hApproverKey) {
		return nil, buserr.New("grant_untrusted_signer", fmt.Sprintf("the grant was signed by an untrusted key for %s", hApprover))
	}
	sealed := crypto.SealedGrant{EPK: body.EPK, Nonce: body.Nonce, CT: body.CT, Tag: body.Tag}
	if !crypto.VerifyGrant(hApproverKey, body.H, sealed, body.Sig) {
		return nil, buserr.New("grant_bad_signature", "the enrollment grant signature failed verification")
	}

	now := e.now().UTC()
	if expiresTime.Sub(issuedTime) > crypto.GrantLifetimeS*time.Second || issuedTime.After(now.Add(SkewWindow)) {
		return nil, malformed("")
	}
	if !now.Before(expiresTime) && tx == nil {
		return nil, buserr.New("grant_expired", "this grant has expired: ask the approver to approve again")
	}
	if err := e.verifyIssuerAuthority(ctx, issuedBy); err != nil {
		return nil, err
	}

	privPEM, ok, err := e.store.Get("enroll-key/" + self)
	if err != nil || !ok || privPEM == "" {
		return nil, buserr.New("no_private_key", "the private key for this request is not in the credential store")
	}
	secrets.RegisterSecret(privPEM)
	pt, err := crypto.OpenEnroll(privPEM, body.H, sealed)
	if err != nil {
		return nil, err
	}
	secrets.RegisterSecret(string(pt))

	var bundle map[string]any
	if json.Unmarshal(pt, &bundle) != nil || bundle == nil {
		return nil, malformed("")
	}
	if tx == nil && e.spendStore != nil {
		receipt, claimErr := e.spendStore.ClaimOnce(ctx, "grant:"+grantID, self)
		if claimErr != nil {
			return nil, claimErr
		}
		res, applyErr := e.applyGrant(ctx, bundle, hApprover, grantID, hAdapters, env.ID, fromBlob, txFile, digest)
		if applyErr != nil {
			_ = e.spendStore.Abort(ctx, receipt)
			return nil, applyErr
		}
		if finErr := e.spendStore.Finalize(ctx, receipt); finErr != nil {
			return nil, finErr
		}
		return res, nil
	}
	return e.applyGrant(ctx, bundle, hApprover, grantID, hAdapters, env.ID, fromBlob, txFile, digest)
}

func (e *Enroller) completeAccept(ctx context.Context, self, grantID, txFile string) {
	if !e.isUsed(self, grantID) {
		_ = e.markUsed(self, grantID)
	}
	_ = e.store.Delete("enroll-key/" + self)
	if e.router.State != nil {
		_ = e.router.State.SetEnrollPending(ctx, self, false)
	}
	_ = os.Remove(e.p("pending", self+".json"))
	_ = os.Remove(txFile)
}

type acceptPlan struct {
	Type        string
	Spec        []adapters.CredentialSpec
	Credentials map[string]string
	Config      map[string]any
}

func (e *Enroller) applyGrant(ctx context.Context, bundle map[string]any, approver, grantID string, hdrAdapters []string, envID string, fromBlob bool, txFile, digest string) (map[string]any, error) {
	self := e.router.Self
	malformed := func(why string) error {
		msg := "the grant is not in the expected form"
		if why != "" {
			msg += ": " + why
		}
		return buserr.New("grant_malformed", msg)
	}
	bv, okV := toStrictInt(bundle["v"])
	bAdapters, okAd := bundle["adapters"].(map[string]any)
	if !okV || bv != 1 || bundle["agent"] != self || bundle["approver"] != approver || !okAd || bAdapters == nil {
		return nil, malformed("")
	}
	bundleNames := make([]string, 0, len(bAdapters))
	for k := range bAdapters {
		bundleNames = append(bundleNames, k)
	}
	sort.Strings(bundleNames)
	sortedHdr := slices.Clone(hdrAdapters)
	sort.Strings(sortedHdr)
	if !slices.Equal(bundleNames, sortedHdr) {
		return nil, malformed("adapters differ from the signed header")
	}
	role := ""
	var roleAny any = nil
	if bundle["role"] != nil {
		rs, ok := bundle["role"].(string)
		if !ok || !envelope.AgentRe.MatchString(rs) {
			return nil, malformed("role")
		}
		role = rs
		roleAny = rs
	}

	plans := make(map[string]acceptPlan, len(bundleNames))
	for _, name := range bundleNames {
		aMap, ok := bAdapters[name].(map[string]any)
		if !envelope.AdapterNameRe.MatchString(name) || !ok || aMap == nil {
			return nil, malformed("adapter " + name)
		}
		adType, okT := aMap["type"].(string)
		credsMap, okC := aMap["credentials"].(map[string]any)
		if !okT || !okC || credsMap == nil {
			return nil, malformed("adapter " + name)
		}
		if e.adapterFactory == nil {
			return nil, buserr.New("bad_config", "enroller requires AdapterFactory to apply grant for "+name)
		}
		ad, err := e.adapterFactory(name, adType, self)
		if err != nil {
			return nil, err
		}
		spec := ad.CredentialSpec()
		if err := CheckCredentialSpec(spec, name); err != nil {
			return nil, err
		}
		cleanCreds := make(map[string]string, len(credsMap))
		for k, rv := range credsMap {
			vs, okStr := rv.(string)
			idx := slices.IndexFunc(spec, func(c adapters.CredentialSpec) bool { return c.Name == k })
			if !credNameRe.MatchString(k) || idx < 0 || !okStr || vs == "" || len(vs) > MaxCredBytes {
				return nil, malformed(fmt.Sprintf("credential %s of %s", k, name))
			}
			registerCredentialSecret(vs, spec[idx], self)
			cleanCreds[k] = vs
		}
		for _, c := range spec {
			if c.Required && cleanCreds[c.Name] == "" {
				return nil, malformed(fmt.Sprintf("%s lacks the required %s", name, c.Name))
			}
		}
		adCfg, _ := aMap["config"].(map[string]any)
		if adCfg == nil {
			adCfg = map[string]any{}
		}
		enrolledCfg, err := ad.OnEnroll(self, adCfg)
		if err != nil {
			return nil, err
		}
		if enrolledCfg == nil {
			return nil, buserr.New("bad_adapter", name+".OnEnroll() returned nil config")
		}
		plans[name] = acceptPlan{
			Type:        adType,
			Spec:        spec,
			Credentials: cleanCreds,
			Config:      enrolledCfg,
		}
	}

	bReg, _ := bundle["registry"].(map[string]any)
	bAgents, _ := bReg["agents"].(map[string]any)
	if bAgents == nil {
		return nil, malformed("registry")
	}
	if _, ok := bAgents[self].(map[string]any); !ok {
		return nil, malformed("registry")
	}

	if err := e.writeJSON(txFile, map[string]any{"digest": digest}); err != nil {
		return nil, err
	}
	stored := []map[string]any{}
	for _, name := range bundleNames {
		p := plans[name]
		credKeys := make([]string, 0, len(p.Credentials))
		for k := range p.Credentials {
			credKeys = append(credKeys, k)
		}
		sort.Strings(credKeys)
		for _, k := range credKeys {
			if err := e.store.Set(name+"/"+k, p.Credentials[k]); err != nil {
				return nil, err
			}
			envName := ""
			for _, s := range p.Spec {
				if s.Name == k {
					envName = s.Env
					break
				}
			}
			stored = append(stored, map[string]any{"adapter": name, "name": k, "env": envName})
		}
	}

	if err := e.writeUserConfig(self, plans); err != nil {
		return nil, err
	}
	if err := e.writeAcceptedRegistry(self, role, bAgents, approver); err != nil {
		return nil, err
	}

	notes := []string{}
	if fromBlob {
		notes = append(notes, fmt.Sprintf("no ACK was sent over the bus: tell %s you have joined", approver))
	} else {
		_, ackErr := e.router.Send(ctx, router.SendRequest{
			From:         self,
			To:           approver,
			SubmissionID: "enroll-ack-" + grantID,
			Marker:       "ACK",
			Subject:      self + " enrolled",
			Thread:       "enroll-" + self,
			ReplyTo:      &envID,
		})
		if ackErr != nil {
			notes = append(notes, fmt.Sprintf("enrolled, but the ACK to %s was not sent: %v", approver, ackErr))
		}
	}

	res := map[string]any{
		"agent":    self,
		"approver": approver,
		"role":     roleAny,
		"adapters": bundleNames,
		"stored":   stored,
		"config":   e.userConfigPath,
		"registry": e.registryPath,
		"store":    e.store.Describe(),
		"steps":    []string{},
		"notes":    notes,
	}
	_ = e.writeJSON(txFile, map[string]any{"digest": digest, "result": res})
	e.completeAccept(ctx, self, grantID, txFile)
	e.emit("enroll.accepted", map[string]any{
		"agent":    self,
		"approver": approver,
		"grant_id": grantID,
		"role":     roleAny,
		"adapters": bundleNames,
	}, self)
	return res, nil
}

func (e *Enroller) writeUserConfig(self string, plans map[string]acceptPlan) error {
	if e.userConfigPath == "" {
		return buserr.New("no_config_path", "there is no user config file to write")
	}
	cfg := e.readJSON(e.userConfigPath)
	if cfg == nil {
		cfg = map[string]any{}
	}
	cfg["agent"] = self
	routes := toAnySliceStrings(cfg["routes"])
	if len(routes) == 0 {
		routes = []string{"local"}
	}
	adsMap, _ := cfg["adapters"].(map[string]any)
	if adsMap == nil {
		adsMap = map[string]any{}
	}
	for name, p := range plans {
		if !slices.Contains(routes, name) {
			routes = append(routes, name)
		}
		existingAd, _ := adsMap[name].(map[string]any)
		merged := cloneMap(existingAd)
		merged["type"] = p.Type
		for k, v := range p.Config {
			merged[k] = v
		}
		adsMap[name] = merged
		if memAds, _ := e.router.RawConfig["adapters"].(map[string]any); memAds != nil {
			memAds[name] = cloneMap(merged)
		} else {
			e.router.RawConfig["adapters"] = map[string]any{name: cloneMap(merged)}
		}
		if !slices.Contains(e.router.Routes, name) {
			e.router.Routes = append(e.router.Routes, name)
		}
	}
	cfg["routes"] = routes
	cfg["adapters"] = adsMap
	e.router.RawConfig["agent"] = self
	return e.writeJSON(e.userConfigPath, cfg)
}

func (e *Enroller) writeAcceptedRegistry(self, role string, agents map[string]any, approver string) error {
	apply := func(agMap, rlMap map[string]any) {
		if selfEntry, ok := agents[self].(map[string]any); ok && selfEntry != nil {
			agMap[self] = pickEntry(selfEntry)
		}
		if approver != "" && envelope.AgentRe.MatchString(approver) && approver != self {
			if _, known := agMap[approver]; !known {
				if appEntry, ok := agents[approver].(map[string]any); ok && appEntry != nil {
					agMap[approver] = pickEntry(appEntry)
				}
			}
		}
		if role != "" {
			cur := toAnySliceStrings(rlMap[role])
			if !slices.Contains(cur, self) {
				rlMap[role] = append(cur, self)
			}
		}
	}
	memReg := e.ensureMemRegistry()
	apply(memReg["agents"].(map[string]any), memReg["roles"].(map[string]any))
	if e.registryPath != "" {
		return e.editRegistryFile(apply)
	}
	return nil
}

// Revoke removes an agent's registry access and produces provider credential rotation guidance.
func (e *Enroller) Revoke(agent string) (map[string]any, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	self, err := e.guardApprover()
	if err != nil {
		return nil, err
	}
	if !envelope.AgentRe.MatchString(agent) {
		return nil, buserr.New("bad_agent", "name the agent to revoke")
	}
	if agent == self {
		return nil, buserr.New("self_revoke", "an approver cannot revoke itself")
	}
	holders := e.holders()
	held, hasHeld := holders[agent].(map[string]any)
	reg := e.ensureMemRegistry()
	agentsMap := reg["agents"].(map[string]any)
	rolesMap := reg["roles"].(map[string]any)
	if !hasHeld && agentsMap[agent] == nil {
		return nil, buserr.New("unknown_agent", fmt.Sprintf("%s is not in the registry and holds no recorded grant", agent))
	}
	if e.router.IsApproverFor(agent) {
		return nil, buserr.New("is_approver", agent+" is an approver: remove it from registry.approvers first")
	}

	inFile := false
	if e.registryPath != "" {
		if rf := e.readJSON(e.registryPath); rf != nil {
			if fa, _ := rf["agents"].(map[string]any); fa != nil && fa[agent] != nil {
				inFile = true
			}
		}
		_ = e.editRegistryFile(func(ag, rl map[string]any) {
			delete(ag, agent)
			for r := range rl {
				rl[r] = withoutStr(toAnySliceStrings(rl[r]), agent)
			}
		})
	}
	delete(agentsMap, agent)
	for r := range rolesMap {
		rolesMap[r] = withoutStr(toAnySliceStrings(rolesMap[r]), agent)
	}
	delete(holders, agent)
	_ = e.writeJSON(e.p("holders.json"), holders)
	e.auto.ClearOutstanding(agent)

	var names []string
	var heldAds map[string]any
	if hasHeld {
		heldAds, _ = held["adapters"].(map[string]any)
		for k := range heldAds {
			names = append(names, k)
		}
		sort.Strings(names)
	} else {
		for k := range e.router.Adapters {
			names = append(names, k)
		}
		sort.Strings(names)
	}
	approvers := toAnySliceStrings(reg["approvers"])
	outAds := make(map[string]any, len(names))
	rotateSummary := make(map[string]any, len(names))
	for _, name := range names {
		ad := e.router.Adapters[name]
		if ad == nil && e.adapterFactory != nil {
			adType := name
			if adsCfg, _ := e.router.RawConfig["adapters"].(map[string]any); adsCfg != nil {
				if rc, _ := adsCfg[name].(map[string]any); rc != nil {
					if ts, ok := rc["type"].(string); ok && ts != "" {
						adType = ts
					}
				}
			}
			ad, _ = e.adapterFactory(name, adType, self)
		}
		if ad == nil {
			return nil, buserr.New("unknown_adapter", "adapter unavailable for revoke: "+name)
		}
		guidance, err := ad.Revoke(agent)
		if err != nil {
			return nil, err
		}
		var stillHold []string
		for id, rawH := range holders {
			hm, _ := rawH.(map[string]any)
			ha, _ := hm["adapters"].(map[string]any)
			if ha != nil && ha[name] != nil {
				stillHold = append(stillHold, id)
			}
		}
		allHolders := dedupeStrings(append(slices.Clone(approvers), stillHold...))
		var adNotes []string
		var rotate []string
		if guidance != nil {
			rotate = guidance.Rotate
			adNotes = append(adNotes, guidance.Notes...)
		}
		if heldAds != nil {
			if hm, _ := heldAds[name].(map[string]any); hm != nil {
				if minted := toAnySliceStrings(hm["minted"]); len(minted) > 0 {
					adNotes = append(adNotes, fmt.Sprintf("%s held credentials minted for it (%s): revoke them at the provider", agent, strings.Join(minted, ", ")))
				}
			}
		}
		if rotate == nil {
			rotate = []string{}
		}
		if adNotes == nil {
			adNotes = []string{}
		}
		outAds[name] = map[string]any{
			"holders": allHolders,
			"rotate":  rotate,
			"notes":   adNotes,
		}
		rotateSummary[name] = rotate
	}
	notes := []string{}
	if !inFile && e.registryPath != "" {
		notes = append(notes, fmt.Sprintf("%s is not in %s: it comes from another config file, so remove it there too", agent, e.registryPath))
	}
	e.emit("enroll.revoked", map[string]any{
		"agent":      agent,
		"revoked_by": self,
		"adapters":   names,
		"rotate":     rotateSummary,
	}, self)
	return map[string]any{
		"agent":      agent,
		"revoked_at": e.now().UTC().Format("2006-01-02T15:04:05.000Z"),
		"adapters":   outAds,
		"notes":      notes,
	}, nil
}

// Status returns non-secret enrollment summary details for `status`.
func (e *Enroller) Status() map[string]any {
	var pending any = nil
	if e.router.Self != "" {
		if p := e.readPending(e.router.Self); p != nil {
			pending = map[string]any{
				"to":          p["to"],
				"fingerprint": p["words"],
				"expires_at":  p["expires_at"],
			}
		}
	}
	reg, _ := e.router.RawConfig["registry"].(map[string]any)
	approverCount := 0
	if reg != nil {
		approverCount = len(toAnySliceStrings(reg["approvers"]))
	}
	holders := e.holders()
	enrolled := make([]string, 0, len(holders))
	for k := range holders {
		enrolled = append(enrolled, k)
	}
	sort.Strings(enrolled)
	return map[string]any{
		"pending":   pending,
		"approvers": approverCount,
		"enrolled":  enrolled,
		"store":     e.store.Describe(),
	}
}

// CredentialEnv returns environment variables populated from stored adapter credentials.
func (e *Enroller) CredentialEnv() (map[string]string, error) {
	out := map[string]string{}
	for name, ad := range e.router.Adapters {
		spec := ad.CredentialSpec()
		if err := CheckCredentialSpec(spec, name); err != nil {
			return nil, err
		}
		for _, c := range spec {
			if e.envGet(c.Env) != "" {
				continue
			}
			val, ok, err := e.store.Get(name + "/" + c.Name)
			if err != nil {
				return nil, err
			}
			if ok && val != "" {
				out[c.Env] = val
				registerCredentialSecret(val, c, e.router.Self)
			}
		}
	}
	return out, nil
}

// CheckCredentialSpec validates an adapter's declared CredentialSpec slice.
func CheckCredentialSpec(spec []adapters.CredentialSpec, who string) error {
	seen := map[string]struct{}{}
	for _, c := range spec {
		if !credNameRe.MatchString(c.Name) {
			return buserr.New("bad_adapter", fmt.Sprintf("%s: bad credential name %s", who, c.Name))
		}
		if _, dup := seen[c.Name]; dup {
			return buserr.New("bad_adapter", fmt.Sprintf("%s: duplicate credential %s", who, c.Name))
		}
		seen[c.Name] = struct{}{}
		switch c.Kind {
		case "token", "key", "secret", "cert", "password", "tls", "other":
		default:
			return buserr.New("bad_adapter", fmt.Sprintf("%s: %s has invalid kind %s", who, c.Name, c.Kind))
		}
		if !envNameRe.MatchString(c.Env) {
			return buserr.New("bad_adapter", fmt.Sprintf("%s: %s has invalid env %s", who, c.Name, c.Env))
		}
		if c.Scope != "shared" && c.Scope != "per-agent" {
			return buserr.New("bad_adapter", fmt.Sprintf("%s: %s has invalid scope %s", who, c.Name, c.Scope))
		}
		if strings.TrimSpace(c.Description) == "" {
			return buserr.New("bad_adapter", fmt.Sprintf("%s: %s needs a description", who, c.Name))
		}
	}
	return nil
}

func (e *Enroller) credLookup(adapterName string, spec []adapters.CredentialSpec) func(name string) string {
	return func(name string) string {
		for _, c := range spec {
			if c.Name == name && c.Env != "" {
				if v := e.envGet(c.Env); v != "" {
					return v
				}
			}
		}
		v, ok, _ := e.store.Get(adapterName + "/" + name)
		if ok {
			return v
		}
		return ""
	}
}

func (e *Enroller) ensureMemRegistry() map[string]any {
	reg, _ := e.router.RawConfig["registry"].(map[string]any)
	if reg == nil {
		reg = map[string]any{}
		e.router.RawConfig["registry"] = reg
	}
	if _, ok := reg["agents"].(map[string]any); !ok {
		reg["agents"] = map[string]any{}
	}
	if _, ok := reg["roles"].(map[string]any); !ok {
		reg["roles"] = map[string]any{}
	}
	return reg
}

func (e *Enroller) editRegistryFile(fn func(agents, roles map[string]any)) error {
	if e.registryPath == "" {
		return buserr.New("no_registry_file", "there is no registry file to write")
	}
	reg := e.readJSON(e.registryPath)
	if reg == nil {
		reg = map[string]any{}
	}
	ag, _ := reg["agents"].(map[string]any)
	if ag == nil {
		ag = map[string]any{}
		reg["agents"] = ag
	}
	rl, _ := reg["roles"].(map[string]any)
	if rl == nil {
		rl = map[string]any{}
		reg["roles"] = rl
	}
	fn(ag, rl)
	return e.writeJSON(e.registryPath, reg)
}

func pickEntry(entry map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range entryKeys {
		if v, exists := entry[k]; exists && v != nil {
			out[k] = v
		}
	}
	return out
}

func cloneMap(in map[string]any) map[string]any {
	if in == nil {
		return map[string]any{}
	}
	b, _ := json.Marshal(in)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		return map[string]any{}
	}
	return out
}

func dedupeStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func withoutStr(in []string, drop string) []string {
	var out []string
	for _, s := range in {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

func toAnySliceStrings(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return slices.Clone(v)
	case []any:
		var out []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if v != "" {
			return []string{v}
		}
	}
	return nil
}
