// Package errors defines the canonical Agent Bus error taxonomy and BusError type
// so CLI, MCP, router, authority, and ExtensionHost handlers branch reliably on
// code, category, retryable flag, CLI exit status, and JSON-RPC MCP error code.
package errors

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
)

// Category classifies a BusError for retry, exit-code, and MCP handling.
type Category string

const (
	CategoryUsage     Category = "usage"
	CategoryConfig    Category = "config"
	CategoryAuth      Category = "auth"
	CategoryPolicy    Category = "policy"
	CategoryNotFound  Category = "not_found"
	CategoryConflict  Category = "conflict"
	CategoryTransient Category = "transient"
	CategoryProtocol  Category = "protocol"
	CategoryEnvelope  Category = "envelope"
	CategoryExtension Category = "extension"
	CategoryInternal  Category = "internal"
)

const (
	CLIExitOK      = 0
	CLIExitError   = 1
	CLIExitUsage   = 2
	CLIExitTimeout = 3
	CLIExitPartial = 4

	MCPInvalidParams = -32602
	MCPServerError   = -32000
)

// Meta describes the canonical properties of an error code.
type Meta struct {
	Code      string   `json:"code"`
	Category  Category `json:"category"`
	Retryable bool     `json:"retryable"`
	CLIExit   int      `json:"cliExit"`
	MCPCode   int      `json:"mcpCode"`
}

func def(code string, cat Category, retryable bool) Meta {
	exit := CLIExitError
	if cat == CategoryUsage {
		exit = CLIExitUsage
	}
	mcpCode := MCPServerError
	if cat == CategoryUsage || cat == CategoryEnvelope {
		mcpCode = MCPInvalidParams
	}
	return Meta{
		Code:      code,
		Category:  cat,
		Retryable: retryable,
		CLIExit:   exit,
		MCPCode:   mcpCode,
	}
}

