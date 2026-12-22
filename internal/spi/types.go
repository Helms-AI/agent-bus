// Package spi implements the Harness SPI v0.2 typed contracts, SemVer channel
// matching, bindings/descriptor resolution, Unix IPC + exec transports, and
// generic IoC container and provider primitives.
package spi

import "encoding/json"

const (
	SPIVersion                    = "0.2"
	ContractAgentMessaging        = "agent-messaging@1"
	ContractAgentMessagingVersion = "1.3.0"
	ContractHarnessDiscovery      = "harness-discovery@1"
	ContractHarnessDiscoveryRange = "^1.0.0"
	ContractVoiceProfile          = "voice-profile@0.1"
	ContractVoiceProfileRange     = "^0.1.0"
	ContractContextProvider       = "context-provider@1"
	ContractContextProviderVer    = "1.0.0"
	ContractPolicyGuard           = "policy-guard@1"
	ContractPolicyGuardVersion    = "1.0.0"
	ContractPolicyGuardRange      = "^1.0.0"
	ContractDLPSanitizer          = "dlp-sanitizer@0.1"
	ContractDLPSanitizerRange     = "^0.1.0"
)

// WireErrorCode is the closed enum of Harness SPI wire error codes.
type WireErrorCode string

const (
	ErrInvalidRequest   WireErrorCode = "INVALID_REQUEST"
	ErrInvalidParams    WireErrorCode = "INVALID_PARAMS"
	ErrUnsupportedOp    WireErrorCode = "UNSUPPORTED_OP"
	ErrTimeout          WireErrorCode = "TIMEOUT"
	ErrUnavailable      WireErrorCode = "UNAVAILABLE"
	ErrPermissionDenied WireErrorCode = "PERMISSION_DENIED"
	ErrSchemaMismatch   WireErrorCode = "SCHEMA_MISMATCH"
	ErrInternal         WireErrorCode = "INTERNAL"
)

// WireError represents a structured SPI operation failure.
type WireError struct {
	Code      WireErrorCode `json:"code"`
	Message   string        `json:"message"`
	Retryable bool          `json:"retryable"`
}

// Error implements the standard error interface.
func (e *WireError) Error() string {
	if e == nil {
		return ""
	}
	return string(e.Code) + ": " + e.Message
}

// WireRequestContext carries optional correlation and deadline metadata.
type WireRequestContext struct {
	SessionBinding string `json:"sessionBinding,omitempty"`
	Caller         string `json:"caller,omitempty"`
	Workspace      string `json:"workspace,omitempty"`
	Harness        string `json:"harness,omitempty"`
	TraceID        string `json:"traceId,omitempty"`
	DeadlineMs     int    `json:"deadlineMs,omitempty"`
}

// WireRequestEnvelope is the Harness SPI v0.2 NDJSON request frame.
type WireRequestEnvelope struct {
	SPI             string             `json:"spi"`
	ID              string             `json:"id"`
	Contract        string             `json:"contract"`
	ContractVersion string             `json:"contractVersion,omitempty"`
	Op              string             `json:"op"`
	Params          json.RawMessage    `json:"params,omitempty"`
	Context         WireRequestContext `json:"context,omitempty"`
}

// TypedWireRequest wraps a strongly-typed parameter payload for outbound calls.
type TypedWireRequest[TParams any] struct {
	SPI             string             `json:"spi"`
	ID              string             `json:"id"`
	Contract        string             `json:"contract"`
	ContractVersion string             `json:"contractVersion,omitempty"`
	Op              string             `json:"op"`
	Params          TParams            `json:"params"`
	Context         WireRequestContext `json:"context,omitempty"`
}

// WireResponse is a generic typed SPI v0.2 NDJSON response envelope.
type WireResponse[TResult any] struct {
	SPI      string     `json:"spi"`
	ID       string     `json:"id"`
	OK       bool       `json:"ok"`
	Provider string     `json:"provider"`
	Result   TResult    `json:"result,omitempty"`
	Error    *WireError `json:"error,omitempty"`
}

