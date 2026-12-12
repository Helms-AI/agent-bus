import path from 'node:path';
import { checkApiBase } from './adapters/slack.mjs';
import { ADAPTER_NAME_RE, AGENT_RE, MARKER_RE } from './envelope.mjs';
import { BusError } from './errors.mjs';
import { EXTENSION_MODES } from './extensions/base.mjs';
import { EXTENSION_REGISTRY } from './extensions/index.mjs';
import { WEBHOOK_KINDS } from './extensions/webhook.mjs';
import { WIRETAP_KINDS } from './extensions/wiretap.mjs';
import { validateEndpointUrl } from './net/http-client.mjs';
import { scan } from './secrets.mjs';
import { isPlainObject } from './util.mjs';

const COMMON_KEYS = ['type', 'mode', 'enabled', 'rooms', 'markers', 'backbone', 'agent'];
const TYPE_KEYS = {
  slack: [
    ...COMMON_KEYS,
    'channel',
    'users',
    'display_names',
    'icon_emoji',
    'human_to',
    'max_size',
    'poll_ms',
    'min_interval_ms',
    'lookback_hours',
    'api_base',
    'watch_agents',
    'max_adapters',
    'touch_on_poll',
    'debug',
  ],
  wiretap: [...COMMON_KEYS, 'path', 'include_kinds', 'max_events'],
  webhook: [
    ...COMMON_KEYS,
    'url',
    'secret_env',
    'headers',
    'include_kinds',
    'timeout_ms',
    'max_retries',
    'batch_size',
    'allow_http',
    'allow_private',
    'health_url',
    'health_method',
  ],
  subprocess: [
    ...COMMON_KEYS,
    'projection',
    'command',
    'args',
    'cwd',
    'sha256',
    'sha256_file',
    'env_vars',
    'timeout_ms',
    'shutdown_timeout_ms',
    'max_frame_bytes',
    'max_inbound_queue',
    'config',
  ],
  fake: [...COMMON_KEYS, 'max_events', 'label'],
};
const SECRET_KEY_RE = /^(?:token|bot_token|app_token|password|passwd|secret|api_key|access_key|client_secret|private_key|credentials|signing_key|webhook_secret)$/i;
const ENV_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const SHA256_RE = /^[a-f0-9]{64}$/;
const SLACK_USER_RE = /^[UW][A-Z0-9]{8,12}$/;
const ROOM_FILTER_RE = /^[a-z0-9*?_-]{1,80}$/;
const RESERVED_WEBHOOK_HEADERS = new Set([
  'host',
  'content-type',
  'content-length',
  'x-agent-bus-event',
  'x-agent-bus-delivery',
  'x-agent-bus-timestamp',
  'x-agent-bus-signature-256',
]);

function assertNoRawSecrets(name, value, pathPrefix = '', fail) {
  if (typeof value === 'string') {
    const hits = scan(value);
    if (hits.length > 0) {
      fail(`extension "${name}" config${pathPrefix ? ` (${pathPrefix})` : ''} appears to contain a raw secret (${hits.join(', ')}); use environment variables`);
    }
    return;
  }
  if (Array.isArray(value)) {
    for (let i = 0; i < value.length; i++) {
      assertNoRawSecrets(name, value[i], `${pathPrefix}[${i}]`, fail);
    }
    return;
  }
  if (isPlainObject(value)) {
    for (const [k, v] of Object.entries(value)) {
      const nextPath = pathPrefix ? `${pathPrefix}.${k}` : k;
      if (SECRET_KEY_RE.test(k)) {
        fail(`extension "${name}" may not put secrets in config (${nextPath}); use environment variables`);
      }
      assertNoRawSecrets(name, v, nextPath, fail);
    }
  }
}