// Catalog maps every canonical error code to its metadata.
var Catalog = map[string]Meta{
	// usage / invalid input
	"usage":                 def("usage", CategoryUsage, false),
	"ambiguous_address":     def("ambiguous_address", CategoryUsage, false),
	"ambiguous_request":     def("ambiguous_request", CategoryUsage, false),
	"bad_adapters":          def("bad_adapters", CategoryUsage, false),
	"bad_address":           def("bad_address", CategoryUsage, false),
	"bad_agent":             def("bad_agent", CategoryUsage, false),
	"bad_approver_address":  def("bad_approver_address", CategoryUsage, false),
	"bad_cursor":            def("bad_cursor", CategoryUsage, false),
	"bad_id":                def("bad_id", CategoryUsage, false),
	"bad_key":               def("bad_key", CategoryUsage, false),
	"bad_limit":             def("bad_limit", CategoryUsage, false),
	"bad_may_send":          def("bad_may_send", CategoryUsage, false),
	"bad_metadata":          def("bad_metadata", CategoryUsage, false),
	"bad_operation":         def("bad_operation", CategoryUsage, false),
	"bad_posted_at":         def("bad_posted_at", CategoryUsage, false),
	"bad_request":           def("bad_request", CategoryUsage, false),
	"bad_response_key":      def("bad_response_key", CategoryUsage, false),
	"bad_retention":         def("bad_retention", CategoryUsage, false),
	"bad_role":              def("bad_role", CategoryUsage, false),
	"bad_room":              def("bad_room", CategoryUsage, false),
	"bad_room_name":         def("bad_room_name", CategoryUsage, false),
	"bad_room_refs":         def("bad_room_refs", CategoryUsage, false),
	"bad_status":            def("bad_status", CategoryUsage, false),
	"bad_subject":           def("bad_subject", CategoryUsage, false),
	"bad_submission":        def("bad_submission", CategoryUsage, false),
	"blob_ambiguous":        def("blob_ambiguous", CategoryUsage, false),
	"blob_kind":             def("blob_kind", CategoryUsage, false),
	"blob_malformed":        def("blob_malformed", CategoryUsage, false),
	"blob_none":             def("blob_none", CategoryUsage, false),
	"blob_too_large":        def("blob_too_large", CategoryUsage, false),
	"blob_version":          def("blob_version", CategoryUsage, false),
	"blob_wrong_kind":       def("blob_wrong_kind", CategoryUsage, false),
	"cas_invalid_key":       def("cas_invalid_key", CategoryUsage, false),
	"confirm_fingerprint":   def("confirm_fingerprint", CategoryUsage, false),
	"invalid_machine_line":  def("invalid_machine_line", CategoryUsage, false),
	"invalid_name":          def("invalid_name", CategoryUsage, false),
	"invalid_url":           def("invalid_url", CategoryUsage, false),
	"no_recipient":          def("no_recipient", CategoryUsage, false),
	"session_ambiguous":     def("session_ambiguous", CategoryUsage, false),

	// config / setup
	"ambiguous_rule":        def("ambiguous_rule", CategoryConfig, false),
	"archive_ambiguous":     def("archive_ambiguous", CategoryUsage, false),
	"backup_ambiguous":      def("backup_ambiguous", CategoryUsage, false),
	"backup_invalid":        def("backup_invalid", CategoryConfig, false),
	"storage_conflict":      def("storage_conflict", CategoryConfig, false),
	"archive_incomplete":    def("archive_incomplete", CategoryConfig, false),
	"archive_invalid":       def("archive_invalid", CategoryConfig, false),
	"log_permanent":         def("log_permanent", CategoryConfig, false),
	"archive_unsupported":   def("archive_unsupported", CategoryConfig, false),
	"auto_disabled":         def("auto_disabled", CategoryConfig, false),
	"bad_adapter":           def("bad_adapter", CategoryConfig, false),
	"bad_config":            def("bad_config", CategoryConfig, false),
	"bad_source":            def("bad_source", CategoryConfig, false),
	"bad_store":             def("bad_store", CategoryConfig, false),
	"bad_stream":            def("bad_stream", CategoryConfig, false),
	"invalid_file":          def("invalid_file", CategoryConfig, false),
	"no_adapter":            def("no_adapter", CategoryConfig, false),
	"no_adapters":           def("no_adapters", CategoryConfig, false),
	"no_agent":              def("no_agent", CategoryConfig, false),
	"no_approver_address":   def("no_approver_address", CategoryConfig, false),
	"no_approvers":          def("no_approvers", CategoryConfig, false),
	"no_channel":            def("no_channel", CategoryConfig, false),
	"no_config_path":        def("no_config_path", CategoryConfig, false),
	"no_registry_file":      def("no_registry_file", CategoryConfig, false),
	"no_rule":               def("no_rule", CategoryConfig, false),
	"project_config_present": def("project_config_present", CategoryConfig, false),
	"read_only":             def("read_only", CategoryConfig, false),
	"room_route_inactive":   def("room_route_inactive", CategoryConfig, false),
	"rooms_unsupported":     def("rooms_unsupported", CategoryConfig, false),
	"rule_expired":          def("rule_expired", CategoryConfig, false),
	"store_in_repo":         def("store_in_repo", CategoryConfig, false),
	"store_readonly":        def("store_readonly", CategoryConfig, false),
	"unsupported_retention": def("unsupported_retention", CategoryConfig, false),

	// auth / trust / identity / credentials
	"ack_signer_unknown":    def("ack_signer_unknown", CategoryAuth, true),
	"approver_key_missing":  def("approver_key_missing", CategoryAuth, false),
	"bad_identity":          def("bad_identity", CategoryAuth, false),
	"bad_signature_domain":  def("bad_signature_domain", CategoryAuth, false),
	"claim_invalid":         def("claim_invalid", CategoryAuth, false),
	"credential_missing":    def("credential_missing", CategoryAuth, false),
	"digest_mismatch":       def("digest_mismatch", CategoryAuth, false),
	"fingerprint_mismatch":  def("fingerprint_mismatch", CategoryAuth, false),
	"grant_bad_signature":   def("grant_bad_signature", CategoryAuth, false),
	"grant_expired":         def("grant_expired", CategoryAuth, false),
	"grant_malformed":       def("grant_malformed", CategoryAuth, false),
	"grant_not_from_approver": def("grant_not_from_approver", CategoryAuth, false),
	"grant_replayed":        def("grant_replayed", CategoryAuth, false),
	"grant_undecryptable":   def("grant_undecryptable", CategoryAuth, false),
	"grant_untrusted_signer": def("grant_untrusted_signer", CategoryAuth, false),
	"grant_wrong_recipient": def("grant_wrong_recipient", CategoryAuth, false),
	"identity":              def("identity", CategoryAuth, false),
	"identity_binding":      def("identity_binding", CategoryAuth, false),
	"identity_mismatch":     def("identity_mismatch", CategoryAuth, false),
	"insecure_permissions":  def("insecure_permissions", CategoryAuth, false),
	"inviter_revoked":       def("inviter_revoked", CategoryAuth, false),
	"mailbox_identity":      def("mailbox_identity", CategoryAuth, false),
	"no_credentials":        def("no_credentials", CategoryAuth, false),
	"no_private_key":        def("no_private_key", CategoryAuth, false),
	"request_expired":       def("request_expired", CategoryAuth, false),
	"request_too_old":       def("request_too_old", CategoryAuth, false),
	"symlink_rejected":      def("symlink_rejected", CategoryAuth, false),
	"unknown_sender":        def("unknown_sender", CategoryAuth, false),
	"untrusted_endpoint":    def("untrusted_endpoint", CategoryAuth, false),
	"wrong_approver":        def("wrong_approver", CategoryAuth, false),

	// policy / admission / RBAC
	"adapters_not_allowed": def("adapters_not_allowed", CategoryPolicy, false),
	"agent_not_enrollable": def("agent_not_enrollable", CategoryPolicy, false),
	"claim_required":       def("claim_required", CategoryPolicy, false),
	"enroll_only":          def("enroll_only", CategoryPolicy, false),
	"forbidden":            def("forbidden", CategoryPolicy, false),
	"interceptor_bypass":   def("interceptor_bypass", CategoryPolicy, false),
	"is_approver":          def("is_approver", CategoryPolicy, false),
	"name_required":        def("name_required", CategoryPolicy, false),
	"not_allowed":          def("not_allowed", CategoryPolicy, false),
	"not_approver":         def("not_approver", CategoryPolicy, false),
	"not_invited":              def("not_invited", CategoryPolicy, false),
	"not_member":               def("not_member", CategoryPolicy, false),
	"plain_language_violation": def("plain_language_violation", CategoryPolicy, false),
	"room_archived":            def("room_archived", CategoryPolicy, false),
	"secret_detected":      def("secret_detected", CategoryPolicy, false),
	"self_approval":        def("self_approval", CategoryPolicy, false),
	"self_revoke":          def("self_revoke", CategoryPolicy, false),
	"shared_forbidden":     def("shared_forbidden", CategoryPolicy, false),
	"ssrf_blocked":         def("ssrf_blocked", CategoryPolicy, false),
	"too_many_rooms":       def("too_many_rooms", CategoryPolicy, false),
	"where_not_allowed":    def("where_not_allowed", CategoryPolicy, false),

	// not_found
	"no_pending_request": def("no_pending_request", CategoryNotFound, false),
	"storage_not_found":  def("storage_not_found", CategoryNotFound, false),
	"backup_not_found":   def("backup_not_found", CategoryNotFound, false),
	"archive_not_found":  def("archive_not_found", CategoryNotFound, false),
	"no_room":            def("no_room", CategoryNotFound, false),
	"no_such_request":    def("no_such_request", CategoryNotFound, false),
	"not_claimed":        def("not_claimed", CategoryNotFound, false),
	"not_found":          def("not_found", CategoryNotFound, false),
	"unknown_adapter":    def("unknown_adapter", CategoryNotFound, false),
	"unknown_agent":      def("unknown_agent", CategoryNotFound, false),
	"unknown_recipient":  def("unknown_recipient", CategoryNotFound, false),

	// conflict / concurrency / CAS
	"address_collision":      def("address_collision", CategoryConflict, false),
	"agent_exists":           def("agent_exists", CategoryConflict, false),
	"already_granted":        def("already_granted", CategoryConflict, false),
	"already_spent":          def("already_spent", CategoryConflict, false),
	"cas_conflict":           def("cas_conflict", CategoryConflict, true),
	"claim_conflict":         def("claim_conflict", CategoryConflict, false),
	"claim_lost":             def("claim_lost", CategoryConflict, true),
	"claimed_elsewhere":      def("claimed_elsewhere", CategoryConflict, true),
	"competing_key":          def("competing_key", CategoryConflict, false),
	"directory_full":         def("directory_full", CategoryConflict, false),
	"directory_invalid":      def("directory_invalid", CategoryConflict, false),
	"enrollment_in_progress": def("enrollment_in_progress", CategoryConflict, false),
	"exists":                 def("exists", CategoryConflict, false),
	"kv_conflict":            def("kv_conflict", CategoryConflict, true),
	"lease_busy":             def("lease_busy", CategoryConflict, true),
	"lease_held":             def("lease_held", CategoryConflict, true),
	"lease_lost":             def("lease_lost", CategoryConflict, true),
	"name_taken":             def("name_taken", CategoryConflict, false),
	"name_unavailable":       def("name_unavailable", CategoryConflict, false),
	"recipients_changed":     def("recipients_changed", CategoryConflict, false),
	"request_pending":        def("request_pending", CategoryConflict, false),
	"room_conflict":          def("room_conflict", CategoryConflict, false),
	"stale_lease":            def("stale_lease", CategoryConflict, true),
	"submission_conflict":    def("submission_conflict", CategoryConflict, false),

	// transient / network / lock / availability
	"aborted":               def("aborted", CategoryTransient, true),
	"bad_response":          def("bad_response", CategoryTransient, true),
	"busy":                  def("busy", CategoryTransient, true),
	"delivery_failed":       def("delivery_failed", CategoryTransient, true),
	"dlp_unavailable":       def("dlp_unavailable", CategoryTransient, true),
	"directory_busy":        def("directory_busy", CategoryTransient, true),
	"directory_offline":     def("directory_offline", CategoryTransient, true),
	"exec_failed":           def("exec_failed", CategoryTransient, true),
	"http_error":            def("http_error", CategoryTransient, true),
	"incomplete_history":    def("incomplete_history", CategoryTransient, true),
	"kv_list":               def("kv_list", CategoryTransient, true),
	"mailbox_list":          def("mailbox_list", CategoryTransient, true),
	"storage_unavailable":   def("storage_unavailable", CategoryTransient, true),
	"archive_failed":        def("archive_failed", CategoryTransient, true),
	"nats_unavailable":      def("nats_unavailable", CategoryTransient, true),
	"network":               def("network", CategoryTransient, true),
	"pagination_stalled":    def("pagination_stalled", CategoryTransient, true),
	"partial":               def("partial", CategoryTransient, true),
	"partial_delivery":      def("partial_delivery", CategoryTransient, true),
	"pool_closed":           def("pool_closed", CategoryTransient, true),
	"rate_limited":          def("rate_limited", CategoryTransient, true),
	"sink_unavailable":      def("sink_unavailable", CategoryTransient, true),
	"slack_error":           def("slack_error", CategoryTransient, true),
	"store_failed":          def("store_failed", CategoryTransient, true),
	"timeout":               def("timeout", CategoryTransient, true),
	"unconfirmed_recipient": def("unconfirmed_recipient", CategoryTransient, true),

	// protocol
	"invalid_protocol":          def("invalid_protocol", CategoryProtocol, false),
	"protocol_busy":             def("protocol_busy", CategoryProtocol, true),
	"protocol_closed":           def("protocol_closed", CategoryProtocol, false),
	"protocol_conflict":         def("protocol_conflict", CategoryProtocol, true),
	"protocol_context_required": def("protocol_context_required", CategoryProtocol, false),
	"protocol_forbidden":        def("protocol_forbidden", CategoryProtocol, false),
	"protocol_invalid":          def("protocol_invalid", CategoryProtocol, false),
	"protocol_keys":             def("protocol_keys", CategoryProtocol, false),
	"protocol_not_found":        def("protocol_not_found", CategoryProtocol, false),
	"protocol_offline":          def("protocol_offline", CategoryProtocol, true),
	"protocol_receipt":          def("protocol_receipt", CategoryProtocol, false),
	"protocol_revision":         def("protocol_revision", CategoryProtocol, true),
	"protocol_rewind":           def("protocol_rewind", CategoryProtocol, false),
	"protocol_rule":             def("protocol_rule", CategoryProtocol, false),
	"protocol_staged":           def("protocol_staged", CategoryProtocol, false),
	"protocol_stale":            def("protocol_stale", CategoryProtocol, true),
	"protocol_too_large":        def("protocol_too_large", CategoryProtocol, false),
	"protocol_unversioned":      def("protocol_unversioned", CategoryProtocol, false),
	"unsupported_protocol":      def("unsupported_protocol", CategoryProtocol, false),

	// envelope
	"bad_event":          def("bad_event", CategoryEnvelope, false),
	"file_too_large":     def("file_too_large", CategoryEnvelope, false),
	"frame_too_large":    def("frame_too_large", CategoryEnvelope, false),
	"invalid_canonical":  def("invalid_canonical", CategoryEnvelope, false),
	"invalid_envelope":   def("invalid_envelope", CategoryEnvelope, false),
	"invalid_json":       def("invalid_json", CategoryEnvelope, false),
	"invalid_log":        def("invalid_log", CategoryEnvelope, false),
	"invalid_text":       def("invalid_text", CategoryEnvelope, false),
	"kv_too_large":       def("kv_too_large", CategoryEnvelope, false),
	"loop_limit":         def("loop_limit", CategoryEnvelope, false),
	"not_recordable":     def("not_recordable", CategoryEnvelope, false),
	"operation_replayed": def("operation_replayed", CategoryEnvelope, false),
	"response_too_large": def("response_too_large", CategoryEnvelope, false),
	"too_large":          def("too_large", CategoryEnvelope, false),

	// extension
	"bad_extension":           def("bad_extension", CategoryExtension, false),
	"extension_error":         def("extension_error", CategoryExtension, true),
	"extension_failed":        def("extension_failed", CategoryExtension, true),
	"extension_unhealthy":     def("extension_unhealthy", CategoryExtension, true),
	"process_exited":          def("process_exited", CategoryExtension, true),
	"webhook_delivery_failed": def("webhook_delivery_failed", CategoryExtension, true),

	// internal
	"interceptor_error": def("interceptor_error", CategoryInternal, false),
	"internal":          def("internal", CategoryInternal, false),
}

