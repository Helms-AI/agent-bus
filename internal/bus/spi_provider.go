package bus

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/spi"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// SPIProviderOptions configures the multi-contract SPI provider router.
type SPIProviderOptions struct {
	CWD       string
	Env       map[string]string
	Profile   string
	Transport string // "exec" | "ipc"
}

// MultiContractSPIHandler dispatches SPI v0.2 requests across agent-messaging@1,
// context-provider@1, policy-guard@1, and dlp-sanitizer@0.1.
type MultiContractSPIHandler struct {
	opts      SPIProviderOptions
	messaging *spi.ProviderServer
	ctxProv   *spi.ProviderServer
	guard     *spi.ProviderServer
	dlp       *spi.ProviderServer
}

// NewMultiContractSPIHandler builds typed SPI servers for all agent-bus provided contracts.
func NewMultiContractSPIHandler(opts SPIProviderOptions) *MultiContractSPIHandler {
	if opts.Env == nil {
		opts.Env = spi.EnvFromOS()
	}
	if opts.CWD == "" {
		opts.CWD, _ = os.Getwd()
	}
	if opts.Transport == "" {
		opts.Transport = "exec"
	}
	h := &MultiContractSPIHandler{
		opts:      opts,
		messaging: spi.NewProviderServer(spi.ContractAgentMessaging, spi.ContractAgentMessagingVersion, "agent-bus"),
		ctxProv:   spi.NewProviderServer(spi.ContractContextProvider, spi.ContractContextProviderVer, "agent-bus"),
		guard:     spi.NewProviderServer(spi.ContractPolicyGuard, spi.ContractPolicyGuardVersion, "agent-bus-guard"),
		dlp:       spi.NewProviderServer(spi.ContractDLPSanitizer, "0.1.0", "agent-bus-dlp"),
	}
	h.registerMessagingOps()
	h.registerContextOps()
	h.registerGuardOps()
	h.registerDLPOps()
	return h
}

// ServerFor returns the ProviderServer for the requested contract (defaulting to agent-messaging@1).
func (h *MultiContractSPIHandler) ServerFor(contract string) *spi.ProviderServer {
	switch contract {
	case spi.ContractContextProvider:
		return h.ctxProv
	case spi.ContractPolicyGuard:
		return h.guard
	case spi.ContractDLPSanitizer:
		return h.dlp
	default:
		return h.messaging
	}
}

// HandleEnvelope routes a single WireRequestEnvelope to the matching contract server.
func (h *MultiContractSPIHandler) HandleEnvelope(ctx context.Context, req spi.WireRequestEnvelope) spi.RawWireResponse {
	return h.ServerFor(req.Contract).HandleEnvelope(ctx, req)
}

func (h *MultiContractSPIHandler) openContext(ctx context.Context, readOnly bool) (*Context, error) {
	if !readOnly && isTruthyEnv(h.opts.Env["AGENT_BUS_NO_REGISTER"]) {
		return nil, buserr.New("forbidden", "a passive session cannot send or acknowledge messages")
	}
	return Open(ctx, OpenOptions{
		CWD:             h.opts.CWD,
		Env:             h.opts.Env,
		Profile:         h.opts.Profile,
		ExistingSession: readOnly,
		NoRegister:      readOnly,
		ReadOnly:        readOnly,
	})
}

func (h *MultiContractSPIHandler) hasConfig() bool {
	// Invitation joins may install only the isolated profile, with no
	// config.json. Match LoadConfig's precedence and trusted path checks.
	cfgPath, err := config.TargetUserConfigPath(h.opts.Env, "")
	if err != nil {
		return false
	}
	profile := h.opts.Profile
	if profile == "" {
		profile = h.opts.Env["AGENT_BUS_PROFILE"]
	}
	if profile != "" {
		_, err := config.ProfileConfigPath(cfgPath, profile)
		return err == nil
	}
	_, err = os.Stat(cfgPath)
	return err == nil || strings.TrimSpace(h.opts.Env["AGENT_BUS_ROOT"]) != ""
}

