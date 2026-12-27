// Canonical error taxonomy and one error type for every bus refusal, so callers,
// CLI, MCP, and ExtensionHost retry/DLQ pipelines can branch reliably on `code`,
// `category`, `retryable`, `cliExit`, and `mcpCode`.

export const ERROR_CATEGORIES = Object.freeze([
  'usage',
  'config',
  'auth',
  'policy',
  'not_found',
  'conflict',
  'transient',
  'protocol',
  'envelope',
  'extension',
  'internal',
]);

const CLI_EXIT_ERROR = 1;
const CLI_EXIT_USAGE = 2;
const MCP_INVALID_PARAMS = -32602;
const MCP_SERVER_ERROR = -32000;

const define = (code, category, retryable = false, opts = {}) =>
  Object.freeze({
    code,
    category,
    retryable: Boolean(retryable),
    cliExit: opts.cliExit ?? (category === 'usage' ? CLI_EXIT_USAGE : CLI_EXIT_ERROR),
    mcpCode: opts.mcpCode ?? (category === 'usage' || category === 'envelope' ? MCP_INVALID_PARAMS : MCP_SERVER_ERROR),
  });

const CATALOG = [
  // ---------- usage / invalid input ----------
  define('usage', 'usage'),
  define('ambiguous_address', 'usage'),
  define('ambiguous_request', 'usage'),
  define('bad_adapters', 'usage'),
  define('bad_address', 'usage'),
  define('bad_agent', 'usage'),
  define('bad_approver_address', 'usage'),
  define('bad_cursor', 'usage'),
  define('bad_id', 'usage'),
  define('bad_key', 'usage'),
  define('bad_limit', 'usage'),
  define('bad_may_send', 'usage'),
  define('bad_metadata', 'usage'),
  define('bad_operation', 'usage'),
  define('bad_posted_at', 'usage'),
  define('bad_request', 'usage'),
  define('bad_response_key', 'usage'),
  define('bad_retention', 'usage'),
  define('bad_role', 'usage'),
  define('bad_room', 'usage'),
  define('bad_room_name', 'usage'),
  define('bad_room_refs', 'usage'),
  define('bad_status', 'usage'),
  define('bad_subject', 'usage'),
  define('bad_submission', 'usage'),
  define('blob_ambiguous', 'usage'),
  define('blob_kind', 'usage'),
  define('blob_malformed', 'usage'),
  define('blob_none', 'usage'),
  define('blob_too_large', 'usage'),
  define('blob_version', 'usage'),
  define('blob_wrong_kind', 'usage'),
  define('cas_invalid_key', 'usage'),
  define('confirm_fingerprint', 'usage'),
  define('invalid_name', 'usage'),
  define('invalid_url', 'usage'),
  define('no_recipient', 'usage'),
  define('session_ambiguous', 'usage'),

  // ---------- config / setup ----------
  define('ambiguous_rule', 'config'),
  define('archive_unsupported', 'config'),
  define('auto_disabled', 'config'),
  define('bad_adapter', 'config'),
  define('bad_config', 'config'),
  define('bad_source', 'config'),
  define('bad_store', 'config'),
  define('bad_stream', 'config'),
  define('invalid_file', 'config'),
  define('no_adapter', 'config'),
  define('no_adapters', 'config'),
  define('no_agent', 'config'),
  define('no_approver_address', 'config'),
  define('no_approvers', 'config'),
  define('no_channel', 'config'),
  define('no_config_path', 'config'),
  define('no_registry_file', 'config'),
  define('no_rule', 'config'),
  define('project_config_present', 'config'),
  define('read_only', 'config'),
  define('room_route_inactive', 'config'),
  define('rooms_unsupported', 'config'),
  define('rule_expired', 'config'),
  define('store_in_repo', 'config'),
  define('store_readonly', 'config'),
  define('unsupported_retention', 'config'),

  // ---------- auth / trust / identity / credentials ----------
  define('ack_signer_unknown', 'auth', true),
  define('approver_key_missing', 'auth'),
  define('bad_identity', 'auth'),
  define('bad_signature_domain', 'auth'),
  define('claim_invalid', 'auth'),
  define('credential_missing', 'auth'),
  define('digest_mismatch', 'auth'),
  define('fingerprint_mismatch', 'auth'),
  define('grant_bad_signature', 'auth'),
  define('grant_expired', 'auth'),
  define('grant_malformed', 'auth'),
  define('grant_not_from_approver', 'auth'),
  define('grant_replayed', 'auth'),
  define('grant_undecryptable', 'auth'),
  define('grant_untrusted_signer', 'auth'),
  define('grant_wrong_recipient', 'auth'),
  define('identity', 'auth'),
  define('identity_binding', 'auth'),
  define('identity_mismatch', 'auth'),
  define('insecure_permissions', 'auth'),
  define('inviter_revoked', 'auth'),
  define('mailbox_identity', 'auth'),
  define('no_credentials', 'auth'),
  define('no_private_key', 'auth'),
  define('request_expired', 'auth'),
  define('request_too_old', 'auth'),
  define('symlink_rejected', 'auth'),
  define('unknown_sender', 'auth'),
  define('untrusted_endpoint', 'auth'),
  define('wrong_approver', 'auth'),

  // ---------- policy / admission / RBAC ----------
  define('adapters_not_allowed', 'policy'),
  define('agent_not_enrollable', 'policy'),
  define('claim_required', 'policy'),
  define('enroll_only', 'policy'),
  define('forbidden', 'policy'),
  define('interceptor_bypass', 'policy'),
  define('is_approver', 'policy'),
  define('name_required', 'policy'),
  define('not_allowed', 'policy'),
  define('not_approver', 'policy'),
  define('not_invited', 'policy'),
  define('not_member', 'policy'),
  define('room_archived', 'policy'),
  define('secret_detected', 'policy'),
  define('self_approval', 'policy'),
  define('self_revoke', 'policy'),
  define('shared_forbidden', 'policy'),
  define('ssrf_blocked', 'policy'),
  define('too_many_rooms', 'policy'),
  define('where_not_allowed', 'policy'),

  // ---------- not_found ----------
  define('no_pending_request', 'not_found'),
  define('no_room', 'not_found'),
  define('no_such_request', 'not_found'),
  define('not_claimed', 'not_found'),
  define('not_found', 'not_found'),
  define('unknown_adapter', 'not_found'),
  define('unknown_agent', 'not_found'),
  define('unknown_recipient', 'not_found'),

  // ---------- conflict / concurrency / CAS ----------
  define('address_collision', 'conflict'),
  define('agent_exists', 'conflict'),
  define('already_granted', 'conflict'),
  define('already_spent', 'conflict'),
  define('cas_conflict', 'conflict', true),
  define('claim_conflict', 'conflict'),
  define('claim_lost', 'conflict', true),
  define('claimed_elsewhere', 'conflict', true),
  define('competing_key', 'conflict'),
  define('directory_full', 'conflict'),
  define('directory_invalid', 'conflict'),
  define('enrollment_in_progress', 'conflict'),
  define('exists', 'conflict'),
  define('kv_conflict', 'conflict', true),
  define('lease_busy', 'conflict', true),
  define('lease_held', 'conflict', true),
  define('lease_lost', 'conflict', true),
  define('name_taken', 'conflict'),
  define('name_unavailable', 'conflict'),
  define('recipients_changed', 'conflict'),
  define('request_pending', 'conflict'),
  define('room_conflict', 'conflict'),
  define('stale_lease', 'conflict', true),
  define('submission_conflict', 'conflict'),

  // ---------- transient / network / lock / availability ----------
  define('aborted', 'transient', true),
  define('bad_response', 'transient', true),
  define('busy', 'transient', true),
  define('delivery_failed', 'transient', true),
  define('directory_busy', 'transient', true),
  define('directory_offline', 'transient', true),
  define('exec_failed', 'transient', true),
  define('http_error', 'transient', true),
  define('incomplete_history', 'transient', true),
  define('kv_list', 'transient', true),
  define('mailbox_list', 'transient', true),
  define('nats_unavailable', 'transient', true),
  define('network', 'transient', true),
  define('pagination_stalled', 'transient', true),
  define('partial', 'transient', true),
  define('partial_delivery', 'transient', true),
  define('pool_closed', 'transient', true),
  define('rate_limited', 'transient', true),
  define('sink_unavailable', 'transient', true),
  define('slack_error', 'transient', true),
  define('store_failed', 'transient', true),
  define('timeout', 'transient', true),
  define('unconfirmed_recipient', 'transient', true),

  // ---------- protocol ----------
  define('invalid_protocol', 'protocol'),
  define('protocol_busy', 'protocol', true),
  define('protocol_closed', 'protocol'),
  define('protocol_conflict', 'protocol', true),
  define('protocol_context_required', 'protocol'),
  define('protocol_forbidden', 'protocol'),
  define('protocol_invalid', 'protocol'),
  define('protocol_keys', 'protocol'),
  define('protocol_not_found', 'protocol'),
  define('protocol_offline', 'protocol', true),
  define('protocol_receipt', 'protocol'),
  define('protocol_revision', 'protocol', true),
  define('protocol_rewind', 'protocol'),
  define('protocol_rule', 'protocol'),
  define('protocol_staged', 'protocol'),
  define('protocol_stale', 'protocol', true),
  define('protocol_too_large', 'protocol'),
  define('protocol_unversioned', 'protocol'),
  define('unsupported_protocol', 'protocol'),

  // ---------- envelope ----------
  define('bad_event', 'envelope'),
  define('file_too_large', 'envelope'),
  define('frame_too_large', 'envelope'),
  define('invalid_canonical', 'envelope'),
  define('invalid_envelope', 'envelope'),
  define('invalid_json', 'envelope'),
  define('invalid_log', 'envelope'),
  define('invalid_text', 'envelope'),
  define('kv_too_large', 'envelope'),
  define('loop_limit', 'envelope'),
  define('not_recordable', 'envelope'),
  define('operation_replayed', 'envelope'),
  define('response_too_large', 'envelope'),
  define('too_large', 'envelope'),

  // ---------- extension ----------
  define('bad_extension', 'extension'),
  define('extension_error', 'extension', true),
  define('extension_failed', 'extension', true),
  define('extension_unhealthy', 'extension', true),
  define('process_exited', 'extension', true),
  define('webhook_delivery_failed', 'extension', true),

  // ---------- internal ----------
  define('interceptor_error', 'internal'),
  define('internal', 'internal'),
];

