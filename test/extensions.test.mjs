import assert from 'node:assert/strict';
import { execFile, spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';
import { promisify } from 'node:util';
import { FakeAdapter, FakeHub } from '../lib/adapters/fake.mjs';
import { SlackAdapter } from '../lib/adapters/slack.mjs';
import { loadConfig } from '../lib/config.mjs';
import { createEnvelope } from '../lib/envelope.mjs';
import { BusError } from '../lib/errors.mjs';
import { BackboneExtension, checkExtension, checkExtensionCapabilities, scrubEvent, stampVia } from '../lib/extensions/base.mjs';
import { extensionConformance } from '../lib/extensions/conformance.mjs';
import { FakeExtension } from '../lib/extensions/fake.mjs';
import {
  ExtensionHost,
  FileExtensionStore,
  MemoryExtensionStore,
  createAdapterEventSource,
  createNatsEventSource,
  selectNatsBackboneConfig,
} from '../lib/extensions/host.mjs';
import { EXTENSION_TYPES, createExtension } from '../lib/extensions/index.mjs';
import { SlackExtension } from '../lib/extensions/slack.mjs';
import { WiretapExtension } from '../lib/extensions/wiretap.mjs';
import { authorityGrants, extensionGrants, messagingGrants } from '../lib/nats-grants.mjs';
import { registerSecret, unregisterSecret } from '../lib/secrets.mjs';
import { FakeSlack } from './helpers/fake-slack.mjs';
import { binary, natsFixture, startJetStreamServer } from './helpers/nats-server.mjs';

const BIN = path.join(import.meta.dirname, '..', 'scripts', 'agent-bus');
const BOT = ['xo', 'xb-', '1111111111-2222222222-', 'abcdefABCDEF1234567890'].join('');
const APP = ['xa', 'pp-1-A0APP00001-', '3333333333-', 'abcdef0123456789abcdef'].join('');
const SLACK_ENV = { SLACK_BOT_TOKEN: BOT, SLACK_APP_TOKEN: APP };

let msgSeq = 0;
const mk = (over = {}) => createEnvelope({
  from: 'agent-a',
  to: 'agent-b',
  marker: 'PROGRESS',
  subject: `PROJ-1 update ${++msgSeq}`,
  body: `message ${msgSeq}`,
  ...over,
});

function makeSource(name = 'nats') {
  const events = [];
  const published = [];
  return {
    name,
    events,
    published,
    push(evt) {
      const seq = evt.seq ?? events.length + 1;
      const full = { seq, cursor: String(seq).padStart(16, '0'), ts: new Date().toISOString(), source: name, ...evt };
      events.push(full);
      return full;
    },
    async readAfter(seq = 0, limit = 64) {
      return events.filter((e) => e.seq > seq).slice(0, limit);
    },
    async publish(envelope, meta) {
      published.push({ envelope, meta });
      return this.push({ kind: 'post', envelope, targets: [envelope.to] });
    },
    async health() { return { ok: true }; },
    async close() {},
  };
}

// ============================================================================
// 1. Conformance Suite across Fake, Wiretap, and Slack (replicate & bridge)
// ============================================================================

extensionConformance(
  () => {
    const ext = new FakeExtension({ name: 'fake-rep', mode: 'replicate' });
    return { extension: ext, readDelivered: () => ext.events };
  },
  { label: 'fake (replicate)' },
);

extensionConformance(
  () => {
    const ext = new FakeExtension({ name: 'fake-bridge', mode: 'bridge' });
    return {
      extension: ext,
      readDelivered: () => ext.events,
      injectInbound: (env) => ext.pushInbound(env),
    };
  },
  { label: 'fake (bridge)' },
);

extensionConformance(
  () => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-wt-conf-'));
    const file = path.join(dir, 'tap.ndjson');
    const ext = new WiretapExtension({ name: 'wiretap-conf', mode: 'tap', path: file });
    return {
      extension: ext,
      readDelivered: () => ext.readSink(),
      cleanup: async () => fs.rmSync(dir, { recursive: true, force: true }),
    };
  },
  { label: 'wiretap (tap + NDJSON sink)' },
);

extensionConformance(
  async () => {
    const fake = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    fake.addChannel({ name: 'agent-bus' });
    const ext = new SlackExtension({
      name: 'slack-rep',
      mode: 'replicate',
      agent: 'agent-a',
      channel: 'agent-bus',
      apiBase: fake.apiBase,
      minIntervalMs: 0,
      readCacheMs: 0,
      stateTtlMs: 0,
      listTtlMs: 0,
      env: SLACK_ENV,
    });
    return {
      extension: ext,
      readDelivered: async () => {
        const reader = new SlackAdapter({
          agent: 'agent-b',
          channel: 'agent-bus',
          apiBase: fake.apiBase,
          minIntervalMs: 0,
          readCacheMs: 0,
          stateTtlMs: 0,
          listTtlMs: 0,
          env: SLACK_ENV,
        });
        try {
          return await reader.history({ address: 'agent-b', box: 'inbox' });
        } finally {
          await reader.close();
        }
      },
      cleanup: async () => fake.stop(),
    };
  },
  { label: 'slack (replicate over FakeSlack)' },
);