// Derive the mailbox role from the verified binding. Agent attribution and
// ambient environment settings are never proof of a human operator.
func (bc *Context) messagingActorKind() spi.MessagingActorKind {
	if bc.Identity == nil || bc.Endpoint == "" {
		return ""
	}
	row, err := bc.Identity.Lookup(bc.Identity.ID)
	if err != nil || row == nil || row.NeedsName || row.Presence == identity.PresenceViewing || row.ViewingRoom != "" {
		return ""
	}
	switch row.ActorKind {
	case identity.ActorKindAgent:
		return spi.MessagingAgent
	case identity.ActorKindOperator:
		if row.Operator != nil {
			return spi.MessagingOperator
		}
	}
	return ""
}

func (h *MultiContractSPIHandler) registerMessagingOps() {
	spi.RegisterOp(h.messaging, "status", func(ctx context.Context, _ spi.MessagingStatusParams, _ spi.WireRequestContext) (spi.MessagingStatusResult, *spi.WireError) {
		transport := h.opts.Transport
		if !h.hasConfig() {
			return spi.MessagingStatusResult{
				Connected: false,
				Transport: transport,
			}, nil
		}
		// Before registration only report configured status, never invent a session mailbox.
		bc, err := h.openContext(ctx, true)
		if os.IsNotExist(err) {
			bc, err = Open(ctx, OpenOptions{CWD: h.opts.CWD, Env: h.opts.Env, Profile: h.opts.Profile, SkipIdentity: true, NoRegister: true, ReadOnly: true})
		}
		if err != nil {
			return spi.MessagingStatusResult{
				Connected: false,
				Transport: transport,
			}, nil
		}
		defer func() { _ = bc.Close() }()
		endpoint := ""
		if bc.Identity != nil {
			endpoint = bc.Endpoint
		}
		idStr := bc.Agent
		var idPtr *string
		if strings.TrimSpace(idStr) != "" {
			idPtr = &idStr
		}
		connected := len(bc.Adapters) > 0
		if desc := ReadServiceDescriptor(bc.Config.Root()); desc != nil {
			if running, _ := desc["running"].(bool); running {
				connected = true
			}
		}
		return spi.MessagingStatusResult{
			Connected: connected,
			ActorKind: bc.messagingActorKind(),
			Endpoint:  endpoint,
			Identity:  idPtr,
			Transport: transport,
		}, nil
	})

	h.registerConversationOps()

	spi.RegisterOp(h.messaging, "rooms", func(ctx context.Context, p spi.MessagingRoomsParams, _ spi.WireRequestContext) (spi.MessagingRoomsResult, *spi.WireError) {
		if !h.hasConfig() {
			return spi.MessagingRoomsResult{Rooms: []spi.AgentMessagingRoom{}}, nil
		}
		bc, err := h.openContext(ctx, true)
		if err != nil {
			return spi.MessagingRoomsResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: err.Error(), Retryable: true}
		}
		defer func() { _ = bc.Close() }()

		stateFilter := "open"
		if p.IncludeArchived {
			stateFilter = ""
		}
		list, lErr := bc.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{State: stateFilter})
		if lErr != nil {
			return spi.MessagingRoomsResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: lErr.Error(), Retryable: true}
		}
		limit := p.Limit
		if limit <= 0 {
			limit = 50
		}
		rooms := make([]spi.AgentMessagingRoom, 0, len(list))
		for _, item := range list {
			name, _ := item["name"].(string)
			if name == "" {
				continue
			}
			var topicPtr *string
			// Cached rooms decode the subject as a string. Live adapters
			// preserve the optional *string from adapters.Room.
			sub, _ := item["subject"].(string)
			if live, ok := item["subject"].(*string); ok && live != nil {
				sub = *live
			}
			if sub != "" {
				topicPtr = &sub
			} else if purp, ok := item["purpose"].(string); ok && purp != "" {
				topicPtr = &purp
			}
			var createdPtr *string
			if ca, ok := item["created_at"].(string); ok && ca != "" {
				createdPtr = &ca
			}
			var members []string
			if mList, ok := item["members"].([]string); ok {
				members = mList
			} else if mAny, ok := item["members"].([]any); ok {
				for _, mv := range mAny {
					if ms, ok := mv.(string); ok && ms != "" {
						members = append(members, ms)
					}
				}
			}
			var mcPtr *int
			if len(members) > 0 {
				mc := len(members)
				mcPtr = &mc
			}
			nm := name
			rooms = append(rooms, spi.AgentMessagingRoom{
				ID:          name,
				Name:        &nm,
				Topic:       topicPtr,
				MemberCount: mcPtr,
				Members:     members,
				CreatedAt:   createdPtr,
			})
			if len(rooms) >= limit {
				break
			}
		}
		return spi.MessagingRoomsResult{Rooms: rooms}, nil
	})

	spi.RegisterOp(h.messaging, "peers", func(ctx context.Context, p spi.MessagingPeersParams, _ spi.WireRequestContext) (spi.MessagingPeersResult, *spi.WireError) {
		if !h.hasConfig() {
			return spi.MessagingPeersResult{Peers: []spi.AgentMessagingPeer{}}, nil
		}
		bc, err := h.openContext(ctx, true)
		if err != nil {
			return spi.MessagingPeersResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: err.Error(), Retryable: true}
		}
		defer func() { _ = bc.Close() }()

		statusFilter := strings.ToLower(strings.TrimSpace(p.Status))
		if statusFilter == "" {
			statusFilter = "online"
		}
		activeOnly := statusFilter == "online"
		sessions, lErr := identity.ListSessions(ctx, bc.Directory, identity.ListOptions{
			Root:   bc.Config.Root(),
			Active: activeOnly,
			Now:    func() int64 { return bc.Now().UnixMilli() },
		})
		if lErr != nil {
			return spi.MessagingPeersResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: lErr.Error(), Retryable: true}
		}
		limit := p.Limit
		if limit <= 0 {
			limit = 100
		}
		members := make(map[string]bool)
		if p.Room != nil && *p.Room != "" {
			entries, err := bc.Router.Rooms.Members(ctx, *p.Room)
			if err != nil {
				return spi.MessagingPeersResult{}, &spi.WireError{Code: spi.ErrUnavailable, Message: err.Error()}
			}
			for _, entry := range entries {
				if entry.Status == "member" {
					members[entry.Address] = true
				}
			}
		}
		peers := make([]spi.AgentMessagingPeer, 0, len(sessions))
		for _, s := range sessions {
			st := spi.PeerOffline
			if s.LeaseActive {
				st = spi.PeerOnline
			}
			if statusFilter != "all" && string(st) != statusFilter {
				continue
			}
			var namePtr *string
			if s.Alias != "" {
				n := s.Alias
				namePtr = &n
			} else if s.Principal != nil && *s.Principal != "" {
				n := *s.Principal
				namePtr = &n
			}
			var harnessPtr *string
			if s.Host != "" {
				hs := s.Host
				harnessPtr = &hs
			}
			var rooms []string
			if p.Room != nil && *p.Room != "" {
				if !members[s.Address] && !members[s.Mailbox] {
					continue
				}
				rooms = []string{*p.Room}
			}
			peers = append(peers, spi.AgentMessagingPeer{
				ID:      s.Address,
				Name:    namePtr,
				Harness: harnessPtr,
				Status:  st,
				Rooms:   rooms,
			})
			if len(peers) >= limit {
				break
			}
		}
		return spi.MessagingPeersResult{Peers: peers}, nil
	})

	spi.RegisterOp(h.messaging, "webhook-verify", func(_ context.Context, p spi.MessagingWebhookVerifyParams, _ spi.WireRequestContext) (spi.MessagingWebhookVerifyResult, *spi.WireError) {
		if p.Payload == "" || p.Signature == "" {
			return spi.MessagingWebhookVerifyResult{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "params.payload and params.signature are required",
			}
		}
		secretKey := ""
		if p.SecretRef != nil && strings.TrimSpace(*p.SecretRef) != "" {
			ref := strings.TrimSpace(*p.SecretRef)
			if h.opts.Env != nil {
				secretKey = h.opts.Env[ref]
			}
		}
		if secretKey == "" && h.opts.Env != nil {
			secretKey = h.opts.Env["AGENT_BUS_WEBHOOK_SECRET"]
		}
		ts := ""
		if p.Timestamp != nil {
			ts = strings.TrimSpace(*p.Timestamp)
		} else if p.Headers != nil {
			ts = strings.TrimSpace(p.Headers["x-agent-bus-timestamp"])
		}
		if secretKey == "" {
			reason := "signature mismatch"
			return spi.MessagingWebhookVerifyResult{Valid: false, Reason: &reason}, nil
		}
		ok := extensions.VerifyWebhookSignature([]byte(p.Payload), ts, p.Signature, secretKey, p.MaxSkewSeconds, time.Now().UTC())
		if !ok {
			reason := "signature mismatch"
			return spi.MessagingWebhookVerifyResult{Valid: false, Reason: &reason}, nil
		}
		nowStr := time.Now().UTC().Format(time.RFC3339Nano)
		var keyIDPtr *string
		if p.SecretRef != nil && strings.TrimSpace(*p.SecretRef) != "" {
			k := strings.TrimSpace(*p.SecretRef)
			keyIDPtr = &k
		}
		return spi.MessagingWebhookVerifyResult{
			Valid:      true,
			VerifiedAt: &nowStr,
			KeyID:      keyIDPtr,
		}, nil
	})
}