export const ERROR_CODES = Object.freeze(
  Object.fromEntries(CATALOG.map((entry) => [entry.code, entry])),
);

const DEFAULT_META = ERROR_CODES.internal;

const TRANSIENT_NODE_CODES = new Set([
  'ETIMEDOUT',
  'ESOCKETTIMEDOUT',
  'ECONNRESET',
  'ECONNREFUSED',
  'ECONNABORTED',
  'EPIPE',
  'EAI_AGAIN',
  'ENOTFOUND',
  'ENETUNREACH',
  'EHOSTUNREACH',
  'ENETDOWN',
  'EHOSTDOWN',
  'EBUSY',
  'EAGAIN',
  'EWOULDBLOCK',
  'EMFILE',
  'ENFILE',
  'UND_ERR_CONNECT_TIMEOUT',
  'UND_ERR_HEADERS_TIMEOUT',
  'UND_ERR_BODY_TIMEOUT',
  'UND_ERR_SOCKET',
  'TIMEOUT',
  'CONNECTION_CLOSED',
  'DISCONNECT',
  'SERVER_NOT_AVAILABLE',
  'NO_RESPONDERS',
]);

const AUTH_NODE_CODES = new Set(['EACCES', 'EPERM']);

/**
 * One error type for every refusal, so callers (CLI, MCP, ExtensionHost, SDK)
 * can branch reliably on `code`, `category`, `retryable`, `cliExit`, and `mcpCode`.
 */
