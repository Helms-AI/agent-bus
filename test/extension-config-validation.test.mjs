import assert from 'node:assert/strict';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { validateExtensionsConfig } from '../lib/extension-config.mjs';

test('extension configuration accepts each runtime and retains operator-supplied options', () => {
  const config = {
    adapters: { backbone: { type: 'nats' } },
    extensions: {
      slack: {
        mode: 'bridge', enabled: true, agent: 'reviewer', backbone: 'backbone',
        rooms: ['review-*', 'ops?'], markers: ['QUESTION', 'ANSWER'],
        channel: 'review-queue', human_to: 'reviewer', api_base: 'https://slack.com/api/',
        users: { reviewer: 'U000000000' }, display_names: { reviewer: 'Reviewer' }, icon_emoji: ':bell:',
        watch_agents: ['reviewer'], max_size: 1048576, poll_ms: 3600000, min_interval_ms: 0,
        lookback_hours: 8760, max_adapters: 1024, touch_on_poll: false, debug: false,
      },
      wiretap: { mode: 'tap', path: join(tmpdir(), 'events.ndjson'), include_kinds: ['post', 'archive'], max_events: 0 },
      webhook: {
        mode: 'replicate', url: 'https://relay.example/events', health_url: 'https://relay.example/health',
        health_method: 'head', secret_env: 'FIXTURE_WEBHOOK_KEY', include_kinds: ['post'],
        headers: { 'X-Source': 'room-audit' }, allow_http: false, allow_private: false,
        timeout_ms: 120000, max_retries: 10, batch_size: 1000,
      },
      subprocess: {
        mode: 'tap', projection: 'metrics', command: 'node', args: ['worker.mjs'], cwd: tmpdir(),
        sha256: 'b'.repeat(64), sha256_file: 'worker.mjs', env_vars: ['FIXTURE_WORKER_MODE'],
        timeout_ms: 300000, shutdown_timeout_ms: 60000, max_frame_bytes: 16777216,
        max_inbound_queue: 65536, config: { labels: ['room', { active: true }] },
      },
      fake: { mode: 'tap', max_events: 1000000, label: 'review' },
    },
  };
  const original = structuredClone(config);
  validateExtensionsConfig(config);
  validateExtensionsConfig({});
  assert.deepEqual(config, original);
});

test('extension configuration checks names, registration, routing and credentials before startup', () => {
  /** @type {ReadonlyArray<readonly [unknown, RegExp]>} */
  const invalid = [
    [[], /extensions must be an object/],
    [{ 'Room Audit': {} }, /extension name/],
    [{ audit: false }, /must be an object/],
    [{ audit: { type: 'missing' } }, /unknown type/],
    [{ audit: { type: 'fake', extraneous: true } }, /unknown option/],
    [{ fake: { enabled: 'yes' } }, /enabled must be/],
    [{ fake: { mode: 'other' } }, /mode must be one of/],
    [{ wiretap: { mode: 'replicate' } }, /only supports mode "tap"/],
    [{ slack: { mode: 'tap' } }, /only supports mode "replicate" or "bridge"/],
    [{ webhook: { mode: 'bridge' } }, /only supports mode "replicate" or "tap"/],
    [{ fake: { agent: 'two words' } }, /agent must be a valid agent id/],
    [{ fake: { backbone: 'two words' } }, /backbone must be a valid adapter name/],
    [{ fake: { backbone: 'missing' } }, /must name a configured NATS adapter/],
    [{ fake: { backbone: 'local' } }, /must name a configured NATS adapter/],
    [{ fake: { rooms: ['room with spaces'] } }, /rooms must be a list/],
    [{ fake: { markers: ['lowercase'] } }, /markers must be a list/],
    [{ subprocess: { command: 'node', config: { options: [{ password: 'demo' }] } } }, /options\[0\]\.password/],
  ];
  for (const [extensions, message] of invalid) {
    assert.throws(() => validateExtensionsConfig({ extensions, adapters: { local: { type: 'local' } } }), {
      code: 'bad_config', message,
    });
  }
});

