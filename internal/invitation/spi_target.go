package invitation

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

const (
	// InviteTargetContract is the Harness SPI contract implemented by broker-side invitation targets.
	InviteTargetContract = "ade/invite-target@1"
	// InviteTargetContractVersion is the semver implemented by this provider.
	InviteTargetContractVersion = "1.0.0"
	// AgentMessagingTargetContract identifies the Agent Bus messaging target.
	AgentMessagingTargetContract = "agent-messaging@1"
)

// PrincipalRef mirrors ADE's canonical immutable (issuer, subject) address.
type PrincipalRef struct {
	Issuer        string `json:"issuer"`
	Subject       string `json:"subject"`
	DisplayHandle string `json:"displayHandle,omitempty"`
}

// NormalizeIssuer canonicalizes issuer URLs/identifiers (lowercase, trimmed, no trailing slash).
func NormalizeIssuer(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	return strings.TrimRight(s, "/")
}

// CanonicalKey returns the immutable lookup key ignoring mutable display handles.
func (p PrincipalRef) CanonicalKey() string {
	return NormalizeIssuer(p.Issuer) + "\x00" + strings.TrimSpace(p.Subject)
}

// Valid reports whether issuer and subject are both non-empty.
func (p PrincipalRef) Valid() bool {
	return NormalizeIssuer(p.Issuer) != "" && strings.TrimSpace(p.Subject) != ""
}

// TargetClaimDescriptor is the credential-free claim returned by `prepare-claim` and embedded in `SignedInviteEnvelope`.
type TargetClaimDescriptor struct {
	TargetContract string            `json:"targetContract"`
	Endpoint       string            `json:"endpoint"`
	TLSFingerprint string            `json:"tlsFingerprint,omitempty"`
	Namespace      string            `json:"namespace"`
	Room           string            `json:"room,omitempty"`
	ClaimID        string            `json:"claimId"`
	ScopeMetadata  map[string]string `json:"scopeMetadata,omitempty"`
	ExpiresAt      string            `json:"expiresAt"`
}

// WireAttestation matches the JSON object sent by ADE's `InviteTargetPort`.
type WireAttestation struct {
	Token           string       `json:"token"`
	Principal       PrincipalRef `json:"principal"`
	Audience        string       `json:"audience"`
	DevicePublicKey string       `json:"devicePublicKey"`
	Nonce           string       `json:"nonce"`
	IssuedAt        string       `json:"issuedAt"`
	ExpiresAt       string       `json:"expiresAt"`
}

// PrepareClaimParams is the typed input for `ade/invite-target@1::prepare-claim`.
type PrepareClaimParams struct {
	TargetContract string            `json:"targetContract"`
	Endpoint       string            `json:"endpoint"`
	Namespace      string            `json:"namespace"`
	Room           string            `json:"room,omitempty"`
	Recipient      PrincipalRef      `json:"recipient"`
	ScopeMetadata  map[string]string `json:"scopeMetadata,omitempty"`
	TTLSeconds     int64             `json:"ttlSeconds,omitempty"`
}

// RedeemClaimParams is the typed input for `ade/invite-target@1::redeem-claim` and `POST /v1/invite/redeem`.
type RedeemClaimParams struct {
	Claim        TargetClaimDescriptor `json:"claim"`
	Attestation  WireAttestation       `json:"attestation"`
	ProjectScope string                `json:"projectScope"`
}

// DirectConnectParams is the typed input for `ade/invite-target@1::direct-connect` and `POST /v1/invite/direct-connect`.
type DirectConnectParams struct {
	TargetContract string          `json:"targetContract"`
	Endpoint       string          `json:"endpoint"`
	TLSFingerprint string          `json:"tlsFingerprint,omitempty"`
	Namespace      string          `json:"namespace"`
	Room           string          `json:"room,omitempty"`
	Attestation    WireAttestation `json:"attestation"`
	ProjectScope   string          `json:"projectScope"`
}