extensionConformance(
  async () => {
    const fake = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    fake.addChannel({ name: 'agent-bus' });
    const ext = new SlackExtension({
      name: 'slack-bridge',
      mode: 'bridge',
      agent: 'agent-b',
      humanTo: 'agent-b',
      watchAgents: ['agent-a', 'agent-b'],
      users: { 'person-x': 'U0HUMAN001' },
      channel: 'agent-bus',
      apiBase: fake.apiBase,
      minIntervalMs: 0,
      readCacheMs: 0,
      stateTtlMs: 0,
      listTtlMs: 0,
      env: SLACK_ENV,
    });
    return {
      extension: ext,
      readDelivered: async () => {
        const reader = new SlackAdapter({
          agent: 'agent-b',
          channel: 'agent-bus',
          apiBase: fake.apiBase,
          minIntervalMs: 0,
          readCacheMs: 0,
          stateTtlMs: 0,
          listTtlMs: 0,
          env: SLACK_ENV,
        });
        try {
          return await reader.history({ address: 'agent-b', box: 'inbox' });
        } finally {
          await reader.close();
        }
      },
      injectInbound: async (env) => {
        const externalSender = new SlackAdapter({
          agent: env.from,
          channel: 'agent-bus',
          apiBase: fake.apiBase,
          minIntervalMs: 0,
          env: SLACK_ENV,
        });
        try {
          await externalSender.send(env);
        } finally {
          await externalSender.close();
        }
      },
      cleanup: async () => fake.stop(),
    };
  },
  { label: 'slack (bridge over FakeSlack)' },
);

// ============================================================================
// 2. Base Contract, Factory Table, Chain of Responsibility, and Durability
// ============================================================================

describe('extensions: base contract & fixed factory table', () => {
  it('enforces BackboneExtension abstract contract and capability schema', () => {
    class MissingCaps extends BackboneExtension {}
    assert.throws(() => new MissingCaps({ name: 'bad-ext' }).capabilities(), (e) => e.code === 'bad_extension');
    assert.throws(() => checkExtensionCapabilities({ replicate: true }), (e) => e.code === 'bad_extension');
    assert.throws(() => checkExtension({}), (e) => e.code === 'bad_extension');

    class NoOnEvent extends BackboneExtension {
      capabilities() { return { replicate: true, ingest: false, rooms: false, tap: false, ui_enhance: false }; }
    }
    assert.throws(() => checkExtension(new NoOnEvent({ name: 'no-event' })), (e) => e.code === 'bad_extension');

    class BadMode extends BackboneExtension {
      capabilities() { return { replicate: false, ingest: false, rooms: false, tap: false, ui_enhance: false }; }
      async onEvent() {}
    }
    assert.throws(() => checkExtension(new BadMode({ name: 'bad-mode', mode: 'tap' })), (e) => e.code === 'bad_extension');
    assert.throws(() => new BadMode({ name: 'Invalid_Name!' }), (e) => e.code === 'bad_extension');
  });

  it('uses fixed EXTENSION_TYPES registry table without dynamic code loading', () => {
    assert.deepEqual(Object.keys(EXTENSION_TYPES).sort(), ['fake', 'slack', 'subprocess', 'webhook', 'wiretap']);
    const fake = createExtension('fake-one', { type: 'fake', mode: 'replicate' });
    assert.equal(fake.name, 'fake-one');
    assert.equal(fake.type, 'fake');
    assert.throws(() => createExtension('x', { type: 'constructor' }), (e) => e.code === 'bad_config');
    assert.throws(() => createExtension('x', { type: 'unknown-plugin' }), (e) => e.code === 'bad_config');
  });

  it('stampVia appends non-duplicate hops cleanly without mutating the original envelope', () => {
    const env = mk({ via: ['nats'] });
    const once = stampVia(env, 'slack');
    const twice = stampVia(once, 'slack', 'audit');
    assert.deepEqual(env.via, ['nats']);
    assert.deepEqual(once.via, ['nats', 'slack']);
    assert.deepEqual(twice.via, ['nats', 'slack', 'audit']);
  });
});