func guardVerdict(decision spi.PolicyDecision, ruleID, reason string) spi.PolicyVerdict {
	prov := "agent-bus-guard"
	r := ruleID
	rs := reason
	return spi.PolicyVerdict{
		Decision:   decision,
		Reason:     &rs,
		RuleID:     &r,
		Provider:   &prov,
		FailClosed: true,
	}
}

func evaluateNetworkTarget(rawURL string) spi.PolicyVerdict {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return guardVerdict(spi.PolicyDeny, "agent-bus-invalid-network-target", "network target URL is empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return guardVerdict(spi.PolicyDeny, "agent-bus-invalid-network-target", "network target URL is malformed or missing scheme/host")
	}
	if parsed.User != nil {
		return guardVerdict(spi.PolicyDeny, "agent-bus-url-embedded-credentials", "URL contains embedded userinfo credentials")
	}
	if hits := secrets.Scan(trimmed); len(hits) > 0 {
		return guardVerdict(spi.PolicyDeny, "agent-bus-dlp-"+hits[0], "network URL contains secret pattern: "+hits[0])
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "169.254.169.254" || host == "metadata.google.internal" || host == "100.100.100.200" {
		return guardVerdict(spi.PolicyDeny, "agent-bus-ssrf-metadata", "cloud metadata endpoint access is blocked")
	}
	scheme := strings.ToLower(parsed.Scheme)
	isLoopback := host == "localhost" || host == "127.0.0.1" || host == "::1"
	if scheme == "http" && !isLoopback {
		return guardVerdict(spi.PolicyAsk, "agent-bus-plaintext-http", "non-loopback plaintext HTTP request requires confirmation")
	}
	return guardVerdict(spi.PolicyAllow, "agent-bus-network-clean", "no secret patterns or SSRF risks detected")
}

func evaluateFileWriteTarget(rawPath string) spi.PolicyVerdict {
	normalized := filepath.ToSlash(strings.TrimSpace(rawPath))
	if normalized == "" {
		return guardVerdict(spi.PolicyDeny, "agent-bus-invalid-file-path", "file write target path is empty")
	}
	lower := strings.ToLower(normalized)
	base := filepath.Base(lower)
	ext := filepath.Ext(base)

	if strings.Contains(lower, "/.ssh/") || strings.HasPrefix(lower, ".ssh/") ||
		strings.Contains(lower, "/.aws/credentials") || strings.HasPrefix(lower, ".aws/credentials") ||
		strings.Contains(lower, "/.git/hooks/") || strings.HasPrefix(lower, ".git/hooks/") ||
		lower == ".git/config" || strings.HasSuffix(lower, "/.git/config") {
		return guardVerdict(spi.PolicyDeny, "agent-bus-sensitive-system-path", "writing to credential or git hook path is blocked")
	}
	sensitiveBase := map[string]bool{
		".netrc":           true,
		".npmrc":           true,
		".pypirc":          true,
		".env":             true,
		"credentials.json": true,
		"authorized_keys":  true,
		"id_rsa":           true,
		"id_ed25519":       true,
		"id_ecdsa":         true,
		"id_dsa":           true,
	}
	if sensitiveBase[base] || strings.HasPrefix(base, ".env.") || ext == ".pem" || ext == ".key" || ext == ".p12" || ext == ".pfx" {
		return guardVerdict(spi.PolicyDeny, "agent-bus-secret-file-write", "writing to credential or private key file is blocked")
	}
	if base == ".mcp.json" || base == "settings.json" || base == "settings.local.json" {
		return guardVerdict(spi.PolicyAsk, "agent-bus-harness-config-write", "modifying agent configuration file requires confirmation")
	}
	return guardVerdict(spi.PolicyAllow, "agent-bus-file-write-clean", "target path passed secret and credential safety checks")
}

func (h *MultiContractSPIHandler) registerGuardOps() {
	spi.RegisterOp(h.guard, "evaluate-command", func(_ context.Context, p spi.PolicyEvaluateCommandParams, _ spi.WireRequestContext) (spi.PolicyVerdict, *spi.WireError) {
		if strings.TrimSpace(p.Command) == "" {
			return spi.PolicyVerdict{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "params.command is required",
			}
		}
		if hits := secrets.Scan(p.Command); len(hits) > 0 {
			return guardVerdict(spi.PolicyDeny, "agent-bus-dlp-"+hits[0], "command contains secret pattern: "+hits[0]), nil
		}
		return guardVerdict(spi.PolicyAllow, "agent-bus-dlp-clean", "no secret patterns detected"), nil
	})

	spi.RegisterOp(h.guard, "evaluate-network", func(_ context.Context, p spi.PolicyEvaluateNetworkParams, _ spi.WireRequestContext) (spi.PolicyVerdict, *spi.WireError) {
		if strings.TrimSpace(p.URL) == "" {
			return spi.PolicyVerdict{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "params.url is required",
			}
		}
		return evaluateNetworkTarget(p.URL), nil
	})

	spi.RegisterOp(h.guard, "evaluate-file-write", func(_ context.Context, p spi.PolicyEvaluateFileWriteParams, _ spi.WireRequestContext) (spi.PolicyVerdict, *spi.WireError) {
		if strings.TrimSpace(p.Path) == "" {
			return spi.PolicyVerdict{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "params.path is required",
			}
		}
		return evaluateFileWriteTarget(p.Path), nil
	})
}

type dlpRuleDescriptor struct {
	Category string
	Severity string
}

func dlpSeverityRank(sev string) int {
	switch strings.ToLower(strings.TrimSpace(sev)) {
	case "critical":
		return 4
	case "high":
		return 3
	case "medium":
		return 2
	case "low":
		return 1
	default:
		return 3
	}
}

func classifyDLPRule(rule string) dlpRuleDescriptor {
	switch rule {
	case "private-key", "nats-nkey-seed":
		return dlpRuleDescriptor{Category: "private-key", Severity: "critical"}
	case "aws-access-key", "cloud-account-key":
		return dlpRuleDescriptor{Category: "cloud-credential", Severity: "critical"}
	case "enroll-bundle", "sensitive-field":
		return dlpRuleDescriptor{Category: "secret-bundle", Severity: "critical"}
	case "github-token", "slack-token", "slack-webhook", "jira-token", "google-api-key", "llm-api-key":
		return dlpRuleDescriptor{Category: "api-token", Severity: "high"}
	case "jwt", "bearer-token", "basic-auth", "url-credentials":
		return dlpRuleDescriptor{Category: "auth-credential", Severity: "high"}
	case "registered-secret", "credential-assignment":
		return dlpRuleDescriptor{Category: "credential", Severity: "high"}
	default:
		return dlpRuleDescriptor{Category: "secret", Severity: "high"}
	}
}

func maskPreviewString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 10 {
		return "***"
	}
	return trimmed[:3] + "***" + trimmed[len(trimmed)-2:]
}