// BoundInvitationConnection is the scoped, credential-reference-only result returned to ADE.
// Never contains raw broker passwords or private keys.
type BoundInvitationConnection struct {
	ConnectionID    string `json:"connectionId"`
	TargetContract  string `json:"targetContract"`
	Endpoint        string `json:"endpoint"`
	Namespace       string `json:"namespace"`
	Room            string `json:"room,omitempty"`
	OperatorAddress string `json:"operatorAddress"`
	CredentialRef   string `json:"credentialRef"`
	ProjectScope    string `json:"projectScope"`
}

// StoredClaim represents a broker-side pending one-use claim bound strictly to Recipient.
type StoredClaim struct {
	Inviter    PrincipalRef
	Descriptor TargetClaimDescriptor
	Recipient  PrincipalRef
	ExpiresAt  time.Time
	Redeemed   bool
}

// Check the route the recipient reviewed before spending the offer. Optional
// display metadata is never used to choose a destination or issue a grant.
func (s StoredClaim) matches(presented TargetClaimDescriptor, recipient PrincipalRef) bool {
	d := s.Descriptor
	return s.Recipient.CanonicalKey() == recipient.CanonicalKey() &&
		d.ClaimID == presented.ClaimID && d.TargetContract == presented.TargetContract &&
		d.Endpoint == presented.Endpoint && d.TLSFingerprint == presented.TLSFingerprint &&
		d.Namespace == presented.Namespace && d.Room == presented.Room &&
		d.ExpiresAt == presented.ExpiresAt
}

// ClaimStore persists and atomically consumes one-use broker claims.
type ClaimStore interface {
	Put(ctx context.Context, claim StoredClaim) error
	Consume(ctx context.Context, presented TargetClaimDescriptor, recipient PrincipalRef, now time.Time) (StoredClaim, error)
}

var (
	ErrClaimNotFound        = errors.New("claim not found")
	ErrClaimAlreadyRedeemed = errors.New("claim already redeemed")
	ErrClaimExpired         = errors.New("claim expired")
	ErrClaimRecipientDenied = errors.New("claim recipient mismatch")
)

// MemoryClaimStore is a concurrency-safe in-memory ClaimStore.
type MemoryClaimStore struct {
	mu     sync.Mutex
	claims map[string]StoredClaim
}

// NewMemoryClaimStore constructs an empty MemoryClaimStore.
func NewMemoryClaimStore() *MemoryClaimStore {
	return &MemoryClaimStore{claims: make(map[string]StoredClaim)}
}

func (s *MemoryClaimStore) Put(_ context.Context, claim StoredClaim) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	const limit = 4096
	if len(s.claims) >= limit {
		now := time.Now()
		for id, item := range s.claims {
			if !now.Before(item.ExpiresAt) {
				delete(s.claims, id)
			}
		}
		if len(s.claims) >= limit {
			return errors.New("claim capacity reached")
		}
	}
	s.claims[claim.Descriptor.ClaimID] = claim
	return nil
}

func (s *MemoryClaimStore) Consume(_ context.Context, presented TargetClaimDescriptor, recipient PrincipalRef, now time.Time) (StoredClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.claims[presented.ClaimID]
	if !ok {
		return StoredClaim{}, ErrClaimNotFound
	}
	if stored.Redeemed {
		return StoredClaim{}, ErrClaimAlreadyRedeemed
	}
	if !now.Before(stored.ExpiresAt) {
		return StoredClaim{}, ErrClaimExpired
	}
	if !stored.matches(presented, recipient) {
		return StoredClaim{}, ErrClaimRecipientDenied
	}
	stored.Redeemed = true
	s.claims[presented.ClaimID] = stored
	return stored, nil
}

// CredentialGrantRequest asks the broker to provision or bind a scoped operator credential for a verified principal.
type CredentialGrantRequest struct {
	Principal       PrincipalRef
	DevicePublicKey string
	Namespace       string
	Room            string
	ProjectScope    string
}