// RawWireResponse carries an unparsed JSON result for transport decoupling.
type RawWireResponse struct {
	beforeDispatch bool            // transport-local, never trusted from wire JSON
	SPI            string          `json:"spi"`
	ID             string          `json:"id"`
	OK             bool            `json:"ok"`
	Provider       string          `json:"provider"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          *WireError      `json:"error,omitempty"`
}

// ExecTransportConfig configures subprocess stdio NDJSON invocation.
type ExecTransportConfig struct {
	Command     string            `json:"command"`
	Args        []string          `json:"args,omitempty"`
	TimeoutMs   int               `json:"timeoutMs,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Pool        bool              `json:"pool,omitempty"`
	KeepAliveMs int               `json:"keepAliveMs,omitempty"`
}

// IPCTransportConfig configures Unix domain socket or local IPC invocation.
type IPCTransportConfig struct {
	SessionBound bool   `json:"sessionBound,omitempty"`
	Protocol     string `json:"protocol"`
	SocketPath   string `json:"socketPath,omitempty"`
	PipeName     string `json:"pipeName,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	TimeoutMs    int    `json:"timeoutMs,omitempty"`
}

// StateTransportConfig configures state-file projection transport.
type StateTransportConfig struct {
	RegistryFile   string `json:"registryFile,omitempty"`
	WorkspacesDir  string `json:"workspacesDir,omitempty"`
	HarnessesDir   string `json:"harnessesDir,omitempty"`
	MaxStalenessMs int64  `json:"maxStalenessMs,omitempty"`
}

// ProviderTransports defines transport configs for hybrid providers.
// Field order ensures IPC is attempted before exec fallback when Object.keys() is used.
type ProviderTransports struct {
	State  *StateTransportConfig `json:"state,omitempty"`
	IPC    *IPCTransportConfig   `json:"ipc,omitempty"`
	Exec   *ExecTransportConfig  `json:"exec,omitempty"`
	Static json.RawMessage       `json:"static,omitempty"`
}

// ProviderHealthConfig configures descriptor health checks.
type ProviderHealthConfig struct {
	Mode string `json:"mode"`
	Path string `json:"path,omitempty"`
}

// ProviderMetadata holds descriptor provenance metadata.
type ProviderMetadata struct {
	RegisteredBy string `json:"registeredBy,omitempty"`
	RegisteredAt string `json:"registeredAt,omitempty"`
}

// ProviderDescriptor is the on-disk SPI provider registration JSON contract.
type ProviderDescriptor struct {
	SPIVersion      string                `json:"spiVersion"`
	Contract        string                `json:"contract"`
	ContractVersion string                `json:"contractVersion,omitempty"`
	ContractURI     string                `json:"contractUri,omitempty"`
	ID              string                `json:"id"`
	Name            string                `json:"name"`
	Version         string                `json:"version"`
	Enabled         *bool                 `json:"enabled,omitempty"`
	Priority        int                   `json:"priority"`
	Stage           string                `json:"stage,omitempty"`
	Features        []string              `json:"features,omitempty"`
	Transport       string                `json:"transport"`
	Static          json.RawMessage       `json:"static,omitempty"`
	State           *StateTransportConfig `json:"state,omitempty"`
	Exec            *ExecTransportConfig  `json:"exec,omitempty"`
	IPC             *IPCTransportConfig   `json:"ipc,omitempty"`
	Transports      *ProviderTransports   `json:"transports,omitempty"`
	OpRouting       map[string][]string   `json:"opRouting,omitempty"`
	Health          *ProviderHealthConfig `json:"health,omitempty"`
	Metadata        *ProviderMetadata     `json:"metadata,omitempty"`
}

// IsEnabled reports whether the descriptor is enabled (defaults to true).
func (d ProviderDescriptor) IsEnabled() bool {
	return d.Enabled == nil || *d.Enabled
}

// ContractBinding configures per-contract user or workspace provider selection.
type ContractBinding struct {
	Provider      string   `json:"provider,omitempty"`
	Preferred     []string `json:"preferred,omitempty"`
	Order         []string `json:"order,omitempty"`
	Disabled      []string `json:"disabled,omitempty"`
	ContractRange string   `json:"contractRange,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	FailMode      string   `json:"failMode,omitempty"`
}