func extractRulePreview(ruleName, text string) *string {
	for _, r := range secrets.Rules {
		if r.Name != ruleName || r.Pattern == nil {
			continue
		}
		if ruleName == "credential-assignment" {
			masked := "***"
			return &masked
		}
		if m := r.Pattern.FindString(text); m != "" {
			masked := maskPreviewString(m)
			return &masked
		}
	}
	masked := "***"
	return &masked
}

func appendDLPTextFindings(out []spi.DLPFinding, pathLabel *string, text string) []spi.DLPFinding {
	hits := secrets.Scan(text)
	for _, ruleName := range hits {
		meta := classifyDLPRule(ruleName)
		msg := fmt.Sprintf("matched %s rule (%s)", ruleName, meta.Category)
		out = append(out, spi.DLPFinding{
			RuleID:       "agent-bus-dlp-" + ruleName,
			Category:     meta.Category,
			Severity:     meta.Severity,
			Path:         pathLabel,
			MatchPreview: extractRulePreview(ruleName, text),
			Message:      &msg,
		})
	}
	return out
}

func isAlreadyRedactedValue(s, replacement string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || trimmed == "[REDACTED]" || trimmed == "[redacted]" {
		return true
	}
	if replacement != "" && trimmed == replacement {
		return true
	}
	return strings.HasPrefix(trimmed, "[redacted:") && strings.HasSuffix(trimmed, "]")
}