// CredentialGrantResult carries the provisioned operator address and opaque credential reference (never raw secrets).
type CredentialGrantResult struct {
	ConnectionID    string
	OperatorAddress string
	CredentialRef   string
}

// CredentialIssuer mints scoped, device-bound operator credentials on the Agent Bus broker.
type CredentialIssuer interface {
	IssueOperatorCredential(ctx context.Context, req CredentialGrantRequest) (CredentialGrantResult, error)
}

// DirectConnectPolicy authorizes Flow A (1-click direct connect without a prior invitation).
type DirectConnectPolicy interface {
	AuthorizeDirectConnect(ctx context.Context, principal PrincipalRef, namespace, room string) bool
}

// AllowlistDirectConnectPolicy authorizes an explicit set of canonical PrincipalRefs for direct connect.
type AllowlistDirectConnectPolicy struct {
	allowed map[string]struct{}
}

// NewAllowlistDirectConnectPolicy builds a fail-closed allowlist policy keyed by canonical (issuer, subject).
func NewAllowlistDirectConnectPolicy(principals ...PrincipalRef) *AllowlistDirectConnectPolicy {
	m := make(map[string]struct{}, len(principals))
	for _, p := range principals {
		if p.Valid() {
			m[p.CanonicalKey()] = struct{}{}
		}
	}
	return &AllowlistDirectConnectPolicy{allowed: m}
}

func (p *AllowlistDirectConnectPolicy) AuthorizeDirectConnect(_ context.Context, principal PrincipalRef, _, _ string) bool {
	if p == nil {
		return false
	}
	_, ok := p.allowed[principal.CanonicalKey()]
	return ok
}

// AnonymousInvitePolicy describes strict read-only NATS WebSocket permissions for anonymous
// connections. Anonymous users cannot publish or mutate anything; they may only subscribe to
// explicitly anonymously-available read-only resources (e.g. `ade.invite.<routingKey>`).
// Authenticated users retain their normal NATS/RBAC permissions unchanged.
type AnonymousInvitePolicy struct {
	Enabled          bool     `json:"enabled"`
	ReadOnly         bool     `json:"readOnly"`
	SubscribePattern string   `json:"subscribePattern"`
	AllowPublish     []string `json:"allowPublish"`
	AllowSubscribe   []string `json:"allowSubscribe"`
}

// AnonymousInviteGrants computes the strict read-only NATS subject permissions for an anonymous
// WebSocket subscriber listening on explicitly anonymous resources (`ade.invite.<routingKey>`).
// AllowPublish is always empty: anonymous clients cannot publish or send requests to any subject.
func AnonymousInviteGrants(routingKey string) AnonymousInvitePolicy {
	sub := "ade.invite.*"
	if trimmed := strings.TrimSpace(routingKey); trimmed != "" {
		sub = "ade.invite." + trimmed
	}
	return AnonymousInvitePolicy{
		Enabled:          true,
		ReadOnly:         true,
		SubscribePattern: "ade.invite.<routingKey>",
		AllowPublish:     []string{},
		AllowSubscribe:   []string{sub},
	}
}

// BrokerDiscoveryDocument is served at `GET /.well-known/agent-bus.json` for 1-click broker discovery.
type BrokerDiscoveryDocument struct {
	Contract          string                 `json:"contract"`
	TargetContract    string                 `json:"targetContract"`
	Endpoint          string                 `json:"endpoint"`
	NATSWebSocketURL  string                 `json:"natsWebSocketUrl,omitempty"`
	TLSFingerprint    string                 `json:"tlsFingerprint,omitempty"`
	SupportedIssuers  []string               `json:"supportedIssuers"`
	RedeemPath        string                 `json:"redeemPath"`
	DirectConnectPath string                 `json:"directConnectPath"`
	AnonymousInvite   *AnonymousInvitePolicy `json:"anonymousInvite,omitempty"`
}