// BindingsFile models ~/.config/harness-spi/bindings.json.
type BindingsFile struct {
	SPIVersion string                     `json:"spiVersion"`
	Contracts  map[string]ContractBinding `json:"contracts"`
	UpdatedAt  string                     `json:"updatedAt,omitempty"`
}

// WorkspaceBindingsFile models <repo>/.harness-spi.json.
type WorkspaceBindingsFile struct {
	SPIVersion string                     `json:"spiVersion"`
	Bindings   map[string]ContractBinding `json:"bindings"`
}

// PingParams is the empty parameter object for spi.ping.
type PingParams struct{}

// PingResult is the response payload for spi.ping.
type PingResult struct {
	Pong bool `json:"pong"`
}

// --- harness-discovery@1 ---

// DiscoveryDetectParams parameterizes harness-discovery@1 detect.
type DiscoveryDetectParams struct {
	Scope    string  `json:"scope,omitempty"`
	RepoRoot *string `json:"repoRoot,omitempty"`
}

// DiscoveredHarness represents a detected AI coding harness entry.
type DiscoveredHarness struct {
	ID              string          `json:"id,omitempty"`
	ConfigDir       *string         `json:"configDir,omitempty"`
	Adapter         *string         `json:"adapter,omitempty"`
	RulebookAdapter *string         `json:"rulebookAdapter,omitempty"`
	BinaryVersion   *string         `json:"binaryVersion,omitempty"`
	Version         *string         `json:"version,omitempty"`
	Detected        bool            `json:"detected"`
	Metadata        json.RawMessage `json:"metadata,omitempty"`
}

// DiscoveryDetectResult is the output of harness-discovery@1 detect.
type DiscoveryDetectResult struct {
	DetectedIDs []string                     `json:"detectedIds"`
	Harnesses   map[string]DiscoveredHarness `json:"harnesses"`
	UpdatedAt   *string                      `json:"updatedAt,omitempty"`
}

// DiscoveryResolveHomesParams parameterizes harness-discovery@1 resolve-homes.
type DiscoveryResolveHomesParams struct{}

// DiscoveryResolveHomesResult is the output of harness-discovery@1 resolve-homes.
type DiscoveryResolveHomesResult struct {
	Homes     map[string]string `json:"homes"`
	UpdatedAt *string           `json:"updatedAt,omitempty"`
}

// --- voice-profile@0.1 ---

// VoiceProfileGetParams parameterizes voice-profile@0.1 get-profile.
type VoiceProfileGetParams struct{}

// VoiceProfileSpec describes a pluggable AI voice & style profile.
type VoiceProfileSpec struct {
	ProfileID           string   `json:"profileId"`
	Name                string   `json:"name"`
	Standard            string   `json:"standard"`
	Version             string   `json:"version,omitempty"`
	Tone                string   `json:"tone"`
	Pace                string   `json:"pace"`
	ReadingGradeTarget  float64  `json:"readingGradeTarget"`
	MaxSentenceWords    int      `json:"maxSentenceWords"`
	ActiveVoiceRequired bool     `json:"activeVoiceRequired"`
	JargonPolicy        string   `json:"jargonPolicy"`
	FormattingRules     []string `json:"formattingRules"`
	Principles          []string `json:"principles"`
}

// VoiceRenderDirectivesParams parameterizes voice-profile@0.1 render-directives.
type VoiceRenderDirectivesParams struct {
	Audience  string  `json:"audience,omitempty"`
	Channel   string  `json:"channel,omitempty"`
	Task      string  `json:"task,omitempty"`
	Intensity float64 `json:"intensity,omitempty"`
}