func scanPayloadValue(out []spi.DLPFinding, path string, val any) []spi.DLPFinding {
	switch typed := val.(type) {
	case string:
		p := path
		return appendDLPTextFindings(out, &p, typed)
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			childVal := typed[k]
			if secrets.SecretFields[k] {
				if strVal, ok := childVal.(string); ok && isAlreadyRedactedValue(strVal, "") {
					continue
				}
				if childVal != nil {
					meta := classifyDLPRule("sensitive-field")
					cp := childPath
					masked := "***"
					msg := fmt.Sprintf("sensitive field %q must be redacted or removed", k)
					out = append(out, spi.DLPFinding{
						RuleID:       "agent-bus-dlp-sensitive-field",
						Category:     meta.Category,
						Severity:     meta.Severity,
						Path:         &cp,
						MatchPreview: &masked,
						Message:      &msg,
					})
					continue
				}
			}
			out = scanPayloadValue(out, childPath, childVal)
		}
	case []any:
		for i, item := range typed {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			out = scanPayloadValue(out, childPath, item)
		}
	}
	return out
}

func redactTextValue(text, replacement string) (string, bool) {
	if replacement == "" {
		replacement = "[REDACTED]"
	}
	scrubbed := secrets.ScrubText(text, "")
	for _, r := range secrets.Rules {
		scrubbed = strings.ReplaceAll(scrubbed, "[redacted:"+r.Name+"]", replacement)
	}
	scrubbed = strings.ReplaceAll(scrubbed, "[redacted]", replacement)
	return scrubbed, scrubbed != text
}