// TargetServiceConfig configures the broker-side `ade/invite-target@1` service.
type TargetServiceConfig struct {
	BrokerEndpoint   string
	NATSWebSocketURL string
	AllowAnonymousWS bool
	TLSFingerprint   string
	SupportedIssuers []string
	Verifier         AttestationVerifier
	Claims           ClaimStore
	Issuer           CredentialIssuer
	DirectPolicy     DirectConnectPolicy
	NowFn            func() time.Time
}

// TargetService implements `ade/invite-target@1` (`target:agent-messaging@1`) for an Agent Bus broker.
type TargetService struct {
	cfg   TargetServiceConfig
	nowFn func() time.Time
}

// NewTargetService constructs a TargetService with fail-closed defaults.
func NewTargetService(cfg TargetServiceConfig) *TargetService {
	nowFn := cfg.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}
	return &TargetService{cfg: cfg, nowFn: nowFn}
}

// Discovery returns the public, credential-free broker discovery metadata.
func (s *TargetService) Discovery() BrokerDiscoveryDocument {
	var anon *AnonymousInvitePolicy
	if s.cfg.AllowAnonymousWS {
		p := AnonymousInviteGrants("")
		anon = &p
	}
	return BrokerDiscoveryDocument{
		Contract:          InviteTargetContract,
		TargetContract:    AgentMessagingTargetContract,
		Endpoint:          s.cfg.BrokerEndpoint,
		NATSWebSocketURL:  s.cfg.NATSWebSocketURL,
		TLSFingerprint:    s.cfg.TLSFingerprint,
		SupportedIssuers:  append([]string(nil), s.cfg.SupportedIssuers...),
		RedeemPath:        "/v1/invite/redeem",
		DirectConnectPath: "/v1/invite/direct-connect",
		AnonymousInvite:   anon,
	}
}

// PrepareClaim reserves a one-use, PrincipalRef-bound claim on the broker.
func (s *TargetService) PrepareClaim(ctx context.Context, params PrepareClaimParams) (TargetClaimDescriptor, *spi.WireError) {
	return s.prepareClaim(ctx, params, PrincipalRef{})
}

// The inviter comes only from a verified attestation, never from wire metadata.
func (s *TargetService) prepareClaim(ctx context.Context, params PrepareClaimParams, actor PrincipalRef) (TargetClaimDescriptor, *spi.WireError) {
	if s.cfg.Claims == nil {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrUnavailable, Message: "claim store unavailable"}
	}
	if !params.Recipient.Valid() {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: "recipient issuer and subject are required"}
	}
	if strings.TrimSpace(params.Namespace) == "" {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: "namespace is required"}
	}
	endpoint := strings.TrimSpace(params.Endpoint)
	if endpoint == "" {
		endpoint = s.cfg.BrokerEndpoint
	}
	if endpoint == "" {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: "broker endpoint is required"}
	}
	targetContract := strings.TrimSpace(params.TargetContract)
	if targetContract == "" {
		targetContract = AgentMessagingTargetContract
	}
	if targetContract != AgentMessagingTargetContract {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: fmt.Sprintf("unsupported targetContract %q", targetContract)}
	}
	ttl := params.TTLSeconds
	if ttl < 60 {
		ttl = 3600
	}
	claimID, err := randomHexID("claim", 16)
	if err != nil {
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInternal, Message: "failed to generate claim ID"}
	}
	expiresAt := s.nowFn().UTC().Add(time.Duration(ttl) * time.Second)
	desc := TargetClaimDescriptor{
		TargetContract: targetContract,
		Endpoint:       endpoint,
		TLSFingerprint: s.cfg.TLSFingerprint,
		Namespace:      strings.TrimSpace(params.Namespace),
		Room:           strings.TrimSpace(params.Room),
		ClaimID:        claimID,
		ScopeMetadata:  params.ScopeMetadata,
		ExpiresAt:      expiresAt.Format(time.RFC3339),
	}
	if err := s.cfg.Claims.Put(ctx, StoredClaim{
		Inviter:    actor,
		Descriptor: desc,
		Recipient:  params.Recipient,
		ExpiresAt:  expiresAt,
	}); err != nil {
		if errors.Is(err, ErrClaimRecipientDenied) {
			return TargetClaimDescriptor{}, &spi.WireError{Code: "DENIED", Message: "room invitation is not authorized"}
		}
		return TargetClaimDescriptor{}, &spi.WireError{Code: spi.ErrInternal, Message: "could not save invitation"}
	}
	return desc, nil
}