// VoiceDirectivesResult is the output of voice-profile@0.1 render-directives.
type VoiceDirectivesResult struct {
	ProfileID    string   `json:"profileId"`
	Standard     string   `json:"standard"`
	SystemPrompt string   `json:"systemPrompt"`
	DoRules      []string `json:"doRules"`
	DontRules    []string `json:"dontRules"`
	Checklist    []string `json:"checklist"`
}

// VoiceAuditTextParams parameterizes voice-profile@0.1 audit-text.
type VoiceAuditTextParams struct {
	Text        string `json:"text"`
	ContentType string `json:"contentType,omitempty"`
}

// VoiceAuditViolation describes a single voice-profile audit violation.
type VoiceAuditViolation struct {
	RuleID     string `json:"ruleId"`
	Severity   string `json:"severity"`
	Message    string `json:"message"`
	Excerpt    string `json:"excerpt,omitempty"`
	Suggestion string `json:"suggestion,omitempty"`
}

// VoiceAuditMetrics captures readability metrics from audit-text.
type VoiceAuditMetrics struct {
	WordCount             int     `json:"wordCount"`
	SentenceCount         int     `json:"sentenceCount"`
	AvgSentenceWords      float64 `json:"avgSentenceWords"`
	MaxSentenceWordsFound int     `json:"maxSentenceWordsFound"`
	EstimatedGrade        float64 `json:"estimatedGrade"`
}

// VoiceAuditResult is the output of voice-profile@0.1 audit-text.
type VoiceAuditResult struct {
	ProfileID  string                `json:"profileId"`
	Standard   string                `json:"standard"`
	Score      float64               `json:"score"`
	Passed     bool                  `json:"passed"`
	Violations []VoiceAuditViolation `json:"violations"`
	Metrics    VoiceAuditMetrics     `json:"metrics"`
}

// VoiceTransformTextParams parameterizes voice-profile@0.1 transform-text.
type VoiceTransformTextParams struct {
	Text        string `json:"text"`
	Audience    string `json:"audience,omitempty"`
	ContentType string `json:"contentType,omitempty"`
}

// VoiceTextMetrics captures before/after readability metrics from transform-text.
type VoiceTextMetrics struct {
	WordCountBefore        int     `json:"wordCountBefore"`
	WordCountAfter         int     `json:"wordCountAfter"`
	SentenceCountBefore    int     `json:"sentenceCountBefore"`
	SentenceCountAfter     int     `json:"sentenceCountAfter"`
	AvgSentenceWordsBefore float64 `json:"avgSentenceWordsBefore"`
	AvgSentenceWordsAfter  float64 `json:"avgSentenceWordsAfter"`
	EstimatedGradeBefore   float64 `json:"estimatedGradeBefore"`
	EstimatedGradeAfter    float64 `json:"estimatedGradeAfter"`
	ReadingTimeSecAfter    float64 `json:"readingTimeSecAfter"`
}

// VoiceTransformResult is the output of voice-profile@0.1 transform-text.
type VoiceTransformResult struct {
	ProfileID       string           `json:"profileId"`
	Standard        string           `json:"standard"`
	OriginalText    string           `json:"originalText"`
	TransformedText string           `json:"transformedText"`
	AppliedRules    []string         `json:"appliedRules"`
	Metrics         VoiceTextMetrics `json:"metrics"`
}

// --- agent-messaging@1 (1.3.0) ---

// MessagingStatusParams is the empty parameter struct for status.
type MessagingStatusParams struct{}

// MessagingActorKind is set only for a verified, bound mailbox.
type MessagingActorKind string

const (
	MessagingAgent    MessagingActorKind = "agent"
	MessagingOperator MessagingActorKind = "operator"
)

// MessagingStatusResult is the output of agent-messaging@1 status.
type MessagingStatusResult struct {
	ActorKind MessagingActorKind `json:"actorKind,omitempty"`
	Endpoint  string             `json:"endpoint,omitempty"`
	Connected bool               `json:"connected"`
	Identity  *string            `json:"identity,omitempty"`
	Transport string             `json:"transport"`
}