export function validateExtensionsConfig(cfg) {
  if (cfg.extensions === undefined) return;
  const fail = (message) => {
    throw new BusError('bad_config', message);
  };
  if (!isPlainObject(cfg.extensions)) {
    fail('extensions must be an object mapping extension names to configurations');
  }
  for (const [name, ext] of Object.entries(cfg.extensions)) {
    if (!ADAPTER_NAME_RE.test(name)) {
      fail(`extension name "${name}" must be 1-32 lowercase letters, digits, or hyphens`);
    }
    if (!isPlainObject(ext)) {
      fail(`extension "${name}" must be an object`);
    }
    assertNoRawSecrets(name, ext, '', fail);

    const type = ext.type ?? name;
    if (typeof type !== 'string' || !EXTENSION_REGISTRY.has(type)) {
      fail(`extension "${name}" has unknown type "${String(type)}" (known: ${EXTENSION_REGISTRY.types().join(', ')})`);
    }
    const allowedKeys = TYPE_KEYS[type] ?? COMMON_KEYS;
    for (const key of Object.keys(ext)) {
      if (!allowedKeys.includes(key)) {
        fail(`extension "${name}" (${type}) has unknown option "${key}"`);
      }
    }
    if (ext.enabled !== undefined && typeof ext.enabled !== 'boolean') {
      fail(`extension "${name}".enabled must be true or false`);
    }
    if (ext.mode !== undefined) {
      if (!EXTENSION_MODES.includes(ext.mode)) {
        fail(`extension "${name}".mode must be one of ${EXTENSION_MODES.join(', ')}`);
      }
      if (type === 'wiretap' && ext.mode !== 'tap') {
        fail(`wiretap extension "${name}" only supports mode "tap"`);
      }
      if (type === 'slack' && !['replicate', 'bridge'].includes(ext.mode)) {
        fail(`slack extension "${name}" only supports mode "replicate" or "bridge"`);
      }
      if (type === 'webhook' && !['replicate', 'tap'].includes(ext.mode)) {
        fail(`webhook extension "${name}" only supports mode "replicate" or "tap"`);
      }
    }
    if (ext.agent !== undefined && (typeof ext.agent !== 'string' || !AGENT_RE.test(ext.agent))) {
      fail(`extension "${name}".agent must be a valid agent id`);
    }
    if (ext.backbone !== undefined) {
      if (typeof ext.backbone !== 'string' || !ADAPTER_NAME_RE.test(ext.backbone)) {
        fail(`extension "${name}".backbone must be a valid adapter name`);
      }
      const target = cfg.adapters?.[ext.backbone];
      if (!target || (target.type ?? ext.backbone) !== 'nats') {
        fail(`extension "${name}".backbone "${ext.backbone}" must name a configured NATS adapter`);
      }
    }
    if (ext.rooms !== undefined) {
      if (!Array.isArray(ext.rooms) || ext.rooms.length > 256 || ext.rooms.some((r) => typeof r !== 'string' || !ROOM_FILTER_RE.test(r))) {
        fail(`extension "${name}".rooms must be a list of room names or glob patterns`);
      }
    }
    if (ext.markers !== undefined) {
      if (!Array.isArray(ext.markers) || ext.markers.length > 256 || ext.markers.some((m) => typeof m !== 'string' || !MARKER_RE.test(m))) {
        fail(`extension "${name}".markers must be a list of valid upper-case markers`);
      }
    }

    if (type === 'wiretap') {
      if (ext.path !== undefined && (typeof ext.path !== 'string' || !ext.path || !path.isAbsolute(ext.path))) {
        fail(`wiretap extension "${name}".path must be a non-empty file path`);
      }
      if (ext.include_kinds !== undefined) {
        if (!Array.isArray(ext.include_kinds) || ext.include_kinds.some((k) => !WIRETAP_KINDS.includes(k))) {
          fail(`wiretap extension "${name}".include_kinds must be a subset of ${WIRETAP_KINDS.join(', ')}`);
        }
      }
      if (ext.max_events !== undefined && (!Number.isInteger(ext.max_events) || ext.max_events < 0 || ext.max_events > 1_000_000)) {
        fail(`wiretap extension "${name}".max_events must be an integer from 0 to 1000000`);
      }
    } else if (type === 'slack') {
      if (ext.channel !== undefined && ext.channel !== null && (typeof ext.channel !== 'string' || !ext.channel.length)) {
        fail(`slack extension "${name}".channel must be a non-empty string`);
      }
      if (ext.human_to !== undefined && ext.human_to !== null && (typeof ext.human_to !== 'string' || !AGENT_RE.test(ext.human_to))) {
        fail(`slack extension "${name}".human_to must be a valid agent id`);
      }
      if (ext.api_base !== undefined) checkApiBase(ext.api_base);
      if (ext.users !== undefined) {
        if (!isPlainObject(ext.users) || Object.entries(ext.users).some(([k, v]) => !AGENT_RE.test(k) || typeof v !== 'string' || !SLACK_USER_RE.test(v))) {
          fail(`slack extension "${name}".users must map agent ids to Slack user ids`);
        }
      }
      if (ext.display_names !== undefined) {
        if (!isPlainObject(ext.display_names) || Object.entries(ext.display_names).some(([k, v]) => !AGENT_RE.test(k) || typeof v !== 'string')) {
          fail(`slack extension "${name}".display_names must map agent ids to display names`);
        }
      }
      if (ext.icon_emoji !== undefined && ext.icon_emoji !== null && typeof ext.icon_emoji !== 'string') {
        fail(`slack extension "${name}".icon_emoji must be a string`);
      }
      if (ext.watch_agents !== undefined) {
        if (!Array.isArray(ext.watch_agents) || ext.watch_agents.some((a) => typeof a !== 'string' || !AGENT_RE.test(a))) {
          fail(`slack extension "${name}".watch_agents must be a list of valid agent ids`);
        }
      }
      if (ext.max_size !== undefined && (!Number.isInteger(ext.max_size) || ext.max_size < 1 || ext.max_size > 1_048_576)) {
        fail(`slack extension "${name}".max_size must be an integer from 1 to 1048576`);
      }
      if (ext.poll_ms !== undefined && (!Number.isFinite(ext.poll_ms) || ext.poll_ms <= 0 || ext.poll_ms > 3_600_000)) {
        fail(`slack extension "${name}".poll_ms must be positive and at most 3600000`);
      }
      if (ext.min_interval_ms !== undefined && (!Number.isFinite(ext.min_interval_ms) || ext.min_interval_ms < 0 || ext.min_interval_ms > 60_000)) {
        fail(`slack extension "${name}".min_interval_ms must be 0-60000`);
      }
      if (ext.lookback_hours !== undefined && (!Number.isFinite(ext.lookback_hours) || ext.lookback_hours <= 0 || ext.lookback_hours > 8760)) {
        fail(`slack extension "${name}".lookback_hours must be positive and at most 8760`);
      }
      if (ext.max_adapters !== undefined && (!Number.isInteger(ext.max_adapters) || ext.max_adapters < 1 || ext.max_adapters > 1024)) {
        fail(`slack extension "${name}".max_adapters must be an integer from 1 to 1024`);
      }
      if (ext.touch_on_poll !== undefined && typeof ext.touch_on_poll !== 'boolean') {
        fail(`slack extension "${name}".touch_on_poll must be true or false`);
      }
      if (ext.debug !== undefined && typeof ext.debug !== 'boolean') {
        fail(`slack extension "${name}".debug must be true or false`);
      }
    } else if (type === 'webhook') {
      if (ext.allow_http !== undefined && typeof ext.allow_http !== 'boolean') {
        fail(`webhook extension "${name}".allow_http must be true or false`);
      }
      if (ext.allow_private !== undefined && typeof ext.allow_private !== 'boolean') {
        fail(`webhook extension "${name}".allow_private must be true or false`);
      }
      if (typeof ext.url !== 'string' || !ext.url.trim()) {
        fail(`webhook extension "${name}".url must be a non-empty URL`);
      }
      const urlOpts = { allowHttp: Boolean(ext.allow_http), allowPrivate: Boolean(ext.allow_private) };
      try {
        validateEndpointUrl(ext.url, urlOpts);
      } catch (err) {
        fail(`webhook extension "${name}".url: ${err.message}`);
      }
      if (ext.health_url !== undefined && ext.health_url !== null) {
        if (typeof ext.health_url !== 'string' || !ext.health_url.trim()) {
          fail(`webhook extension "${name}".health_url must be a non-empty URL`);
        }
        try {
          validateEndpointUrl(ext.health_url, urlOpts);
        } catch (err) {
          fail(`webhook extension "${name}".health_url: ${err.message}`);
        }
      }
      if (ext.health_method !== undefined) {
        if (typeof ext.health_method !== 'string' || !['GET', 'HEAD'].includes(ext.health_method.toUpperCase())) {
          fail(`webhook extension "${name}".health_method must be GET or HEAD`);
        }
      }
      if (ext.secret_env !== undefined && ext.secret_env !== null) {
        if (typeof ext.secret_env !== 'string' || !ENV_NAME_RE.test(ext.secret_env)) {
          fail(`webhook extension "${name}".secret_env must be a valid environment variable name`);
        }
      }
      if (ext.headers !== undefined) {
        if (!isPlainObject(ext.headers)) {
          fail(`webhook extension "${name}".headers must be an object mapping header names to strings`);
        }
        for (const [hk, hv] of Object.entries(ext.headers)) {
          if (typeof hk !== 'string' || !hk.trim() || typeof hv !== 'string') {
            fail(`webhook extension "${name}".headers must map non-empty header names to strings`);
          }
          if (RESERVED_WEBHOOK_HEADERS.has(hk.toLowerCase())) {
            fail(`webhook extension "${name}".headers cannot override reserved header "${hk}"`);
          }
        }
      }
      if (ext.include_kinds !== undefined) {
        if (!Array.isArray(ext.include_kinds) || ext.include_kinds.some((k) => !WEBHOOK_KINDS.includes(k))) {
          fail(`webhook extension "${name}".include_kinds must be a subset of ${WEBHOOK_KINDS.join(', ')}`);
        }
      }
      if (ext.timeout_ms !== undefined && (!Number.isFinite(ext.timeout_ms) || ext.timeout_ms <= 0 || ext.timeout_ms > 120_000)) {
        fail(`webhook extension "${name}".timeout_ms must be positive and at most 120000`);
      }
      if (ext.max_retries !== undefined && (!Number.isInteger(ext.max_retries) || ext.max_retries < 0 || ext.max_retries > 10)) {
        fail(`webhook extension "${name}".max_retries must be an integer from 0 to 10`);
      }
      if (ext.batch_size !== undefined && (!Number.isInteger(ext.batch_size) || ext.batch_size < 1 || ext.batch_size > 1000)) {
        fail(`webhook extension "${name}".batch_size must be an integer from 1 to 1000`);
      }
    } else if (type === 'subprocess') {
      if (ext.projection !== undefined && (ext.projection !== 'metrics' || ext.mode !== 'tap')) {
        fail(`subprocess extension "${name}".projection must be metrics and requires tap mode`);
      }
      if (typeof ext.command !== 'string' || !ext.command.trim() || ext.command.includes('\u0000')) {
        fail(`subprocess extension "${name}".command must be a non-empty executable path or command`);
      }
      if (ext.args !== undefined) {
        if (!Array.isArray(ext.args) || ext.args.length > 256 || ext.args.some((a) => typeof a !== 'string')) {
          fail(`subprocess extension "${name}".args must be an array of strings`);
        }
      }
      if (ext.cwd !== undefined && ext.cwd !== null && (typeof ext.cwd !== 'string' || !ext.cwd.trim())) {
        fail(`subprocess extension "${name}".cwd must be a non-empty string`);
      }
      if (ext.sha256 !== undefined && ext.sha256 !== null && (typeof ext.sha256 !== 'string' || !SHA256_RE.test(ext.sha256))) {
        fail(`subprocess extension "${name}".sha256 must be a 64-character lowercase hex digest`);
      }
      if (ext.sha256_file !== undefined && ext.sha256_file !== null && (typeof ext.sha256_file !== 'string' || !ext.sha256_file.trim())) {
        fail(`subprocess extension "${name}".sha256_file must be a non-empty file path`);
      }
      if (ext.env_vars !== undefined) {
        if (!Array.isArray(ext.env_vars) || ext.env_vars.length > 128 || ext.env_vars.some((k) => typeof k !== 'string' || !ENV_NAME_RE.test(k))) {
          fail(`subprocess extension "${name}".env_vars must be a list of valid environment variable names`);
        }
      }
      if (ext.timeout_ms !== undefined && (!Number.isFinite(ext.timeout_ms) || ext.timeout_ms <= 0 || ext.timeout_ms > 300_000)) {
        fail(`subprocess extension "${name}".timeout_ms must be positive and at most 300000`);
      }
      if (ext.shutdown_timeout_ms !== undefined && (!Number.isFinite(ext.shutdown_timeout_ms) || ext.shutdown_timeout_ms <= 0 || ext.shutdown_timeout_ms > 60_000)) {
        fail(`subprocess extension "${name}".shutdown_timeout_ms must be positive and at most 60000`);
      }
      if (ext.max_frame_bytes !== undefined && (!Number.isInteger(ext.max_frame_bytes) || ext.max_frame_bytes < 1024 || ext.max_frame_bytes > 16_777_216)) {
        fail(`subprocess extension "${name}".max_frame_bytes must be an integer from 1024 to 16777216`);
      }
      if (ext.max_inbound_queue !== undefined && (!Number.isInteger(ext.max_inbound_queue) || ext.max_inbound_queue < 1 || ext.max_inbound_queue > 65_536)) {
        fail(`subprocess extension "${name}".max_inbound_queue must be an integer from 1 to 65536`);
      }
      if (ext.config !== undefined && !isPlainObject(ext.config)) {
        fail(`subprocess extension "${name}".config must be a plain object`);
      }
    } else if (type === 'fake') {
      if (ext.max_events !== undefined && (!Number.isInteger(ext.max_events) || ext.max_events < 0 || ext.max_events > 1_000_000)) {
        fail(`fake extension "${name}".max_events must be an integer from 0 to 1000000`);
      }
      if (ext.label !== undefined && typeof ext.label !== 'string') {
        fail(`fake extension "${name}".label must be a string`);
      }
    }
  }
}