// RedeemClaim verifies the JWKS attestation, atomically consumes the one-use claim, and issues scoped operator credentials.
func (s *TargetService) RedeemClaim(ctx context.Context, params RedeemClaimParams) (BoundInvitationConnection, *spi.WireError) {
	return s.deliverClaim(ctx, deliveryParams{RedeemClaimParams: params}, false)
}

type deliveryParams struct {
	RedeemClaimParams
	RecoveryDigest string `json:"recoveryDigest,omitempty"`
	RecoveryToken  string `json:"recoveryToken,omitempty"`
}

func (s *TargetService) deliverClaim(ctx context.Context, params deliveryParams, recovering bool) (BoundInvitationConnection, *spi.WireError) {
	if s.cfg.Verifier == nil || s.cfg.Claims == nil || s.cfg.Issuer == nil {
		return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrUnavailable, Message: "target service is not fully configured"}
	}
	if strings.TrimSpace(params.Claim.ClaimID) == "" || strings.TrimSpace(params.ProjectScope) == "" {
		return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: "claimId and projectScope are required"}
	}
	claims, err := s.cfg.Verifier.Verify(ctx, params.Attestation.Token, s.cfg.BrokerEndpoint)
	if err != nil {
		return BoundInvitationConnection{}, &spi.WireError{Code: "UNAUTHORIZED", Message: err.Error()}
	}
	verifiedPrincipal := PrincipalRef{
		Issuer:        claims.Issuer,
		Subject:       claims.Subject,
		DisplayHandle: claims.DisplayHandle,
	}
	req := CredentialGrantRequest{
		Principal:       verifiedPrincipal,
		DevicePublicKey: claims.DevicePublicKey,
		Namespace:       params.Claim.Namespace,
		Room:            params.Claim.Room,
		ProjectScope:    strings.TrimSpace(params.ProjectScope),
	}
	var grant CredentialGrantResult
	var stored StoredClaim
	if recovering || params.RecoveryDigest != "" || params.RecoveryToken != "" {
		store, ok := s.cfg.Claims.(*GatewayClaims)
		delivery, e := newMailboxDelivery(s.cfg.Issuer, req, params, recovering)
		if !ok || e != nil {
			return BoundInvitationConnection{}, &spi.WireError{Code: "DENIED", Message: "receipt unavailable"}
		}
		stored, err = store.deliver(ctx, params.Claim, verifiedPrincipal, s.nowFn().UTC(), delivery)
		grant = delivery.result
	} else {
		stored, err = s.cfg.Claims.Consume(ctx, params.Claim, verifiedPrincipal, s.nowFn().UTC())
		if err == nil {
			req.Namespace, req.Room = stored.Descriptor.Namespace, stored.Descriptor.Room
			grant, err = s.cfg.Issuer.IssueOperatorCredential(ctx, req)
			if err != nil {
				return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrInternal, Message: err.Error()}
			}
		}
	}
	if err != nil {
		code := spi.WireErrorCode("DENIED")
		if errors.Is(err, ErrClaimNotFound) {
			code = spi.WireErrorCode("NOT_FOUND")
		} else if errors.Is(err, ErrClaimExpired) {
			code = spi.WireErrorCode("EXPIRED")
		} else if errors.Is(err, errClaimUnspent) {
			code = spi.WireErrorCode("CLAIM_UNSPENT")
		} else if errors.Is(err, ErrClaimAlreadyRedeemed) {
			code = spi.WireErrorCode("CONFLICT")
		}
		return BoundInvitationConnection{}, &spi.WireError{Code: code, Message: err.Error()}
	}
	return BoundInvitationConnection{
		ConnectionID:    grant.ConnectionID,
		TargetContract:  AgentMessagingTargetContract,
		Endpoint:        s.cfg.BrokerEndpoint,
		Namespace:       stored.Descriptor.Namespace,
		Room:            stored.Descriptor.Room,
		OperatorAddress: grant.OperatorAddress,
		CredentialRef:   grant.CredentialRef,
		ProjectScope:    strings.TrimSpace(params.ProjectScope),
	}, nil
}