// MessagingSendParams represents send, ask (needs=answer), and reply (replyTo required).
type MessagingSendParams struct {
	Mentions       []string `json:"mentions,omitempty"`
	Responders     []string `json:"responders,omitempty"`
	To             string   `json:"to"`
	Room           *string  `json:"room,omitempty"`
	Body           string   `json:"body"`
	CorrelationID  *string  `json:"correlationId,omitempty"`
	Subject        *string  `json:"subject,omitempty"`
	Marker         *string  `json:"marker,omitempty"`
	Needs          string   `json:"needs,omitempty"`
	Refs           []string `json:"refs,omitempty"`
	ReplyTo        string   `json:"replyTo,omitempty"`
	SubmissionID   string   `json:"submissionId,omitempty"`
	ConversationID string   `json:"conversationId,omitempty"`
	TTLSeconds     *float64 `json:"ttlSeconds,omitempty"`
	Deadline       string   `json:"deadline,omitempty"`
}

// MessagingSendResult is the output of agent-messaging@1 send.
type MessagingSendResult struct {
	Mentions   []string `json:"mentions,omitempty"`
	Responders []string `json:"responders,omitempty"`
	Delivered  bool     `json:"delivered"`
	MessageID  *string  `json:"messageId,omitempty"`
	Receipts   []string `json:"receipts,omitempty"`
	Failures   []string `json:"failures,omitempty"`
}

// MessagingInboxParams parameterizes agent-messaging@1 inbox.
type MessagingInboxParams struct {
	MentionedOnly bool   `json:"mentionedOnly,omitempty"`
	Cursor        string `json:"cursor,omitempty"`
	Limit         int    `json:"limit,omitempty"`
}

// AgentMessage is a canonical message record for agent-messaging@1 inbox.
type AgentMessage struct {
	Mentions       []string           `json:"mentions,omitempty"`
	Responders     []string           `json:"responders,omitempty"`
	Awaiting       []string           `json:"awaiting,omitempty"`
	ID             string             `json:"id"`
	From           string             `json:"from"`
	To             string             `json:"to"`
	Room           *string            `json:"room,omitempty"`
	Body           string             `json:"body"`
	CorrelationID  *string            `json:"correlationId,omitempty"`
	Timestamp      string             `json:"timestamp"`
	Subject        string             `json:"subject,omitempty"`
	Marker         string             `json:"marker,omitempty"`
	Needs          string             `json:"needs,omitempty"`
	Refs           []string           `json:"refs,omitempty"`
	ReplyTo        string             `json:"replyTo,omitempty"`
	SubmissionID   string             `json:"submissionId,omitempty"`
	ConversationID string             `json:"conversationId,omitempty"`
	TTLSeconds     *float64           `json:"ttlSeconds,omitempty"`
	Deadline       string             `json:"deadline,omitempty"`
	Disposition    MessageDisposition `json:"disposition,omitempty"`
}

// MessagingInboxResult is the output of agent-messaging@1 inbox.
type MessagingInboxResult struct {
	Messages   []AgentMessage `json:"messages"`
	NextCursor string         `json:"nextCursor,omitempty"`
}

// MessagingOutstandingParams lists sent requests still awaiting answers or acknowledgments.
type MessagingOutstandingParams struct{}

// MessagingOutstandingResult carries full authorized outbound requests.
type MessagingOutstandingResult struct {
	Requests []AgentMessage `json:"requests"`
}

// MessagingRoomsParams parameterizes agent-messaging@1 rooms (1.1.0).
type MessagingRoomsParams struct {
	IncludeArchived bool `json:"includeArchived,omitempty"`
	Limit           int  `json:"limit,omitempty"`
}

// AgentMessagingRoom describes a room returned by agent-messaging@1 rooms.
type AgentMessagingRoom struct {
	ID          string   `json:"id"`
	Name        *string  `json:"name,omitempty"`
	Topic       *string  `json:"topic,omitempty"`
	MemberCount *int     `json:"memberCount,omitempty"`
	Members     []string `json:"members,omitempty"`
	CreatedAt   *string  `json:"createdAt,omitempty"`
}