func redactPayloadValue(path string, val any, replacement string, findings []spi.DLPFinding) (any, bool, []spi.DLPFinding) {
	switch typed := val.(type) {
	case string:
		p := path
		findings = appendDLPTextFindings(findings, &p, typed)
		redacted, changed := redactTextValue(typed, replacement)
		return redacted, changed, findings
	case map[string]any:
		keys := make([]string, 0, len(typed))
		for k := range typed {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(typed))
		anyChanged := false
		for _, k := range keys {
			childPath := k
			if path != "" {
				childPath = path + "." + k
			}
			childVal := typed[k]
			if secrets.SecretFields[k] {
				if strVal, ok := childVal.(string); ok && isAlreadyRedactedValue(strVal, replacement) {
					out[k] = childVal
					continue
				}
				if childVal != nil {
					meta := classifyDLPRule("sensitive-field")
					cp := childPath
					masked := "***"
					msg := fmt.Sprintf("sensitive field %q redacted", k)
					findings = append(findings, spi.DLPFinding{
						RuleID:       "agent-bus-dlp-sensitive-field",
						Category:     meta.Category,
						Severity:     meta.Severity,
						Path:         &cp,
						MatchPreview: &masked,
						Message:      &msg,
					})
					out[k] = replacement
					anyChanged = true
					continue
				}
			}
			redactedChild, childChanged, nextFindings := redactPayloadValue(childPath, childVal, replacement, findings)
			findings = nextFindings
			if childChanged {
				anyChanged = true
			}
			out[k] = redactedChild
		}
		return out, anyChanged, findings
	case []any:
		out := make([]any, len(typed))
		anyChanged := false
		for i, item := range typed {
			childPath := fmt.Sprintf("%s[%d]", path, i)
			redactedChild, childChanged, nextFindings := redactPayloadValue(childPath, item, replacement, findings)
			findings = nextFindings
			if childChanged {
				anyChanged = true
			}
			out[i] = redactedChild
		}
		return out, anyChanged, findings
	default:
		return val, false, findings
	}
}