// DirectConnect verifies the JWKS attestation and DirectConnectPolicy, then issues scoped operator credentials (Flow A).
func (s *TargetService) DirectConnect(ctx context.Context, params DirectConnectParams) (BoundInvitationConnection, *spi.WireError) {
	if s.cfg.Verifier == nil || s.cfg.Issuer == nil || s.cfg.DirectPolicy == nil {
		return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrUnavailable, Message: "direct-connect is not enabled on this broker"}
	}
	if strings.TrimSpace(params.Namespace) == "" || strings.TrimSpace(params.ProjectScope) == "" {
		return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrInvalidParams, Message: "namespace and projectScope are required"}
	}
	claims, err := s.cfg.Verifier.Verify(ctx, params.Attestation.Token, s.cfg.BrokerEndpoint)
	if err != nil {
		return BoundInvitationConnection{}, &spi.WireError{Code: "UNAUTHORIZED", Message: err.Error()}
	}
	verifiedPrincipal := PrincipalRef{
		Issuer:        claims.Issuer,
		Subject:       claims.Subject,
		DisplayHandle: claims.DisplayHandle,
	}
	ns := strings.TrimSpace(params.Namespace)
	room := strings.TrimSpace(params.Room)
	if !s.cfg.DirectPolicy.AuthorizeDirectConnect(ctx, verifiedPrincipal, ns, room) {
		return BoundInvitationConnection{}, &spi.WireError{Code: "DENIED", Message: "principal is not authorized for direct connect on this broker"}
	}
	grant, err := s.cfg.Issuer.IssueOperatorCredential(ctx, CredentialGrantRequest{
		Principal:       verifiedPrincipal,
		DevicePublicKey: claims.DevicePublicKey,
		Namespace:       ns,
		Room:            room,
		ProjectScope:    strings.TrimSpace(params.ProjectScope),
	})
	if err != nil {
		return BoundInvitationConnection{}, &spi.WireError{Code: spi.ErrInternal, Message: err.Error()}
	}
	return BoundInvitationConnection{
		ConnectionID:    grant.ConnectionID,
		TargetContract:  AgentMessagingTargetContract,
		Endpoint:        s.cfg.BrokerEndpoint,
		Namespace:       ns,
		Room:            room,
		OperatorAddress: grant.OperatorAddress,
		CredentialRef:   grant.CredentialRef,
		ProjectScope:    strings.TrimSpace(params.ProjectScope),
	}, nil
}