test('extension configuration rejects invalid backend-specific options with actionable field diagnostics', () => {
  /** @type {ReadonlyArray<readonly [string, object, RegExp]>} */
  const invalid = [
    ['wiretap', { path: 'relative.ndjson' }, /\.path must be/],
    ['wiretap', { include_kinds: ['unrecognized'] }, /\.include_kinds must be/],
    ['wiretap', { max_events: -1 }, /\.max_events must be/],
    ['slack', { channel: '' }, /\.channel must be/],
    ['slack', { human_to: 'two words' }, /\.human_to must be/],
    ['slack', { users: { reviewer: 'unknown' } }, /\.users must map/],
    ['slack', { display_names: { reviewer: 5 } }, /\.display_names must map/],
    ['slack', { icon_emoji: false }, /\.icon_emoji must be/],
    ['slack', { watch_agents: [9] }, /\.watch_agents must be/],
    ['slack', { max_size: 1048577 }, /\.max_size must be/],
    ['slack', { poll_ms: 0 }, /\.poll_ms must be/],
    ['slack', { min_interval_ms: -1 }, /\.min_interval_ms must be/],
    ['slack', { lookback_hours: 8761 }, /\.lookback_hours must be/],
    ['slack', { max_adapters: 1.5 }, /\.max_adapters must be/],
    ['slack', { touch_on_poll: 1 }, /\.touch_on_poll must be/],
    ['slack', { debug: null }, /\.debug must be/],
    ['webhook', { allow_http: 'yes' }, /\.allow_http must be/],
    ['webhook', { allow_private: 'yes' }, /\.allow_private must be/],
    ['webhook', { url: ' ' }, /\.url must be/],
    ['webhook', { url: 'file:///tmp/output' }, /\.url:/],
    ['webhook', { health_url: 42 }, /\.health_url must be/],
    ['webhook', { health_url: 'file:///tmp/health' }, /\.health_url:/],
    ['webhook', { health_method: 'post' }, /\.health_method must be/],
    ['webhook', { secret_env: 'wrong-name' }, /\.secret_env must be/],
    ['webhook', { headers: [] }, /\.headers must be an object/],
    ['webhook', { headers: { ' ': 'blank' } }, /\.headers must map non-empty/],
    ['webhook', { headers: { 'X-Agent-Bus-Delivery': 'override' } }, /cannot override reserved header/],
    ['webhook', { include_kinds: ['unrecognized'] }, /\.include_kinds must be/],
    ['webhook', { timeout_ms: 120001 }, /\.timeout_ms must be/],
    ['webhook', { max_retries: 11 }, /\.max_retries must be/],
    ['webhook', { batch_size: 1001 }, /\.batch_size must be/],
    ['subprocess', { projection: 'metrics', mode: 'replicate' }, /requires tap mode/],
    ['subprocess', { command: '  ' }, /\.command must be/],
    ['subprocess', { args: [9] }, /\.args must be an array/],
    ['subprocess', { cwd: '' }, /\.cwd must be/],
    ['subprocess', { sha256: 'short' }, /\.sha256 must be/],
    ['subprocess', { sha256_file: '' }, /\.sha256_file must be/],
    ['subprocess', { env_vars: ['1var'] }, /\.env_vars must be/],
    ['subprocess', { timeout_ms: 300001 }, /\.timeout_ms must be/],
    ['subprocess', { shutdown_timeout_ms: 60001 }, /\.shutdown_timeout_ms must be/],
    ['subprocess', { max_frame_bytes: 1023 }, /\.max_frame_bytes must be/],
    ['subprocess', { max_inbound_queue: 65537 }, /\.max_inbound_queue must be/],
    ['subprocess', { config: [] }, /\.config must be/],
    ['fake', { max_events: 1000001 }, /\.max_events must be/],
    ['fake', { label: 4 }, /\.label must be/],
  ];
  for (const [type, options, message] of invalid) {
    const defaults = type === 'webhook' ? { url: 'https://relay.example/events' }
      : type === 'subprocess' ? { command: 'node' } : {};
    assert.throws(() => validateExtensionsConfig({ extensions: { [type]: { ...defaults, ...options } } }), {
      code: 'bad_config', message,
    });
  }
});