// MessagingRoomsResult is the output of agent-messaging@1 rooms.
type MessagingRoomsResult struct {
	Rooms []AgentMessagingRoom `json:"rooms"`
}

// PeerStatus is the closed enum for agent-messaging@1 peer states.
type PeerStatus string

const (
	PeerOnline  PeerStatus = "online"
	PeerIdle    PeerStatus = "idle"
	PeerOffline PeerStatus = "offline"
	PeerUnknown PeerStatus = "unknown"
)

// MessagingPeersParams parameterizes agent-messaging@1 peers (1.1.0).
type MessagingPeersParams struct {
	Room   *string `json:"room,omitempty"`
	Status string  `json:"status,omitempty"`
	Limit  int     `json:"limit,omitempty"`
}

// AgentMessagingPeer describes a peer session returned by agent-messaging@1 peers.
type AgentMessagingPeer struct {
	ID         string     `json:"id"`
	Name       *string    `json:"name,omitempty"`
	Harness    *string    `json:"harness,omitempty"`
	Status     PeerStatus `json:"status,omitempty"`
	Rooms      []string   `json:"rooms,omitempty"`
	LastSeenAt *string    `json:"lastSeenAt,omitempty"`
}

// MessagingPeersResult is the output of agent-messaging@1 peers.
type MessagingPeersResult struct {
	Peers []AgentMessagingPeer `json:"peers"`
}

// MessageDisposition distinguishes terminal outcomes from a pending deferral.
type MessageDisposition string

const (
	DispositionHandled  MessageDisposition = "handled"
	DispositionRejected MessageDisposition = "rejected"
	DispositionDeferred MessageDisposition = "deferred"
)

// MessagingAckParams parameterizes agent-messaging@1 ack.
type MessagingAckParams struct {
	MessageID string             `json:"messageId"`
	Identity  *string            `json:"identity,omitempty"`
	Status    MessageDisposition `json:"status,omitempty"`
	Note      *string            `json:"note,omitempty"`
}

// MessagingAckResult is the output of agent-messaging@1 ack.
type MessagingAckResult struct {
	Status         MessageDisposition `json:"status,omitempty"`
	Acknowledged   bool               `json:"acknowledged"`
	MessageID      string             `json:"messageId"`
	AcknowledgedAt *string            `json:"acknowledgedAt,omitempty"`
}

