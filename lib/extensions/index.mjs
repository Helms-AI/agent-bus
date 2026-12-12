import { BusError } from '../errors.mjs';
import { createTypeRegistry } from '../registry-table.mjs';
import { checkExtension } from './base.mjs';
import { FakeExtension } from './fake.mjs';
import { SlackExtension } from './slack.mjs';
import { SubprocessExtension } from './subprocess.mjs';
import { WebhookExtension } from './webhook.mjs';
import { WiretapExtension } from './wiretap.mjs';

/**
 * Fixed registry table of supported Backbone Extensions (GoF Factory).
 * Built with `createTypeRegistry` for prototype-pollution immunity and scoped SDK overlays.
 * Configuration files select a registered type name; arbitrary module paths are never loaded.
 */
export const EXTENSION_REGISTRY = createTypeRegistry(
  'extension',
  {
    slack: (name, cfg, ctx = {}) => new SlackExtension({
      name,
      mode: cfg.mode ?? 'replicate',
      channel: cfg.channel,
      users: cfg.users,
      display_names: cfg.display_names,
      icon_emoji: cfg.icon_emoji,
      human_to: cfg.human_to,
      max_size: cfg.max_size,
      poll_ms: cfg.poll_ms,
      min_interval_ms: cfg.min_interval_ms,
      lookback_hours: cfg.lookback_hours,
      api_base: cfg.api_base,
      watch_agents: cfg.watch_agents,
      max_adapters: cfg.max_adapters,
      touch_on_poll: cfg.touch_on_poll,
      debug: cfg.debug,
      rooms: cfg.rooms,
      markers: cfg.markers,
      enabled: cfg.enabled,
      agent: cfg.agent ?? ctx.agent,
      admins: ctx.admins,
      agentIds: ctx.agentIds,
      env: ctx.env,
      adapter: ctx.adapter,
      adapterFactory: ctx.adapterFactory,
    }),
    wiretap: (name, cfg, ctx = {}) => new WiretapExtension({
      name,
      mode: cfg.mode ?? 'tap',
      path: cfg.path,
      include_kinds: cfg.include_kinds,
      max_events: cfg.max_events,
      rooms: cfg.rooms,
      markers: cfg.markers,
      enabled: cfg.enabled,
      onRecord: ctx.onRecord,
    }),
    webhook: (name, cfg, ctx = {}) => new WebhookExtension({
      name,
      mode: cfg.mode ?? 'replicate',
      url: cfg.url,
      health_url: cfg.health_url,
      health_method: cfg.health_method,
      secret_env: cfg.secret_env,
      headers: cfg.headers,
      include_kinds: cfg.include_kinds,
      timeout_ms: cfg.timeout_ms,
      max_retries: cfg.max_retries,
      batch_size: cfg.batch_size,
      allow_http: cfg.allow_http,
      allow_private: cfg.allow_private,
      rooms: cfg.rooms,
      markers: cfg.markers,
      enabled: cfg.enabled,
      env: ctx.env,
      httpClient: ctx.httpClient,
      now: ctx.now,
    }),
    subprocess: (name, cfg, ctx = {}) => new SubprocessExtension({
      name,
      mode: cfg.mode ?? 'replicate',
      projection: cfg.projection,
      command: cfg.command,
      args: cfg.args,
      cwd: cfg.cwd,
      sha256: cfg.sha256,
      sha256_file: cfg.sha256_file,
      env_vars: cfg.env_vars,
      timeout_ms: cfg.timeout_ms,
      shutdown_timeout_ms: cfg.shutdown_timeout_ms,
      max_frame_bytes: cfg.max_frame_bytes,
      max_inbound_queue: cfg.max_inbound_queue,
      config: cfg.config,
      capabilities: cfg.capabilities,
      rooms: cfg.rooms,
      markers: cfg.markers,
      enabled: cfg.enabled,
      env: ctx.env,
    }),
    fake: (name, cfg, ctx = {}) => new FakeExtension({
      name,
      mode: cfg.mode ?? 'replicate',
      rooms: cfg.rooms,
      markers: cfg.markers,
      enabled: cfg.enabled,
      max_events: cfg.max_events,
      onReceive: ctx.onReceive,
      failOn: ctx.failOn,
      failStart: ctx.failStart,
      failHealth: ctx.failHealth,
      failInbound: ctx.failInbound,
    }),
  },
  {
    validate: (ext) => checkExtension(ext),
    errorCode: 'bad_config',
  },
);

/** Backwards-compatible frozen view of built-in extension factories. */
export const EXTENSION_TYPES = EXTENSION_REGISTRY.asObject();

/**
 * Instantiate and validate a configured BackboneExtension from EXTENSION_REGISTRY.
 */
export function createExtension(name, cfg = {}, ctx = {}) {
  const type = cfg?.type ?? name;
  if (cfg?.projection !== undefined && type !== 'subprocess') {
    throw new BusError('bad_config', 'extension projection requires a subprocess tap');
  }
  if (!EXTENSION_REGISTRY.has(type)) {
    throw new BusError(
      'bad_config',
      `extension "${name}" has unknown type "${String(type)}" (known: ${EXTENSION_REGISTRY.types().join(', ')})`,
    );
  }
  return EXTENSION_REGISTRY.create(type, name, cfg, ctx);
}