func parsePayloadJSONObject(raw json.RawMessage) (map[string]any, bool, *spi.WireError) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false, nil
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return nil, false, &spi.WireError{
			Code:    spi.ErrInvalidParams,
			Message: "params.payload must be a JSON object or null",
		}
	}
	return obj, true, nil
}

func (h *MultiContractSPIHandler) registerDLPOps() {
	prov := "agent-bus-dlp"

	spi.RegisterOp(h.dlp, "scan-payload", func(_ context.Context, p spi.DLPScanPayloadParams, _ spi.WireRequestContext) (spi.DLPScanResult, *spi.WireError) {
		payloadObj, hasPayload, wireErr := parsePayloadJSONObject(p.Payload)
		if wireErr != nil {
			return spi.DLPScanResult{}, wireErr
		}
		hasText := p.Text != nil
		hasLegacyFields := len(p.Fields) > 0
		if !hasText && !hasPayload && !hasLegacyFields {
			return spi.DLPScanResult{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "at least one of params.text or params.payload is required",
			}
		}

		findings := make([]spi.DLPFinding, 0)
		if hasText {
			pLabel := "text"
			findings = appendDLPTextFindings(findings, &pLabel, *p.Text)
		}
		if hasPayload {
			findings = scanPayloadValue(findings, "payload", payloadObj)
		}
		if hasLegacyFields {
			keys := make([]string, 0, len(p.Fields))
			for k := range p.Fields {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				pLabel := "fields." + k
				findings = appendDLPTextFindings(findings, &pLabel, p.Fields[k])
			}
		}

		threshold := dlpSeverityRank("low")
		if strings.TrimSpace(p.FailOnSeverity) != "" {
			threshold = dlpSeverityRank(p.FailOnSeverity)
		}
		decision := spi.PolicyAllow
		var reason *string
		if len(findings) > 0 {
			maxRank := 0
			for _, f := range findings {
				if r := dlpSeverityRank(f.Severity); r > maxRank {
					maxRank = r
				}
			}
			if maxRank >= threshold {
				decision = spi.PolicyDeny
				rs := fmt.Sprintf("DLP scan detected %d finding(s) meeting severity threshold (%s)", len(findings), findings[0].RuleID)
				reason = &rs
			} else {
				decision = spi.PolicyAsk
				rs := fmt.Sprintf("DLP scan detected %d finding(s) below deny threshold (%s)", len(findings), findings[0].RuleID)
				reason = &rs
			}
		}

		return spi.DLPScanResult{
			Decision:     decision,
			Clean:        len(findings) == 0,
			Findings:     findings,
			FindingCount: len(findings),
			Reason:       reason,
			Provider:     &prov,
			FailClosed:   true,
		}, nil
	})

	spi.RegisterOp(h.dlp, "redact-payload", func(_ context.Context, p spi.DLPRedactPayloadParams, _ spi.WireRequestContext) (spi.DLPRedactResult, *spi.WireError) {
		payloadObj, hasPayload, wireErr := parsePayloadJSONObject(p.Payload)
		if wireErr != nil {
			return spi.DLPRedactResult{}, wireErr
		}
		hasText := p.Text != nil
		if !hasText && !hasPayload {
			return spi.DLPRedactResult{}, &spi.WireError{
				Code:    spi.ErrInvalidParams,
				Message: "at least one of params.text or params.payload is required",
			}
		}

		replacement := p.Replacement
		if replacement == "" {
			replacement = "[REDACTED]"
		}

		findings := make([]spi.DLPFinding, 0)
		changed := false
		var redactedTextPtr *string
		if hasText {
			pLabel := "text"
			findings = appendDLPTextFindings(findings, &pLabel, *p.Text)
			scrubbed, textChanged := redactTextValue(*p.Text, replacement)
			if textChanged {
				changed = true
			}
			redactedTextPtr = &scrubbed
		}

		var redactedPayloadRaw json.RawMessage
		if hasPayload {
			redactedAny, payloadChanged, nextFindings := redactPayloadValue("payload", payloadObj, replacement, findings)
			findings = nextFindings
			if payloadChanged {
				changed = true
			}
			encoded, err := json.Marshal(redactedAny)
			if err != nil {
				return spi.DLPRedactResult{}, &spi.WireError{
					Code:    spi.ErrInternal,
					Message: "failed to encode redacted payload",
				}
			}
			redactedPayloadRaw = encoded
		}

		return spi.DLPRedactResult{
			Clean:           len(findings) == 0,
			Changed:         changed,
			RedactedText:    redactedTextPtr,
			RedactedPayload: redactedPayloadRaw,
			Findings:        findings,
			FindingCount:    len(findings),
			Provider:        &prov,
		}, nil
	})
}