// NewTargetSPIProvider wires TargetService onto an Agent Bus Harness SPI v0.2 ProviderServer.
func NewTargetSPIProvider(svc *TargetService, providerID string) *spi.ProviderServer {
	if strings.TrimSpace(providerID) == "" {
		providerID = "agent-bus-invite-target"
	}
	srv := spi.NewProviderServer(InviteTargetContract, InviteTargetContractVersion, providerID)
	spi.RegisterOp(srv, "prepare-claim", func(ctx context.Context, params PrepareClaimParams, _ spi.WireRequestContext) (TargetClaimDescriptor, *spi.WireError) {
		return svc.PrepareClaim(ctx, params)
	})
	spi.RegisterOp(srv, "redeem-claim", func(ctx context.Context, params RedeemClaimParams, _ spi.WireRequestContext) (BoundInvitationConnection, *spi.WireError) {
		return svc.RedeemClaim(ctx, params)
	})
	spi.RegisterOp(srv, "direct-connect", func(ctx context.Context, params DirectConnectParams, _ spi.WireRequestContext) (BoundInvitationConnection, *spi.WireError) {
		return svc.DirectConnect(ctx, params)
	})
	return srv
}

// NewTargetHTTPHandler exposes discovery, Flow B claim redemption, and Flow A direct connect over HTTPS.
func NewTargetHTTPHandler(svc *TargetService) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/agent-bus.json", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, svc.Discovery())
	})
	mux.HandleFunc("POST /v1/invite/prepare", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || svc.cfg.Verifier == nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		identity, err := svc.cfg.Verifier.Verify(r.Context(), token, svc.cfg.BrokerEndpoint)
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var params PrepareClaimParams
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&params) != nil || params.Endpoint != svc.cfg.BrokerEndpoint || params.Room == "" || params.TTLSeconds < 0 || params.TTLSeconds > 604800 {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		actor := PrincipalRef{Issuer: identity.Issuer, Subject: identity.Subject}
		if svc.cfg.DirectPolicy == nil || !svc.cfg.DirectPolicy.AuthorizeDirectConnect(r.Context(), actor, params.Namespace, params.Room) {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		claim, failure := svc.prepareClaim(r.Context(), params, actor)
		if failure != nil {
			writeJSON(w, httpStatusForWireError(failure.Code), failure)
			return
		}
		writeJSON(w, http.StatusOK, claim)
	})
	for route, recovering := range map[string]bool{"POST /v1/invite/redeem": false, "POST /v1/invite/recover": true} {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			var params deliveryParams
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&params); err != nil {
				writeJSON(w, http.StatusBadRequest, spi.WireError{Code: spi.ErrInvalidParams, Message: "invalid JSON body"})
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			conn, wErr := svc.deliverClaim(r.Context(), params, recovering)
			if wErr != nil {
				writeJSON(w, httpStatusForWireError(wErr.Code), wErr)
				return
			}
			writeJSON(w, http.StatusOK, conn)
		})
	}
	mux.HandleFunc("POST /v1/invite/direct-connect", func(w http.ResponseWriter, r *http.Request) {
		var params DirectConnectParams
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&params); err != nil {
			writeJSON(w, http.StatusBadRequest, spi.WireError{Code: spi.ErrInvalidParams, Message: "invalid JSON body"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		conn, wErr := svc.DirectConnect(r.Context(), params)
		if wErr != nil {
			writeJSON(w, httpStatusForWireError(wErr.Code), wErr)
			return
		}
		writeJSON(w, http.StatusOK, conn)
	})
	return mux
}

func httpStatusForWireError(code spi.WireErrorCode) int {
	switch code {
	case spi.ErrInvalidParams:
		return http.StatusBadRequest
	case spi.WireErrorCode("UNAUTHORIZED"):
		return http.StatusUnauthorized
	case spi.WireErrorCode("DENIED"):
		return http.StatusForbidden
	case spi.WireErrorCode("NOT_FOUND"):
		return http.StatusNotFound
	case spi.WireErrorCode("CLAIM_UNSPENT"):
		return http.StatusPreconditionFailed
	case spi.WireErrorCode("CONFLICT"):
		return http.StatusConflict
	case spi.WireErrorCode("EXPIRED"):
		return http.StatusGone
	case spi.ErrUnavailable:
		return http.StatusServiceUnavailable
	default:
		return http.StatusInternalServerError
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func randomHexID(prefix string, byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}