// MessagingWebhookVerifyParams parameterizes agent-messaging@1 webhook-verify (1.1.0).
type MessagingWebhookVerifyParams struct {
	Payload        string            `json:"payload"`
	Signature      string            `json:"signature"`
	Timestamp      *string           `json:"timestamp,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	SecretRef      *string           `json:"secretRef,omitempty"`
	MaxSkewSeconds *int              `json:"maxSkewSeconds,omitempty"`
}

// MessagingWebhookVerifyResult is the output of agent-messaging@1 webhook-verify.
type MessagingWebhookVerifyResult struct {
	Valid      bool    `json:"valid"`
	Reason     *string `json:"reason,omitempty"`
	VerifiedAt *string `json:"verifiedAt,omitempty"`
	KeyID      *string `json:"keyId,omitempty"`
}

// --- context-provider@1 ---

// ContextCollectParams parameterizes context-provider@1 collect.
type ContextCollectParams struct {
	RepoRoot  *string `json:"repoRoot,omitempty"`
	Harness   *string `json:"harness,omitempty"`
	MaxTokens int     `json:"maxTokens,omitempty"`
}

// ContextItem is a ranked markdown context block for context-provider@1.
type ContextItem struct {
	ID       string  `json:"id"`
	Priority float64 `json:"priority,omitempty"`
	Tokens   int     `json:"tokens,omitempty"`
	Markdown string  `json:"markdown"`
}

// ContextCollectResult is the output of context-provider@1 collect.
type ContextCollectResult struct {
	Items []ContextItem `json:"items"`
}

// --- policy-guard@1 & dlp-sanitizer@0.1 ---

// PolicyDecision is the closed enum for policy-guard@1 verdicts.
type PolicyDecision string

const (
	PolicyAllow PolicyDecision = "allow"
	PolicyAsk   PolicyDecision = "ask"
	PolicyDeny  PolicyDecision = "deny"
)

// PolicyEvaluateCommandParams parameterizes policy-guard@1 evaluate-command.
type PolicyEvaluateCommandParams struct {
	Command string            `json:"command"`
	CWD     *string           `json:"cwd,omitempty"`
	Harness *string           `json:"harness,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// PolicyEvaluateNetworkParams parameterizes policy-guard@1 evaluate-network.
type PolicyEvaluateNetworkParams struct {
	URL     string  `json:"url"`
	Method  string  `json:"method,omitempty"`
	Harness *string `json:"harness,omitempty"`
}

// PolicyEvaluateFileWriteParams parameterizes policy-guard@1 evaluate-file-write.
type PolicyEvaluateFileWriteParams struct {
	Path    string  `json:"path"`
	Harness *string `json:"harness,omitempty"`
}

// PolicyVerdict is the output of policy-guard@1 operations.
type PolicyVerdict struct {
	Decision      PolicyDecision `json:"decision"`
	Reason        *string        `json:"reason,omitempty"`
	Justification *string        `json:"justification,omitempty"`
	RuleID        *string        `json:"ruleId,omitempty"`
	Provider      *string        `json:"provider,omitempty"`
	FailClosed    bool           `json:"failClosed,omitempty"`
}

// DLPScanPayloadParams parameterizes dlp-sanitizer@0.1 scan-payload.
type DLPScanPayloadParams struct {
	Text           *string           `json:"text,omitempty"`
	Payload        json.RawMessage   `json:"payload,omitempty"`
	Fields         map[string]string `json:"fields,omitempty"`
	Direction      string            `json:"direction,omitempty"`
	Channel        *string           `json:"channel,omitempty"`
	FailOnSeverity string            `json:"failOnSeverity,omitempty"`
}

// DLPFinding reports a single matched dlp-sanitizer@0.1 rule.
type DLPFinding struct {
	RuleID       string  `json:"ruleId"`
	Category     string  `json:"category"`
	Severity     string  `json:"severity"`
	Path         *string `json:"path,omitempty"`
	MatchPreview *string `json:"matchPreview,omitempty"`
	Message      *string `json:"message,omitempty"`
}

// DLPScanResult is the output of dlp-sanitizer@0.1 scan-payload.
type DLPScanResult struct {
	Decision     PolicyDecision `json:"decision"`
	Clean        bool           `json:"clean"`
	Findings     []DLPFinding   `json:"findings"`
	FindingCount int            `json:"findingCount"`
	Reason       *string        `json:"reason,omitempty"`
	Provider     *string        `json:"provider,omitempty"`
	FailClosed   bool           `json:"failClosed,omitempty"`

	// failure is set only by this process, never decoded from a provider, so a
	// finding cannot pass itself off as a scanner failure.
	failure string
}

// DLPRedactPayloadParams parameterizes dlp-sanitizer@0.1 redact-payload.
type DLPRedactPayloadParams struct {
	Text        *string         `json:"text,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Replacement string          `json:"replacement,omitempty"`
	Direction   string          `json:"direction,omitempty"`
	Channel     *string         `json:"channel,omitempty"`
}

// DLPRedactResult is the output of dlp-sanitizer@0.1 redact-payload.
type DLPRedactResult struct {
	Clean           bool            `json:"clean"`
	Changed         bool            `json:"changed"`
	RedactedText    *string         `json:"redactedText,omitempty"`
	RedactedPayload json.RawMessage `json:"redactedPayload,omitempty"`
	Findings        []DLPFinding    `json:"findings"`
	FindingCount    int             `json:"findingCount"`
	Provider        *string         `json:"provider,omitempty"`
}