export class BusError extends Error {
  constructor(code, message, details) {
    super(message);
    this.name = 'BusError';
    this.code = code;
    if (details !== undefined) this.details = details;
    const meta = typeof code === 'string' && Object.hasOwn(ERROR_CODES, code)
      ? ERROR_CODES[code]
      : DEFAULT_META;
    Object.defineProperties(this, {
      category: { value: meta.category, enumerable: true, writable: false, configurable: false },
      retryable: { value: meta.retryable, enumerable: true, writable: false, configurable: false },
      cliExit: { value: meta.cliExit, enumerable: true, writable: false, configurable: false },
      mcpCode: { value: meta.mcpCode, enumerable: true, writable: false, configurable: false },
    });
  }
}

/**
 * Classify a BusError or generic/Node/HTTP error into canonical ErrorCodeInfo metadata.
 */
export function classifyError(err, seen = new WeakSet()) {
  if (!err || typeof err !== 'object') return DEFAULT_META;
  if (seen.has(err)) return DEFAULT_META;
  seen.add(err);

  if (err instanceof BusError) {
    if (typeof err.code === 'string' && Object.hasOwn(ERROR_CODES, err.code)) {
      return ERROR_CODES[err.code];
    }
    return Object.freeze({
      code: typeof err.code === 'string' && err.code ? err.code : 'internal',
      category: err.category ?? 'internal',
      retryable: Boolean(err.retryable),
      cliExit: err.cliExit ?? CLI_EXIT_ERROR,
      mcpCode: err.mcpCode ?? MCP_SERVER_ERROR,
    });
  }

  const rawCode = err.code;
  if (typeof rawCode === 'string' && Object.hasOwn(ERROR_CODES, rawCode)) {
    return ERROR_CODES[rawCode];
  }
  if (typeof rawCode === 'string' && TRANSIENT_NODE_CODES.has(rawCode)) {
    return define(rawCode, 'transient', true);
  }
  if (typeof rawCode === 'string' && AUTH_NODE_CODES.has(rawCode)) {
    return define(rawCode, 'auth', false);
  }
  if (rawCode === 'ENOENT') {
    return define('ENOENT', 'not_found', false);
  }
  if (rawCode === 'EEXIST') {
    return define('EEXIST', 'conflict', false);
  }

  const status = Number.isInteger(err.status) ? err.status : Number.isInteger(err.statusCode) ? err.statusCode : null;
  if (status !== null) {
    if (status === 408 || status === 429 || (status >= 500 && status <= 599)) {
      return define(`http_${status}`, 'transient', true);
    }
    if (status === 401 || status === 403) {
      return define(`http_${status}`, 'auth', false);
    }
    if (status === 404) {
      return define(`http_${status}`, 'not_found', false);
    }
    if (status === 409) {
      return define(`http_${status}`, 'conflict', false);
    }
    if (status === 400 || status === 422) {
      return define(`http_${status}`, 'usage', false);
    }
  }

  if (err.name === 'AbortError' || err.name === 'TimeoutError') {
    return define(err.name, 'transient', true);
  }

  if (err.cause && typeof err.cause === 'object') {
    const inner = classifyError(err.cause, seen);
    if (inner !== DEFAULT_META) return inner;
  }

  if (typeof rawCode === 'string' && rawCode) {
    return define(rawCode, 'internal', false);
  }
  return DEFAULT_META;
}

/** Return true when `err` represents a transient/retryable failure. */
export function isRetryableError(err) {
  return Boolean(classifyError(err).retryable);
}