// RegisterDefaultSPIProviders writes agent-messaging@1, context-provider@1, policy-guard@1 and dlp-sanitizer@0.1
// provider descriptors into the active SPI home (guarded against clobbering global user SPI home from tests).
func RegisterDefaultSPIProviders(env map[string]string, execCmd string, execArgs []string, healthPath string) ([]string, error) {
	if env == nil {
		env = spi.EnvFromOS()
	}
	if !spi.CanWriteGlobalSPIRegistry(env) {
		return nil, nil
	}
	sockPath := spi.DefaultSocketPath(env)
	if strings.TrimSpace(execCmd) == "" {
		exe, err := os.Executable()
		if err == nil && exe != "" {
			execCmd = exe
			execArgs = []string{"spi", "exec"}
			healthPath = exe
		}
	}
	descriptors := []spi.ProviderDescriptor{
		spi.BuildAgentMessagingDescriptor(spi.AgentMessagingDescriptorOptions{
			Version:    version.Version,
			SocketPath: sockPath,
			Command:    execCmd,
			Args:       execArgs,
			HealthPath: healthPath,
		}),
		spi.BuildContextProviderDescriptor(spi.DescriptorOptions{
			Version:    version.Version,
			Command:    execCmd,
			Args:       execArgs,
			HealthPath: healthPath,
		}),
		spi.BuildPolicyGuardDescriptor(spi.DescriptorOptions{
			Version:    version.Version,
			Command:    execCmd,
			Args:       execArgs,
			HealthPath: healthPath,
		}),
		spi.BuildDLPSanitizerDescriptor(spi.DescriptorOptions{
			Version:    version.Version,
			Command:    execCmd,
			Args:       execArgs,
			HealthPath: healthPath,
		}),
	}
	var written []string
	for _, desc := range descriptors {
		f, err := spi.RegisterProvider(desc, env)
		if err != nil {
			return written, err
		}
		written = append(written, f)
	}
	return written, nil
}

// ServeSPIUnixSocket starts the agent-messaging@1 Unix domain socket server on socketPath.
func ServeSPIUnixSocket(ctx context.Context, opts SPIProviderOptions, socketPath string) error {
	if socketPath == "" {
		socketPath = spi.DefaultSocketPath(opts.Env)
	}
	opts.Transport = "ipc"
	handler := NewMultiContractSPIHandler(opts)
	return handler.ServerFor(spi.ContractAgentMessaging).ServeSessionSocket(ctx, socketPath, handler.opts.Env)
}