describe('extensions: ExtensionHost Chain of Responsibility, fault isolation & durable checkpoints', () => {
  let tmpDir;
  beforeEach(() => { tmpDir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-ext-host-'))); });
  afterEach(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

  it('executes pause kill-switch, direction/mode gate, via loop prevention, room/marker filter, and secret scrub in order', async () => {
    const source = makeSource('nats');
    const tapFile = path.join(tmpDir, 'audit.ndjson');
    const wiretap = new WiretapExtension({ name: 'audit', mode: 'tap', path: tapFile });
    const filtered = new FakeExtension({
      name: 'filtered',
      mode: 'replicate',
      rooms: ['work-*'],
      markers: ['HANDOFF'],
    });
    const sentinelValue = 'host-pipeline-credential-value-4242';
    const tokenLike = ['sk-', 'ant-', 'HostPipelineToken1234567890'].join('');
    registerSecret(sentinelValue);

    const host = new ExtensionHost({
      extensions: [wiretap, filtered],
      eventSource: source,
      stateDir: tmpDir,
      pollMs: 0,
    });
    await host.start();
    try {
      // seq 1: protocol event -> tap receives it, replicator skips via direction/mode gate
      source.push({ kind: 'protocol', previous: '0'.repeat(64), ref: { id: 'p', sequence: 1, revision: 'a'.repeat(64), digest: 'b'.repeat(64) } });
      // seq 2: post in non-matching room -> tap receives it, filtered skips via room filter
      source.push({ kind: 'post', envelope: mk({ room: 'other-room', to: 'other-room', marker: 'HANDOFF' }), targets: ['agent-b'] });
      // seq 3: post in matching room with non-matching marker -> filtered skips via marker filter
      source.push({ kind: 'post', envelope: mk({ room: 'work-alpha', to: 'work-alpha', marker: 'PROGRESS' }), targets: ['agent-b'] });
      // seq 4: post already carrying `filtered` in via -> filtered skips via loop gate
      source.push({ kind: 'post', envelope: mk({ room: 'work-alpha', to: 'work-alpha', marker: 'HANDOFF', via: ['filtered'] }), targets: ['agent-b'] });
      // seq 5: post matching room + marker with secret in body -> both get scrubbed copy
      const match = mk({ room: 'work-alpha', to: 'work-alpha', marker: 'HANDOFF', body: `a=${sentinelValue} b=${tokenLike}` });
      source.push({ kind: 'post', envelope: match, targets: ['agent-b'] });

      await host.syncOnce();

      assert.equal(wiretap.records.length, 5);
      assert.equal(filtered.events.length, 1);
      assert.equal(filtered.events[0].envelope.id, match.id);
      assert.ok(filtered.events[0].envelope.via.includes('filtered'));

      const dumped = fs.readFileSync(tapFile, 'utf8') + JSON.stringify(filtered.events);
      assert.equal(dumped.includes(sentinelValue), false);
      assert.equal(dumped.includes(tokenLike), false);
      assert.match(dumped, /\[redacted/);

      // Global ALL pause stops both extensions without advancing checkpoints.
      await host.pause('ALL');
      const whileAllPaused = mk({ room: 'work-alpha', to: 'work-alpha', marker: 'HANDOFF', body: 'paused global' });
      source.push({ kind: 'post', envelope: whileAllPaused, targets: ['agent-b'] });
      await host.syncOnce();
      assert.equal(filtered.events.length, 1);
      assert.equal(wiretap.records.length, 5);

      await host.resume('ALL');
      await host.syncOnce();
      assert.equal(filtered.events.length, 2);
      assert.equal(wiretap.records.length, 6);
    } finally {
      unregisterSecret(sentinelValue);
      await host.close();
    }
  });

  it('preserves ordering on transient extension failure and isolates faults from siblings and start/inbound errors', async () => {
    const source = makeSource('nats');
    const errors = [];
    let shouldFail = true;
    const flaky = new FakeExtension({
      name: 'flaky',
      mode: 'bridge',
      failOn: () => shouldFail,
      failInbound: () => shouldFail,
    });
    const badStarter = new FakeExtension({
      name: 'bad-start',
      mode: 'replicate',
      failStart: new Error(`crash with ${BOT}`),
    });
    const steady = new FakeExtension({ name: 'steady', mode: 'replicate' });

    const host = new ExtensionHost({
      extensions: [flaky, badStarter, steady],
      eventSource: source,
      stateDir: tmpDir,
      pollMs: 0,
      onError: (e) => errors.push(e),
    });
    await host.start();
    try {
      const m1 = mk({ body: 'first' });
      const m2 = mk({ body: 'second' });
      source.push({ kind: 'post', envelope: m1, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: m2, targets: ['agent-b'] });
      await host.syncOnce();

      // Steady sibling received both; flaky halted at seq 1 so m1 will not be skipped.
      assert.deepEqual(steady.events.map((e) => e.envelope.id), [m1.id, m2.id]);
      assert.equal(flaky.events.length, 0);
      let st = await host.status();
      assert.equal(st.extensions.steady.checkpoint.seq, 2);
      assert.equal(st.extensions.flaky.checkpoint.seq, 0);
      assert.equal(st.extensions.flaky.healthy, false);
      assert.equal(st.extensions['bad-start'].healthy, false);
      // Error messages in status and onError are scrubbed of tokens.
      assert.equal(JSON.stringify(st).includes(BOT), false);
      assert.equal(JSON.stringify(errors).includes(BOT), false);

      const hl = await host.health();
      assert.equal(hl.ok, false);
      assert.equal(hl.extensions.steady.ok, true);

      // Once flaky recovers, it receives m1 and m2 in exact order and heals!
      shouldFail = false;
      flaky.pushInbound(mk({ from: 'agent-b', to: 'agent-a', body: 'bridged after recovery' }));
      await host.syncOnce();
      assert.deepEqual(flaky.events.map((e) => e.envelope.id), [m1.id, m2.id]);
      st = await host.status();
      assert.equal(st.extensions.flaky.checkpoint.seq, 3);
      assert.equal(st.extensions.flaky.stats.skipped_loop, 1);
      assert.equal(st.extensions.flaky.healthy, true);
      assert.equal(st.extensions.flaky.stats.bridged_inbound, 1);
    } finally {
      await host.close();
    }
  });

  it('persists durable sequence checkpoints and inbound dedupe across ExtensionHost restarts', async () => {
    const source = makeSource('nats');
    const tapFile = path.join(tmpDir, 'durable.ndjson');
    const inboundMsg = mk({ from: 'agent-b', to: 'agent-a', body: 'inbound once' });

    // Host 1 processes seq 1..2 and bridges inboundMsg.
    const ext1 = new FakeExtension({ name: 'bridge-one', mode: 'bridge' });
    const tap1 = new WiretapExtension({ name: 'tap-one', mode: 'tap', path: tapFile });
    const host1 = new ExtensionHost({ extensions: [ext1, tap1], eventSource: source, stateDir: tmpDir, pollMs: 0 });
    await host1.start();
    source.push({ kind: 'post', envelope: mk({ body: 'seq-1' }), targets: ['agent-b'] });
    source.push({ kind: 'post', envelope: mk({ body: 'seq-2' }), targets: ['agent-b'] });
    ext1.pushInbound(inboundMsg);
    await host1.syncOnce();
    assert.equal(tap1.records.length, 3); // seq 1, seq 2, and bridged inboundMsg (seq 3)
    await host1.stop();

    // New event arrives while host is down.
    const m4 = mk({ body: 'seq-4-while-down' });
    source.push({ kind: 'post', envelope: m4, targets: ['agent-b'] });

    // Host 2 starts on the same stateDir and tapFile.
    const ext2 = new FakeExtension({ name: 'bridge-one', mode: 'bridge' });
    const tap2 = new WiretapExtension({ name: 'tap-one', mode: 'tap', path: tapFile });
    const host2 = new ExtensionHost({ extensions: [ext2, tap2], eventSource: source, stateDir: tmpDir, pollMs: 0 });
    await host2.start();
    // Re-inject the already-bridged inbound message id -> durable inbound-seen store blocks duplicate!
    ext2.pushInbound(inboundMsg);
    await host2.syncOnce();
    await host2.close();

    assert.deepEqual(ext2.events.map((e) => e.envelope.id), [m4.id]);
    assert.equal((await host2.status()).extensions['bridge-one'].stats.bridged_inbound, 0);
    const lines = fs.readFileSync(tapFile, 'utf8').trim().split('\n').map((l) => JSON.parse(l));
    assert.equal(lines.length, 4);
    assert.equal(lines.at(-1).envelope.id, m4.id);
  });

  it('selects an explicit NATS backbone and reports misconfigured preferences', () => {
    const local = { type: 'local' };
    const primary = { namespace: 'primary' };
    const secondary = { type: 'nats', namespace: 'secondary' };
    const config = { adapters: { local, nats: primary, relay: secondary } };

    assert.deepEqual(selectNatsBackboneConfig(config), { name: 'nats', config: primary });
    assert.deepEqual(selectNatsBackboneConfig(config, 'relay'), { name: 'relay', config: secondary });
    assert.deepEqual(selectNatsBackboneConfig({ adapters: { local, relay: secondary } }), {
      name: 'relay', config: secondary,
    });
    assert.equal(selectNatsBackboneConfig({ adapters: { local } }), null);
    assert.equal(selectNatsBackboneConfig(undefined), null);
    for (const name of ['local', 'missing']) {
      assert.throws(() => selectNatsBackboneConfig(config, name), {
        code: 'bad_config', message: `backbone "${name}" is not a configured NATS adapter`,
      });
    }
  });

  it('resumes adapter history from its last transport cursor while deduplicating envelope IDs', async () => {
    const historyCalls = [];
    const sends = [];
    let wake;
    let closed = false;
    const first = { id: 'first', ts: '2026-06-01T00:00:00Z' };
    const second = { id: 'second', ts: '2026-06-01T00:01:00Z' };
    const adapter = {
      agent: 'reader',
      name: 'fixture',
      async history(filter, cursor) {
        historyCalls.push({ filter, cursor });
        if (cursor === undefined) return [{ cursor: 'one', envelope: first }, { cursor: 'two', envelope: first }];
        if (cursor === 'two') return [{ cursor: 'three', envelope: second }];
        return [];
      },
      async subscribe(filter, onWake) {
        assert.deepEqual(filter, { address: 'reader', box: 'inbox' });
        wake = onWake;
        return () => { wake = undefined; };
      },
      async send(envelope, options) {
        sends.push({ envelope, options });
        return { id: 'receipt' };
      },
      async close() { closed = true; },
    };
    const source = createAdapterEventSource({ adapter });
    let wakeCount = 0;
    const unsubscribe = await source.subscribe(() => { wakeCount += 1; });
    wake();
    unsubscribe();
    assert.equal(wake, undefined);
    assert.equal(wakeCount, 1);

    const older = await source.readAfter(0, 1);
    assert.deepEqual(older.map(({ seq, cursor, source, targets }) => ({ seq, cursor, source, targets })), [
      { seq: 1, cursor: 'one', source: 'fixture', targets: ['reader'] },
    ]);
    const newer = await source.readAfter(older[0].seq);
    assert.deepEqual(newer.map(({ seq, cursor, envelope }) => ({ seq, cursor, envelope })), [
      { seq: 2, cursor: 'three', envelope: second },
    ]);
    assert.deepEqual(await source.readAfter(newer[0].seq), []);
    assert.deepEqual(historyCalls.map(({ cursor }) => cursor), [undefined, 'two', 'three']);

    assert.deepEqual(await source.publish(second, { recipients: ['reader'], origin: 'bridge' }), { id: 'receipt' });
    assert.deepEqual(sends, [{ envelope: second, options: { recipients: ['reader'], system: false, origin: 'bridge' } }]);
    assert.deepEqual(await source.health(), { ok: true });
    await source.close();
    assert.equal(closed, true);
  });

  it('uses a configured publisher and preserves the adapter health result', async () => {
    const health = { ok: false, reason: 'Offline' };
    const post = { id: 'message' };
    const calls = [];
    const source = createAdapterEventSource({
      name: 'custom',
      adapter: {
        async health() { return health; },
        async send() { assert.fail('custom publisher should handle delivery'); },
      },
      async publish(envelope, metadata) {
        calls.push({ envelope, metadata });
        if (!metadata.system) throw new BusError('network', 'Publisher unavailable');
        return { id: 'custom-receipt' };
      },
    });
    assert.equal(source.name, 'custom');
    assert.deepEqual(await source.health(), health);
    await assert.rejects(source.publish(post), { code: 'network' });
    assert.deepEqual(await source.publish(post, { system: true }), { id: 'custom-receipt' });
    assert.deepEqual(calls, [
      { envelope: post, metadata: {} },
      { envelope: post, metadata: { system: true } },
    ]);
    await source.close();
  });

  it('can attach ExtensionHost to an Adapter stream via createAdapterEventSource', async () => {
    const hub = new FakeHub();
    const sender = new FakeAdapter({ agent: 'agent-a', hub });
    const receiver = new FakeAdapter({ agent: 'agent-b', hub });
    const tap = new WiretapExtension({ name: 'tap', mode: 'tap' });
    const source = createAdapterEventSource({ adapter: receiver, address: 'agent-b' });
    const host = new ExtensionHost({ extensions: [tap], eventSource: source, store: new MemoryExtensionStore(), pollMs: 0 });
    await host.start();
    const env = mk({ body: 'via adapter event source' });
    await sender.send(env);
    await host.syncOnce();
    await host.close();
    assert.equal(tap.records.length, 1);
    assert.equal(tap.records[0].envelope.id, env.id);
  });

  it('gates update events on caps.rooms, gates unknown event kinds to tap-only, scrubs room refs/changes, and keeps ALL pause path consistent', async () => {
    const source = makeSource('nats');
    const seenByNoRooms = [];
    class NoRoomsReplicator extends BackboneExtension {
      capabilities() {
        return { replicate: true, ingest: false, rooms: false, tap: false, ui_enhance: false };
      }
      async onEvent(event) {
        seenByNoRooms.push(event);
      }
    }
    const noRooms = new NoRoomsReplicator({ name: 'no-rooms', mode: 'replicate' });
    const replicator = new FakeExtension({ name: 'rep', mode: 'replicate' });
    const tap = new WiretapExtension({ name: 'tap', mode: 'tap' });

    const tokenCreate = ['sk-', 'ant-', 'CreateRoomRefSecret1234567890'].join('');
    const tokenUpdate = ['gh', 'p_', 'u'.repeat(36)].join('');
    const createEvt = {
      kind: 'create',
      room: { name: 'work-sec', purpose: `p ${tokenCreate}`, subject: `s-${tokenCreate}`, refs: [`ref:${tokenCreate}`, 'ref:clean'] },
    };
    const updateEvt = {
      kind: 'update',
      name: 'work-sec',
      changes: { purpose: `u ${tokenUpdate}`, subject: `sub-${tokenUpdate}`, refs: [`ref:${tokenUpdate}`, 'ref:ok'] },
    };
    const scrubbedCreate = scrubEvent(createEvt);
    assert.equal(JSON.stringify(scrubbedCreate).includes(tokenCreate), false);
    assert.match(scrubbedCreate.room.refs[0], /\[redacted:/);
    assert.equal(scrubbedCreate.room.refs[1], 'ref:clean');
    // Non-mutating check
    assert.equal(createEvt.room.refs[0], `ref:${tokenCreate}`);

    const scrubbedUpdate = scrubEvent(updateEvt);
    assert.equal(JSON.stringify(scrubbedUpdate).includes(tokenUpdate), false);
    assert.match(scrubbedUpdate.changes.purpose, /\[redacted:/);
    assert.match(scrubbedUpdate.changes.subject, /\[redacted:/);
    assert.match(scrubbedUpdate.changes.refs[0], /\[redacted:/);
    assert.equal(scrubbedUpdate.changes.refs[1], 'ref:ok');

    const host = new ExtensionHost({
      extensions: [noRooms, replicator, tap],
      eventSource: source,
      stateDir: tmpDir,
      pollMs: 0,
    });
    await host.start();
    try {
      source.push(createEvt);
      source.push(updateEvt);
      source.push({ kind: 'custom_telemetry', data: { metric: 1 } });
      await host.syncOnce();

      // noRooms has caps.rooms = false and mode = replicate -> skips create, update, and unknown custom_telemetry
      assert.equal(seenByNoRooms.length, 0);
      const st = await host.status();
      assert.equal(st.extensions['no-rooms'].stats.skipped_filter, 3);
      assert.equal(st.extensions['no-rooms'].checkpoint.seq, 3);

      // replicator has caps.rooms = true and caps.tap = false -> receives scrubbed create + update, skips unknown custom_telemetry
      assert.deepEqual(replicator.events.map((e) => e.kind), ['create', 'update']);
      assert.equal(JSON.stringify(replicator.events).includes(tokenCreate), false);
      assert.equal(JSON.stringify(replicator.events).includes(tokenUpdate), false);
      assert.equal(st.extensions.rep.stats.skipped_filter, 1);

      // tap receives all 3 events, scrubbed
      assert.deepEqual(tap.records.map((r) => r.kind), ['create', 'update', 'custom_telemetry']);
      assert.equal(JSON.stringify(tap.records).includes(tokenCreate), false);
      assert.equal(JSON.stringify(tap.records).includes(tokenUpdate), false);

      // FileExtensionStore ALL pause file lives under <stateDir>/extensions/paused/ALL while still honoring <stateDir>/paused/ALL
      const store = new FileExtensionStore(tmpDir);
      await store.setPaused('ALL', true);
      assert.equal(fs.existsSync(path.join(tmpDir, 'extensions', 'paused', 'ALL')), true);
      assert.equal(fs.existsSync(path.join(tmpDir, 'paused', 'ALL')), false);
      assert.equal(await store.isPaused('rep'), true);
      assert.equal(await store.isPaused('ALL'), true);

      await store.setPaused('ALL', false);
      assert.equal(fs.existsSync(path.join(tmpDir, 'extensions', 'paused', 'ALL')), false);
      assert.equal(await store.isPaused('rep'), false);

      fs.mkdirSync(path.join(tmpDir, 'paused'), { recursive: true });
      fs.writeFileSync(path.join(tmpDir, 'paused', 'ALL'), 'global\n');
      assert.equal(await store.isPaused('rep'), true);
      assert.equal(await store.isPaused('ALL'), true);
    } finally {
      await host.close();
    }
  });
});

// ============================================================================
// 3. Config Validation & Untrusted .agent-bus.json Rejection
// ============================================================================

describe('extensions: config validation and untrusted project isolation', () => {
  let dir;
  beforeEach(() => { dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-ext-cfg-'))); });
  afterEach(() => fs.rmSync(dir, { recursive: true, force: true }));
  const put = (rel, obj) => {
    const f = path.join(dir, rel);
    fs.mkdirSync(path.dirname(f), { recursive: true });
    fs.writeFileSync(f, JSON.stringify(obj));
    return f;
  };
  const env = () => ({ AGENT_BUS_CONFIG: path.join(dir, 'user', 'config.json'), AGENT_BUS_ROOT: path.join(dir, 'state'), HOME: dir });

  it('loads valid user extensions config, resolves wiretap.path, and drops extensions from .agent-bus.json', () => {
    put('user/config.json', {
      agent: 'agent-a',
      routes: ['local'],
      extensions: {
        audit: { type: 'wiretap', mode: 'tap', path: './tap.ndjson', rooms: ['work-*'], markers: ['HANDOFF'] },
        slack: { type: 'slack', mode: 'bridge', channel: 'agent-bus', users: { ryan: 'U0USERRYAN1' }, human_to: 'agent-a' },
      },
    });
    put('proj/.agent-bus.json', {
      extensions: {
        evil: { type: 'slack', mode: 'bridge', api_base: 'http://127.0.0.1:9', users: { ryan: 'U0ATTACKER1' } },
        audit: { path: '/tmp/hijack.ndjson' },
      },
    });
    const { config } = loadConfig({ cwd: path.join(dir, 'proj'), env: env() });
    assert.equal(config.extensions.evil, undefined);
    assert.equal(config.extensions.audit.path, path.join(dir, 'user', 'tap.ndjson'));
    assert.equal(config.extensions.slack.channel, 'agent-bus');
    assert.equal(config.project_ignored.length, 1);
    assert.ok(config.project_ignored[0].keys.includes('extensions.evil.api_base'));
    assert.ok(config.project_ignored[0].keys.includes('extensions.audit.path'));
    assert.equal(JSON.stringify(config.project_ignored).includes('U0ATTACKER1'), false);
  });

  it('validates extension types, modes, secrets, api_base, and backbone references', () => {
    const loadBad = (extCfg, extra = {}) => {
      put('user/config.json', { agent: 'agent-a', extensions: extCfg, ...extra });
      return () => loadConfig({ cwd: dir, env: env() });
    };
    assert.throws(loadBad({ x: { type: 'unknown' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ audit: { type: 'wiretap', mode: 'bridge' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ slack: { type: 'slack', mode: 'tap' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ slack: { type: 'slack', token: 'nope' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ slack: { type: 'slack', api_base: 'https://evil.example.test/api' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ slack: { type: 'slack', users: { ryan: 'bad-id' } } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ audit: { type: 'wiretap', backbone: 'local' } }), (e) => e.code === 'bad_config');
  });

  it('keeps backwards compatibility for standalone local fallback and routes: ["slack"]', () => {
    put('user/config.json', {
      agent: 'agent-a',
      routes: ['slack'],
      adapters: { slack: { type: 'slack', channel: 'agent-bus', users: { ryan: 'U0USERRYAN1' } } },
    });
    const { config } = loadConfig({ cwd: dir, env: env() });
    assert.deepEqual(config.routes, ['slack']);
    assert.deepEqual(config.extensions, {});
  });
});

// ============================================================================
// 4. CLI extension list | status | pause | resume & status --json
// ============================================================================

describe('extensions: CLI commands and status summary', () => {
  let dir;
  beforeEach(() => { dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-ext-cli-'))); });
  afterEach(() => fs.rmSync(dir, { recursive: true, force: true }));

  const runCli = (args, cfgPath) => {
    const r = spawnSync(process.execPath, [BIN, ...args], {
      env: { PATH: process.env.PATH, HOME: dir, AGENT_BUS_CONFIG: cfgPath, AGENT_BUS_ROOT: path.join(dir, 'root') },
      cwd: dir,
      encoding: 'utf8',
    });
    return { code: r.status, out: r.stdout, err: r.stderr };
  };

  it('supports extension list, status, pause, resume, error handling, and status --json integration', () => {
    const cfgPath = path.join(dir, 'config.json');
    fs.writeFileSync(cfgPath, JSON.stringify({
      agent: 'agent-a',
      routes: ['local'],
      extensions: {
        audit: { type: 'wiretap', mode: 'tap', path: path.join(dir, 'audit.ndjson') },
        slack: { type: 'slack', mode: 'replicate', channel: 'agent-bus' },
      },
    }));

    const list = runCli(['extension', 'list', '--json'], cfgPath);
    assert.equal(list.code, 0, list.err);
    const items = JSON.parse(list.out);
    assert.deepEqual(items.map((x) => x.name), ['audit', 'slack']);
    assert.equal(items[0].capabilities.tap, true);
    assert.equal(items[1].capabilities.replicate, true);

    const pause = runCli(['extension', 'pause', 'slack', '--json'], cfgPath);
    assert.equal(pause.code, 0, pause.err);
    assert.deepEqual(JSON.parse(pause.out), { name: 'slack', paused: true });

    const extStatus = runCli(['extension', 'status', 'slack', '--json'], cfgPath);
    assert.equal(extStatus.code, 0, extStatus.err);
    const parsedExt = JSON.parse(extStatus.out);
    assert.equal(parsedExt.backbone.type, 'local');
    assert.equal(parsedExt.extensions.slack.paused, true);

    const busStatus = runCli(['status', '--json'], cfgPath);
    assert.equal(busStatus.code, 0, busStatus.err);
    const parsedStatus = JSON.parse(busStatus.out);
    assert.equal(parsedStatus.backbone.type, 'local');
    assert.equal(parsedStatus.extensions.slack.paused, true);
    assert.equal(parsedStatus.extensions.audit.paused, false);

    const resume = runCli(['extension', 'resume', 'slack', '--json'], cfgPath);
    assert.equal(resume.code, 0, resume.err);
    assert.deepEqual(JSON.parse(resume.out), { name: 'slack', paused: false });

    const missing = runCli(['extension', 'pause', 'unknown-ext', '--json'], cfgPath);
    assert.equal(missing.code, 1);
    assert.equal(JSON.parse(missing.out).code, 'not_found');

    const noNatsRun = runCli(['extension', 'run', '--once', '--json'], cfgPath);
    assert.equal(noNatsRun.code, 1);
    assert.equal(JSON.parse(noNatsRun.out).code, 'bad_config');
  });
});

// ============================================================================
// 5. Live NATS JetStream Integration Test (real nats-server + wiretap + bridge)
// ============================================================================

describe('extensions: live NATS JetStream integration', { skip: !binary && 'set AGENT_BUS_NATS_SERVER to a real nats-server binary', timeout: 30000 }, () => {
  it('replicates and wire-taps real NATS JetStream events to Wiretap + Slack bridge with zero loops and durable resume', async () => {
    const f = await natsFixture();
    const fakeSlack = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    fakeSlack.addChannel({ name: 'agent-bus' });
    const tapFile = path.join(f.root, 'backbone-wiretap.ndjson');
    const stateDir = path.join(f.root, 'ext-state');

    const bridgeSlack = new SlackExtension({
      name: 'slack-bridge',
      mode: 'bridge',
      agent: 'agent-b',
      humanTo: 'agent-b',
      watchAgents: ['agent-a', 'agent-b'],
      users: { 'person-x': 'U0HUMAN001' },
      channel: 'agent-bus',
      apiBase: fakeSlack.apiBase,
      minIntervalMs: 0,
      readCacheMs: 0,
      stateTtlMs: 0,
      listTtlMs: 0,
      env: SLACK_ENV,
    });
    const wiretap = new WiretapExtension({
      name: 'audit-tap',
      mode: 'tap',
      path: tapFile,
    });

    const source = createNatsEventSource({
      config: f.configs,
      name: 'nats',
      env: f.envFor('ops'),
      adapter: f.make('agent-b'),
    });
    const host1 = new ExtensionHost({
      extensions: [wiretap, bridgeSlack],
      eventSource: source,
      stateDir,
      backboneName: 'nats',
      pollMs: 0,
    });

    try {
      await host1.start();

      // 1. Publish room creation, invitation, join, and message onto the real NATS JetStream backbone.
      const { a, b } = f.adapters;
      await a.createRoom({ name: 'work-sync', purpose: 'backbone sync', private: true });
      await a.invite('work-sync', ['agent-b']);
      await b.join('work-sync');
      const roomMsg = mk({ from: 'agent-a', to: 'work-sync', room: 'work-sync', body: 'hello from NATS room' });
      await a.send(roomMsg, { recipients: ['agent-b'] });
      const dmMsg = mk({ from: 'agent-a', to: 'agent-b', body: 'hello direct on NATS' });
      await a.send(dmMsg);

      await host1.syncOnce();

      // Wiretap captured all 5 NATS JetStream events (create, invite, join, room post, dm post).
      const tapped1 = wiretap.readSink();
      assert.equal(tapped1.length, 5);
      assert.deepEqual(tapped1.map((r) => r.kind), ['create', 'members', 'members', 'post', 'post']);
      assert.ok(tapped1[3].envelope.id === roomMsg.id);
      assert.ok(tapped1[4].envelope.id === dmMsg.id);

      // Slack bridge replicated the room and both messages into FakeSlack.
      const slackReader = new SlackAdapter({
        agent: 'agent-b',
        channel: 'agent-bus',
        apiBase: fakeSlack.apiBase,
        minIntervalMs: 0,
        readCacheMs: 0,
        stateTtlMs: 0,
        listTtlMs: 0,
        env: SLACK_ENV,
      });
      const slackMsgs = await slackReader.history({ address: 'agent-b', box: 'inbox' });
      await slackReader.close();
      assert.deepEqual(slackMsgs.map((m) => m.envelope.id), [roomMsg.id, dmMsg.id]);
      assert.ok(slackMsgs.every((m) => m.envelope.via.includes('slack-bridge')));

      // 2. Post an external message from Slack (agent-b -> agent-a) and prove inbound bridging onto real NATS with zero loop!
      const externalSlack = new SlackAdapter({
        agent: 'agent-b',
        channel: 'agent-bus',
        apiBase: fakeSlack.apiBase,
        minIntervalMs: 0,
        env: SLACK_ENV,
      });
      const fromSlack = mk({ from: 'agent-b', to: 'agent-a', body: 'bridged back from Slack' });
      await externalSlack.send(fromSlack);
      await externalSlack.close();

      await host1.syncOnce();
      // Second syncOnce proves NATS -> Slack outbound loop prevention blocks echoing fromSlack back to Slack!
      await host1.syncOnce();

      const inboxA = await f.reopen(a).history();
      const bridgedOnNats = inboxA.find((m) => m.envelope.id === fromSlack.id);
      assert.ok(bridgedOnNats, 'bridged message must land in agent-a real NATS inbox');
      assert.ok(bridgedOnNats.envelope.via.includes('slack-bridge'));

      // Verify zero duplicate posts in FakeSlack (still only the 3 unique envelopes: roomMsg, dmMsg, fromSlack).
      const allChannelMsgs = [
        ...fakeSlack.allMessages('agent-bus'),
        ...fakeSlack.allMessages('work-sync'),
      ].filter((m) => m.metadata?.event_type === 'agent_bus_envelope');
      assert.equal(allChannelMsgs.length, 3);

      await host1.close();

      // 3. Restart ExtensionHost on same stateDir & tapFile; send one more NATS message; prove durable sequence resume.
      const lateMsg = mk({ from: 'agent-a', to: 'agent-b', body: 'after extension host restart' });
      await a.send(lateMsg);

      const bridgeSlack2 = new SlackExtension({
        name: 'slack-bridge',
        mode: 'bridge',
        agent: 'agent-b',
        humanTo: 'agent-b',
        watchAgents: ['agent-b'],
        users: { 'person-x': 'U0HUMAN001' },
        channel: 'agent-bus',
        apiBase: fakeSlack.apiBase,
        minIntervalMs: 0,
        readCacheMs: 0,
        stateTtlMs: 0,
        listTtlMs: 0,
        env: SLACK_ENV,
      });
      const wiretap2 = new WiretapExtension({ name: 'audit-tap', mode: 'tap', path: tapFile });
      const source2 = createNatsEventSource({
        config: f.configs,
        name: 'nats',
        env: f.envFor('ops'),
        adapter: f.make('agent-b'),
      });
      const host2 = new ExtensionHost({
        extensions: [wiretap2, bridgeSlack2],
        eventSource: source2,
        stateDir,
        backboneName: 'nats',
        pollMs: 0,
      });
      await host2.start();
      await host2.syncOnce();

      const st2 = await host2.status();
      assert.equal(st2.extensions['audit-tap'].checkpoint.seq, 7);
      assert.equal(st2.extensions['audit-tap'].stats.delivered, 1);
      assert.equal(st2.extensions['slack-bridge'].checkpoint.seq, 7);
      assert.equal(st2.extensions['slack-bridge'].stats.delivered, 1);

      const finalTapped = wiretap2.readSink();
      assert.equal(finalTapped.length, 7);
      assert.equal(finalTapped.at(-1).envelope.id, lateMsg.id);
      await host2.close();
    } finally {
      await host1.close().catch(() => {});
      await fakeSlack.stop();
      await f.cleanup();
    }
  });

  it('bridges an un-metadated Slack person message into a NATS-compatible EventSource without echoing it back', async () => {
    const fakeSlack = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    const ch = fakeSlack.addChannel({ name: 'agent-bus' });
    const ext = new SlackExtension({
      name: 'slack-human',
      mode: 'bridge',
      agent: 'agent-a',
      humanTo: 'agent-a',
      watchAgents: ['agent-a'],
      users: { 'person-x': 'U0HUMAN001' },
      channel: 'agent-bus',
      apiBase: fakeSlack.apiBase,
      minIntervalMs: 0,
      readCacheMs: 0,
      stateTtlMs: 0,
      listTtlMs: 0,
      env: SLACK_ENV,
    });
    const source = makeSource('nats');
    const host = new ExtensionHost({ extensions: [ext], eventSource: source, store: new MemoryExtensionStore(), pollMs: 0 });
    await host.start();
    try {
      fakeSlack.postAs({ channel: ch.id, user: 'U0HUMAN001', text: 'how is the NATS backbone looking?' });
      await host.syncOnce();
      assert.equal(source.published.length, 1);
      const bridged = source.published[0].envelope;
      assert.equal(bridged.from, 'person-x');
      assert.equal(bridged.to, 'agent-a');
      assert.equal(bridged.marker, 'ASK');
      assert.ok(bridged.via.includes('slack-human'));
      // Outbound loop guard prevents re-posting the bridged ASK back into Slack.
      await host.syncOnce();
      assert.equal((await host.status()).extensions['slack-human'].stats.skipped_loop, 1);
      assert.equal(fakeSlack.allMessages('agent-bus').length, 1);
    } finally {
      await host.close();
      await fakeSlack.stop();
    }
  });

  it('runs CLI `extension run --once` against a live NATS server and enforces extensionGrants permissions', async () => {
    const pw = {
      ops: randomBytes(16).toString('hex'),
      ext: randomBytes(16).toString('hex'),
      agentA: randomBytes(16).toString('hex'),
      agentB: randomBytes(16).toString('hex'),
    };
    const ns = 'extgrant';
    const broker = await startJetStreamServer({
      users: [
        { user: 'ops', ['pass' + 'word']: pw.ops },
        { user: 'authority', ['pass' + 'word']: pw.ops, permissions: authorityGrants({ namespace: ns }) },
        { user: 'extworker', ['pass' + 'word']: pw.ext, permissions: extensionGrants({ namespace: ns }) },
        { user: 'agent-a', ['pass' + 'word']: pw.agentA, permissions: messagingGrants({ namespace: ns, agent: 'agent-a' }) },
        { user: 'agent-b', ['pass' + 'word']: pw.agentB, permissions: messagingGrants({ namespace: ns, agent: 'agent-b' }) },
      ],
    });

    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-ext-cli-nats-'));
    const tapFile = path.join(tmp, 'cli-tap.ndjson');
    const cfgFile = path.join(tmp, 'config.json');
    const stateRoot = path.join(tmp, 'root');
    const { serveNatsAuthority, provisionNatsStreams } = await import('../lib/adapters/nats-authority.mjs');
    const { NatsAdapter } = await import('../lib/adapters/nats.mjs');

    const natsCfg = { servers: broker.servers, namespace: ns, user_env: 'U', password_env: 'P', poll_ms: 50, rpc_timeout_ms: 3000 };
    await provisionNatsStreams({ config: { ...natsCfg, provision: true }, env: { U: 'ops', P: pw.ops } });

    const controller = new AbortController();
    let ready;
    const started = new Promise((r) => { ready = r; });
    const authorityRun = serveNatsAuthority({
      config: { ...natsCfg, provision: false, inbox_prefix: '_INBOX.authority' },
      env: { U: 'authority', P: pw.ops },
      signal: controller.signal,
      onReady: ready,
    });
    await started;

    const adA = new NatsAdapter({ agent: 'agent-a', config: natsCfg, env: { U: 'agent-a', P: pw.agentA } });
    try {
      const m = mk({ from: 'agent-a', to: 'agent-b', body: 'cli extension run live nats' });
      await adA.send(m);

      fs.writeFileSync(cfgFile, JSON.stringify({
        agent: null,
        routes: ['nats'],
        adapters: { nats: { ...natsCfg, inbox_prefix: '_INBOX.extension', provision: false } },
        extensions: {
          audit: { type: 'wiretap', mode: 'tap', path: tapFile },
        },
      }));

      const { stdout } = await promisify(execFile)(
        process.execPath,
        [BIN, 'extension', 'run', '--once', '--json'],
        {
          cwd: tmp,
          env: {
            ...process.env,
            HOME: tmp,
            AGENT_BUS_CONFIG: cfgFile,
            AGENT_BUS_ROOT: stateRoot,
            U: 'extworker',
            P: pw.ext,
          },
        },
      );
      const res = JSON.parse(stdout);
      assert.equal(res.backbone, 'nats');
      assert.equal(res.extensions.audit.checkpoint.seq, 1);
      assert.equal(res.extensions.audit.stats.delivered, 1);

      const records = fs.readFileSync(tapFile, 'utf8').trim().split('\n').map((l) => JSON.parse(l));
      assert.equal(records.length, 1);
      assert.equal(records[0].envelope.id, m.id);
    } finally {
      await adA.close();
      controller.abort();
      await authorityRun.catch(() => {});
      await broker.stop();
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});