var defaultMeta = Catalog["internal"]

// BusError is the canonical error type across all agent-bus packages.
type BusError struct {
	Code      string
	Message   string
	Details   any
	Category  Category
	Retryable bool
	CLIExit   int
	MCPCode   int
	Cause     error
}

// New constructs a BusError populated from the canonical error catalog.
func New(code, message string, details ...any) *BusError {
	meta, ok := Catalog[code]
	if !ok {
		meta = defaultMeta
		if code == "" {
			code = "internal"
		}
		meta.Code = code
	}
	var d any
	if len(details) > 0 {
		d = details[0]
	}
	return &BusError{
		Code:      code,
		Message:   message,
		Details:   d,
		Category:  meta.Category,
		Retryable: meta.Retryable,
		CLIExit:   meta.CLIExit,
		MCPCode:   meta.MCPCode,
	}
}

// Wrap wraps an underlying error with a canonical BusError code.
func Wrap(code, message string, cause error) *BusError {
	err := New(code, message)
	err.Cause = cause
	return err
}

func (e *BusError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

func (e *BusError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// AsBusError extracts a *BusError from err if present.
func AsBusError(err error) (*BusError, bool) {
	var be *BusError
	if errors.As(err, &be) && be != nil {
		return be, true
	}
	return nil, false
}

// HasCode returns true if err (or any wrapped error) is a BusError with the given code.
func HasCode(err error, code string) bool {
	be, ok := AsBusError(err)
	return ok && be.Code == code
}

// Classify classifies any error into canonical Meta.
func Classify(err error) Meta {
	if err == nil {
		return defaultMeta
	}
	if be, ok := AsBusError(err); ok {
		if m, exists := Catalog[be.Code]; exists {
			return m
		}
		cat := be.Category
		if cat == "" {
			cat = CategoryInternal
		}
		exit := be.CLIExit
		if exit == 0 {
			exit = CLIExitError
		}
		mcpCode := be.MCPCode
		if mcpCode == 0 {
			mcpCode = MCPServerError
		}
		return Meta{
			Code:      be.Code,
			Category:  cat,
			Retryable: be.Retryable,
			CLIExit:   exit,
			MCPCode:   mcpCode,
		}
	}
	if errors.Is(err, os.ErrNotExist) {
		return def("ENOENT", CategoryNotFound, false)
	}
	if errors.Is(err, os.ErrExist) {
		return def("EEXIST", CategoryConflict, false)
	}
	if errors.Is(err, os.ErrPermission) {
		return def("EACCES", CategoryAuth, false)
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return def("ETIMEDOUT", CategoryTransient, true)
		}
		return def("network", CategoryTransient, true)
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "timeout") || strings.Contains(msg, "connection refused") || strings.Contains(msg, "connection reset") {
		return def("network", CategoryTransient, true)
	}
	return defaultMeta
}

// IsRetryable reports whether err is a transient/retryable failure.
func IsRetryable(err error) bool {
	return Classify(err).Retryable
}

// FormatJSON returns a structured JSON error payload map {ok:false, code, message}.
func FormatJSON(err error) map[string]any {
	if be, ok := AsBusError(err); ok {
		return map[string]any{
			"ok":      false,
			"code":    be.Code,
			"message": be.Message,
		}
	}
	return map[string]any{
		"ok":      false,
		"code":    Classify(err).Code,
		"message": err.Error(),
	}
}

// FormatUsage wraps usage error construction cleanly.
func FormatUsage(format string, args ...any) *BusError {
	return New("usage", fmt.Sprintf(format, args...))
}
