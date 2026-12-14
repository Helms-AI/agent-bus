import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';
import { NatsAdapter } from '../lib/adapters/nats.mjs';
import { DEFAULTS, loadConfig } from '../lib/config.mjs';
import { createEnvelope } from '../lib/envelope.mjs';
import { BusError } from '../lib/errors.mjs';
import { BusEventBus } from '../lib/events.mjs';
import { BackboneExtension, checkExtensionStore } from '../lib/extensions/base.mjs';
import { FakeExtension } from '../lib/extensions/fake.mjs';
import {
  ExtensionHost,
  FileExtensionStore,
  MemoryExtensionStore,
  createNatsEventSource,
} from '../lib/extensions/host.mjs';
import {
  EXTENSION_REGISTRY,
  EXTENSION_TYPES,
  createExtension,
} from '../lib/extensions/index.mjs';
import { SlackExtension } from '../lib/extensions/slack.mjs';
import {
  EXTENSION_STORE_REGISTRY,
  EXTENSION_STORE_TYPES,
  KVExtensionStore,
  createExtensionStore,
} from '../lib/extensions/store-kv.mjs';
import { SubprocessExtension } from '../lib/extensions/subprocess.mjs';
import { WebhookExtension } from '../lib/extensions/webhook.mjs';
import { WiretapExtension } from '../lib/extensions/wiretap.mjs';
import { ensureIdentity } from '../lib/identity.mjs';
import { NatsConnectionPool } from '../lib/kv-nats.mjs';
import { builtinProtocol } from '../lib/protocol-bundle.mjs';
import { initProtocolKeys } from '../lib/protocol-registry.mjs';
import { protocolRuntime } from '../lib/protocol-runtime.mjs';
import { createScrubber } from '../lib/secrets-scrubber.mjs';
import { FakeSlack } from './helpers/fake-slack.mjs';
import { binary, natsFixture, startJetStreamServer } from './helpers/nats-server.mjs';

const BIN = path.join(import.meta.dirname, '..', 'scripts', 'agent-bus');
const BOT = ['xo', 'xb-', '1111111111-2222222222-', 'abcdefABCDEF1234567890'].join('');
const APP = ['xa', 'pp-1-A0APP00001-', '3333333333-', 'abcdef0123456789abcdef'].join('');
const SLACK_ENV = { SLACK_BOT_TOKEN: BOT, SLACK_APP_TOKEN: APP };

let seqNum = 0;
const mk = (over = {}) => createEnvelope({
  from: 'agent-a',
  to: 'agent-b',
  marker: 'PROGRESS',
  subject: `PROJ-1 v2 test ${++seqNum}`,
  body: `payload ${seqNum}`,
  ...over,
});

function makeTrackedSource(name = 'nats') {
  const events = [];
  const published = [];
  const readCalls = [];
  let failPublish = null;
  return {
    name,
    events,
    published,
    readCalls,
    setFailPublish(fn) {
      failPublish = fn;
    },
    push(evt) {
      const seq = evt.seq ?? events.length + 1;
      const full = { seq, cursor: String(seq).padStart(16, '0'), ts: new Date().toISOString(), source: name, ...evt };
      events.push(full);
      return full;
    },
    async readAfter(seq = 0, limit = 64) {
      readCalls.push({ seq, limit });
      return events.filter((e) => e.seq > seq).slice(0, limit);
    },
    async publish(envelope, meta) {
      if (failPublish) {
        const res = typeof failPublish === 'function' ? failPublish(envelope, meta) : failPublish;
        if (res) throw res instanceof Error ? res : new BusError('nats_unavailable', 'simulated publish outage');
      }
      published.push({ envelope, meta });
      return this.push({ kind: 'post', envelope, targets: [envelope.to], origin: meta?.origin });
    },
    async health() {
      return { ok: true };
    },
    async close() {},
  };
}

// ============================================================================
// 1. HOL Prevention, Bounded Read-Ahead, Backoff, Circuit Breaker & DLQ
// ============================================================================

describe('ExtensionHost v2: HOL prevention, retry backoff, circuit breaker & DLQ', () => {
  it('immediately dead-letters permanent errors (too_large), advances checkpoint, and never rescans or stalls siblings', async () => {
    const source = makeTrackedSource('nats');
    const busEvents = new BusEventBus({ maxHistory: 50 });
    const dlqEvents = [];
    busEvents.on('extension.dead_lettered', (e) => dlqEvents.push(e));

    const m1 = mk({ body: 'oversized message' });
    const m2 = mk({ body: 'healthy second message' });
    const m3 = mk({ body: 'healthy third message' });

    const strictExt = new FakeExtension({
      name: 'strict-ext',
      mode: 'replicate',
      failOn: (ev) => (ev.envelope?.id === m1.id ? new BusError('too_large', 'exceeds 3000 byte limit') : false),
    });
    const healthyExt = new FakeExtension({ name: 'healthy-ext', mode: 'replicate' });

    const store = new MemoryExtensionStore();
    const host = new ExtensionHost({
      extensions: [strictExt, healthyExt],
      eventSource: source,
      store,
      events: busEvents,
      pollMs: 0,
    });

    await host.start();
    try {
      source.readCalls.length = 0;
      source.push({ kind: 'post', envelope: m1, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: m2, targets: ['agent-b'] });
      await host.syncOnce();

      // Shared read-ahead window means both extensions shared ONE JetStream read!
      assert.equal(source.readCalls.length, 1);
      assert.equal(source.readCalls[0].seq, 0);

      // strict-ext dead-lettered seq 1, advanced past it, and delivered seq 2 in the same tick!
      assert.deepEqual(strictExt.events.map((e) => e.envelope.id), [m2.id]);
      assert.deepEqual(healthyExt.events.map((e) => e.envelope.id), [m1.id, m2.id]);

      const dead = await store.listDeadLetters('strict-ext');
      assert.equal(dead.length, 1);
      assert.equal(dead[0].seq, 1);
      assert.equal(dead[0].error.code, 'too_large');
      assert.equal(dead[0].attempts, 1);
      assert.equal(dlqEvents.length, 1);
      assert.equal(dlqEvents[0].data.extension, 'strict-ext');
      assert.equal(dlqEvents[0].data.reason, 'permanent');

      const st = await host.status();
      assert.equal(st.extensions['strict-ext'].checkpoint.seq, 2);
      assert.equal(st.extensions['strict-ext'].dlq_count, 1);
      assert.equal(st.extensions['strict-ext'].healthy, true);
      assert.equal(st.extensions['healthy-ext'].checkpoint.seq, 2);

      // Next tick with m3 reads strictly after seq 2 (zero rescan of seq 1..2).
      source.readCalls.length = 0;
      source.push({ kind: 'post', envelope: m3, targets: ['agent-b'] });
      await host.syncOnce();
      assert.equal(source.readCalls.length, 1);
      assert.equal(source.readCalls[0].seq, 2);
      assert.deepEqual(strictExt.events.map((e) => e.envelope.id), [m2.id, m3.id]);
    } finally {
      await host.close();
    }
  });

  it('skips backing-off, paused, and circuit-open extensions before reading JetStream (0 reads when all halted)', async () => {
    let now = 10_000;
    const source = makeTrackedSource('nats');
    const failing = new FakeExtension({
      name: 'backoff-ext',
      mode: 'replicate',
      failOn: () => new BusError('network', 'transient disconnect'),
    });
    const healthy = new FakeExtension({ name: 'fast-ext', mode: 'replicate' });

    const host = new ExtensionHost({
      extensions: [failing, healthy],
      eventSource: source,
      store: new MemoryExtensionStore(),
      pollMs: 0,
      retryBaseMs: 500,
      maxRetries: 3,
      circuitThreshold: 5,
      clock: () => now,
    });

    await host.start();
    try {
      source.readCalls.length = 0;
      source.push({ kind: 'post', envelope: mk({ body: 'seq-1' }), targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: mk({ body: 'seq-2' }), targets: ['agent-b'] });
      await host.syncOnce();
      // First tick: 1 shared read at seq 0; backoff-ext failed seq 1 and entered backoff (nextRetryAt = 10500).
      assert.equal(source.readCalls.length, 1);
      assert.equal(healthy.events.length, 2);
      assert.equal(failing.events.length, 0);

      // At t=10100 (within 500ms backoff): fast-ext only reads from seq 2, NEVER rescans from seq 0!
      now += 100;
      source.readCalls.length = 0;
      source.push({ kind: 'post', envelope: mk({ body: 'seq-3' }), targets: ['agent-b'] });
      await host.syncOnce();
      assert.equal(source.readCalls.length, 1);
      assert.equal(source.readCalls[0].seq, 2);
      assert.equal(healthy.events.length, 3);

      // Pause fast-ext while backoff-ext is still in backoff -> ALL extensions ineligible -> 0 JetStream reads!
      await host.pause('fast-ext');
      now += 100;
      source.readCalls.length = 0;
      await host.syncOnce();
      assert.equal(source.readCalls.length, 0);
    } finally {
      await host.close();
    }
  });

  it('enforces exponential backoff, opens circuit breaker, recovers on half-open probe, and replays/purges DLQ', async () => {
    let now = 1_000;
    const source = makeTrackedSource('nats');
    const busEvents = new BusEventBus({ maxHistory: 50 });
    const circuitOpens = [];
    const dlqAdded = [];
    busEvents.on('extension.circuit_open', (e) => circuitOpens.push(e));
    busEvents.on('extension.dead_lettered', (e) => dlqAdded.push(e));

    let outage = true;
    const ext = new FakeExtension({
      name: 'cb-ext',
      mode: 'replicate',
      failOn: () => (outage ? new BusError('timeout', 'downstream timed out') : false),
    });

    const store = new MemoryExtensionStore();
    const host = new ExtensionHost({
      extensions: [ext],
      eventSource: source,
      store,
      events: busEvents,
      pollMs: 0,
      retryBaseMs: 100,
      retryMaxMs: 1000,
      maxRetries: 2,
      deadLetterOnExhaust: true,
      circuitThreshold: 2,
      circuitCooldownMs: 500,
      clock: () => now,
    });

    await host.start();
    try {
      const m1 = mk({ body: 'first-transient' });
      const m2 = mk({ body: 'second-after-recovery' });
      source.push({ kind: 'post', envelope: m1, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: m2, targets: ['agent-b'] });

      // Attempt 1 (t=1000): fails, nextRetryAt = 1100 (100 * 2^0)
      await host.syncOnce();
      let st = await host.status();
      assert.equal(st.extensions['cb-ext'].checkpoint.seq, 0);
      assert.equal(st.extensions['cb-ext'].circuit.state, 'closed');
      assert.equal(st.extensions['cb-ext'].stats.errors, 1);

      // t=1050 (still backing off): skipped, no new error
      now = 1_050;
      await host.syncOnce();
      st = await host.status();
      assert.equal(st.extensions['cb-ext'].stats.errors, 1);
      assert.equal(st.extensions['cb-ext'].stats.skipped_backoff, 1);

      // Attempt 2 (t=1100): fails -> hits circuitThreshold=2 -> circuit opens! nextProbeAt = 1600
      now = 1_100;
      await host.syncOnce();
      st = await host.status();
      assert.equal(st.extensions['cb-ext'].circuit.state, 'open');
      assert.equal(circuitOpens.length, 1);
      assert.equal((await host.health()).ok, false);

      // t=1400 (circuit open, cooldown not elapsed): skipped, 0 reads
      now = 1_400;
      source.readCalls.length = 0;
      await host.syncOnce();
      assert.equal(source.readCalls.length, 0);
      assert.equal((await host.status()).extensions['cb-ext'].stats.skipped_circuit, 1);

      // t=1600 (cooldown elapsed): half-open probe fails (attempt 3 > maxRetries=2) -> dead-letters m1 & re-opens circuit!
      now = 1_600;
      await host.syncOnce();
      assert.equal(dlqAdded.length, 1);
      assert.equal(circuitOpens.length, 2);
      st = await host.status();
      assert.equal(st.extensions['cb-ext'].checkpoint.seq, 1);
      assert.equal(st.extensions['cb-ext'].dlq_count, 1);
      assert.equal(st.extensions['cb-ext'].circuit.state, 'open');

      const [queued] = await store.listDeadLetters('cb-ext');
      await assert.rejects(host.replayDeadLetters('missing'), { code: 'not_found' });
      await assert.rejects(host.replayDeadLetters('cb-ext', { id: 'missing' }), { code: 'not_found' });
      await assert.rejects(host.replayDeadLetters('cb-ext', { seq: 999 }), { code: 'not_found' });
      assert.deepEqual(await host.replayDeadLetters('cb-ext', { id: queued.id, limit: 0 }), {
        extension: 'cb-ext', replayed: 0, failed: 0, items: [],
      });
      const retry = await host.replayDeadLetters('cb-ext', { id: queued.id, limit: 1 });
      assert.equal(retry.replayed, 0);
      assert.equal(retry.failed, 1);
      assert.equal(retry.items[0].id, queued.id);
      assert.equal(retry.items[0].ok, false);
      const [retained] = await store.listDeadLetters('cb-ext');
      assert.equal(retained.id, queued.id);
      assert.equal(retained.attempts, queued.attempts + 1);

      // Endpoint recovers; advance past cooldown (t=2200) -> half-open probe delivers m2 and closes circuit!
      outage = false;
      now = 2_200;
      await host.syncOnce();
      st = await host.status();
      assert.equal(st.extensions['cb-ext'].circuit.state, 'closed');
      assert.equal(st.extensions['cb-ext'].healthy, true);
      assert.equal(st.extensions['cb-ext'].checkpoint.seq, 2);
      assert.deepEqual(ext.events.map((e) => e.envelope.id), [m2.id]);

      // Replay dead-lettered m1 now that endpoint is healthy!
      const replayed = await host.replayDeadLetters('cb-ext', { seq: 1 });
      assert.equal(replayed.replayed, 1);
      assert.equal(replayed.failed, 0);
      assert.equal((await store.listDeadLetters('cb-ext')).length, 0);
      assert.deepEqual(ext.events.map((e) => e.envelope.id), [m2.id, m1.id]);
    } finally {
      await host.close();
    }
  });

  it('retries transient extension.start() failures automatically during syncOnce()', async () => {
    let now = 5_000;
    let startFails = true;
    const source = makeTrackedSource('nats');
    const busEvents = new BusEventBus({ maxHistory: 20 });
    const startedEvents = [];
    busEvents.on('extension.started', (e) => startedEvents.push(e));

    const ext = new FakeExtension({
      name: 'slow-boot',
      mode: 'replicate',
      failStart: () => (startFails ? new BusError('nats_unavailable', 'boot dependency not ready') : false),
    });

    const host = new ExtensionHost({
      extensions: [ext],
      eventSource: source,
      store: new MemoryExtensionStore(),
      events: busEvents,
      pollMs: 0,
      startRetryBaseMs: 200,
      clock: () => now,
    });

    await host.start();
    try {
      assert.equal(ext.started, false);
      assert.equal(startedEvents.length, 0);

      const m1 = mk({ body: 'arrived during boot outage' });
      source.push({ kind: 'post', envelope: m1, targets: ['agent-b'] });

      // Before retry window (t=5100): still not started
      now = 5_100;
      await host.syncOnce();
      assert.equal(ext.started, false);
      assert.equal(ext.events.length, 0);

      // Dependency recovers, advance clock past retry window (t=5250): starts & catches up!
      startFails = false;
      now = 5_250;
      await host.syncOnce();
      assert.equal(ext.started, true);
      assert.equal(startedEvents.length, 1);
      assert.equal(startedEvents[0].data.recovered, true);
      assert.deepEqual(ext.events.map((e) => e.envelope.id), [m1.id]);
    } finally {
      await host.close();
    }
  });
});

// ============================================================================
// 2. Two-Phase Transactional Inbound Commit, Push Ingress & Lifecycle Hooks
// ============================================================================

describe('ExtensionHost v2: transactional inbound commit, push ingress & lifecycle hooks', () => {
  it('never advances cursor or drops FakeExtension inbound items when publish fails, and recovers with zero duplicates', async () => {
    const source = makeTrackedSource('nats');
    const bridge = new FakeExtension({ name: 'fake-bridge', mode: 'bridge' });
    const store = new MemoryExtensionStore();

    const host = new ExtensionHost({
      extensions: [bridge],
      eventSource: source,
      store,
      pollMs: 0,
    });

    await host.start();
    try {
      const m1 = mk({ from: 'agent-b', to: 'agent-a', body: 'first bridged' });
      const m2 = mk({ from: 'agent-b', to: 'agent-a', body: 'second bridged' });
      bridge.pushInbound(m1);
      bridge.pushInbound(m2);

      // Fail only on m2 during first sync -> partial batch failure!
      source.setFailPublish((env) => (env.id === m2.id ? new BusError('nats_unavailable', 'broker hiccup') : null));
      await host.syncOnce();

      // m1 published, m2 failed -> cursor must NOT have committed, nackInbound recorded m2!
      assert.deepEqual(source.published.map((p) => p.envelope.id), [m1.id]);
      assert.equal(bridge.nackedInbound.length, 1);
      assert.equal(bridge.nackedInbound[0].item.envelope.id, m2.id);
      const cpBefore = await store.getCheckpoint('fake-bridge');
      assert.equal(cpBefore.cursors['fake:fake-bridge'], undefined);

      // Broker recovers -> second sync dedupes m1 cleanly, publishes m2, commits cursor & calls ackInbound!
      source.setFailPublish(null);
      await host.syncOnce();
      assert.deepEqual(source.published.map((p) => p.envelope.id), [m1.id, m2.id]);
      assert.ok(bridge.ackedInbound.length >= 2);
      const cpAfter = await store.getCheckpoint('fake-bridge');
      assert.ok(cpAfter.cursors['fake:fake-bridge']);

      // Third sync produces zero duplicate publishes.
      await host.syncOnce();
      assert.equal(source.published.length, 2);
    } finally {
      await host.close();
    }
  });

  it('preserves SlackExtension inbound cursor on publish failure and delivers on retry (over FakeSlack)', async () => {
    const fakeSlack = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    const ch = fakeSlack.addChannel({ name: 'agent-bus' });
    const ext = new SlackExtension({
      name: 'slack-tx',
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
    const source = makeTrackedSource('nats');
    const store = new MemoryExtensionStore();
    const host = new ExtensionHost({ extensions: [ext], eventSource: source, store, pollMs: 0 });

    await host.start();
    try {
      fakeSlack.postAs({ channel: ch.id, user: 'U0HUMAN001', text: 'do not drop me' });

      // Simulate backbone publish failure on tick 1
      source.setFailPublish(true);
      await host.syncOnce();
      assert.equal(source.published.length, 0);
      assert.equal((await store.getCheckpoint('slack-tx')).cursors['slack:agent-a'], undefined);

      // Recover publish on tick 2 -> message MUST NOT have been lost!
      source.setFailPublish(null);
      await host.syncOnce();
      assert.equal(source.published.length, 1);
      assert.equal(source.published[0].envelope.from, 'person-x');
      assert.equal(source.published[0].meta.origin.sender_kind, 'person');
      assert.ok((await store.getCheckpoint('slack-tx')).cursors['slack:agent-a']);

      // Tick 3 -> cursor committed, zero duplicates
      await host.syncOnce();
      assert.equal(source.published.length, 1);
    } finally {
      await host.close();
      await fakeSlack.stop();
    }
  });

  it('reports extension health failures while skipping paused and disabled workers', async () => {
    class UnavailableWorker extends FakeExtension {
      async health() {
        throw new BusError('network', 'Worker unavailable');
      }
    }
    const store = new MemoryExtensionStore();
    const source = {
      ...makeTrackedSource('nats'),
      async health() { throw new BusError('network', 'Broker unavailable'); },
    };
    const host = new ExtensionHost({
      extensions: [
        new UnavailableWorker({ name: 'failing', mode: 'tap' }),
        new UnavailableWorker({ name: 'paused', mode: 'tap' }),
        new UnavailableWorker({ name: 'disabled', mode: 'tap', enabled: false }),
        new FakeExtension({ name: 'healthy', mode: 'tap' }),
      ],
      eventSource: source,
      store,
      pollMs: 0,
    });
    await store.setPaused('paused', true);
    try {
      const health = await host.health();
      assert.equal(health.ok, false);
      assert.deepEqual(health.backbone, { ok: false, code: 'network', detail: 'Broker unavailable' });
      assert.equal(health.extensions.healthy.ok, true);
      assert.deepEqual(health.extensions.paused, { ok: true, skipped: true, reason: 'paused', dlq_count: 0 });
      assert.deepEqual(health.extensions.disabled, { ok: true, skipped: true, reason: 'disabled', dlq_count: 0 });
      assert.deepEqual(health.extensions.failing, {
        ok: false, code: 'network', detail: 'Worker unavailable', circuit: 'closed', dlq_count: 0,
      });
    } finally {
      await host.close();
    }
  });

  it('catches up when notifications are unavailable and closes a recovered subscription', async () => {
    const source = makeTrackedSource('nats');
    const faults = [];
    let subscriptions = 0;
    let closed = 0;
    const worker = new FakeExtension({ name: 'audit', mode: 'tap' });
    const host = new ExtensionHost({
      extensions: [worker],
      eventSource: {
        ...source,
        async subscribe() {
          subscriptions += 1;
          if (subscriptions === 1) throw new BusError('network', 'Notifications unavailable');
          return { close() { closed += 1; } };
        },
      },
      store: new MemoryExtensionStore(),
      onError(fault) { faults.push(fault); },
      pollMs: 0,
    });
    const first = mk({ body: 'First delivery' });
    const second = mk({ body: 'Second delivery' });
    source.push({ kind: 'post', envelope: first });
    try {
      await host.start();
      await host.start();
      assert.equal(subscriptions, 1);
      assert.deepEqual(worker.events.map(({ envelope }) => envelope.id), [first.id]);
      assert.deepEqual(faults, [{
        extension: null, phase: 'subscribe', code: 'network', message: 'Notifications unavailable',
      }]);

      await host.stop();
      source.push({ kind: 'post', envelope: second });
      await host.start();
      assert.equal(subscriptions, 2);
      assert.deepEqual(worker.events.map(({ envelope }) => envelope.id), [first.id, second.id]);
    } finally {
      await host.close();
    }
    assert.equal(closed, 1);
  });

  it('closes other workers and the event source when a worker and the store reject shutdown', async () => {
    const stopped = [];
    const released = [];
    class ObservedWorker extends FakeExtension {
      async stop() {
        stopped.push(this.name);
        await super.stop();
        if (this.name === 'failing') throw new Error('Worker shutdown failed');
      }
    }
    class FailingStore extends MemoryExtensionStore {
      async close() {
        released.push('store');
        throw new Error('Store shutdown failed');
      }
    }
    const source = {
      ...makeTrackedSource('nats'),
      async close() { released.push('source'); },
    };
    const host = new ExtensionHost({
      extensions: ['failing', 'healthy'].map((name) => new ObservedWorker({ name, mode: 'tap' })),
      eventSource: source,
      store: new FailingStore(),
      pollMs: 0,
    });
    await host.start();
    await host.close();
    assert.deepEqual(stopped.sort(), ['failing', 'healthy']);
    assert.deepEqual(released.sort(), ['source', 'store']);
  });

  it('persists extension controls and isolates lifecycle hook failures', async () => {
    class FailingHooks extends FakeExtension {
      async onPause() {
        throw new BusError('network', 'Pause callback failed');
      }
      async onResume() {
        throw new BusError('network', 'Resume callback failed');
      }
    }

    const store = new MemoryExtensionStore();
    const host = new ExtensionHost({
      extensions: [
        new FailingHooks({ name: 'unstable', mode: 'tap' }),
        new FakeExtension({ name: 'healthy', mode: 'tap' }),
      ],
      eventSource: makeTrackedSource('nats'),
      store,
      pollMs: 0,
    });
    await host.start();
    try {
      await assert.rejects(host.pause('missing'), { code: 'not_found' });
      await assert.rejects(host.resume('missing'), { code: 'not_found' });
      assert.deepEqual(await host.pause('ALL'), { name: 'ALL', paused: true });
      assert.equal(await store.isPaused('unstable'), true);
      assert.equal(await store.isPaused('healthy'), true);
      let { extensions } = await host.status();
      assert.equal(extensions.unstable.last_error.phase, 'pause');
      assert.equal(extensions.healthy.healthy, true);

      assert.deepEqual(await host.resume('ALL'), { name: 'ALL', paused: false });
      assert.equal(await store.isPaused('unstable'), false);
      assert.equal(await store.isPaused('healthy'), false);
      ({ extensions } = await host.status());
      assert.equal(extensions.unstable.last_error.phase, 'resume');
      assert.equal(extensions.healthy.healthy, true);
    } finally {
      await host.close();
    }
  });

  it('supports push ingress via ctx.emitInbound, ctx.signal abort on stop, and onPause/onResume hooks', async () => {
    const source = makeTrackedSource('nats');
    const busEvents = new BusEventBus({ maxHistory: 20 });
    let capturedCtx = null;
    const lifecycle = [];
    let failAck = false;

    class PushBridgeExtension extends BackboneExtension {
      capabilities() {
        return { replicate: true, ingest: true, rooms: true, tap: false, ui_enhance: false };
      }
      async start(ctx) {
        capturedCtx = ctx;
        await super.start(ctx);
      }
      async onEvent() {}
      async pollInbound() {
        return [];
      }
      async ackInbound(items) {
        lifecycle.push(`ack:${items.length}`);
        if (failAck) throw new BusError('network', 'Acknowledgment unavailable');
      }
      async onPause() {
        lifecycle.push('pause');
      }
      async onResume() {
        lifecycle.push('resume');
      }
    }

    const pushExt = new PushBridgeExtension({ name: 'push-bridge', mode: 'bridge' });
    const mockProtocol = {
      async prepare(env) {
        return Object.freeze({
          ...env,
          protocol: { id: 'builtin', sequence: 1, revision: 'a'.repeat(64), digest: 'b'.repeat(64) },
        });
      },
    };
    const host = new ExtensionHost({
      extensions: [pushExt],
      eventSource: source,
      store: new MemoryExtensionStore(),
      events: busEvents,
      protocol: mockProtocol,
      pollMs: 0,
    });

    await host.start();
    try {
      assert.ok(capturedCtx);
      assert.equal(capturedCtx.signal.aborted, false);
      assert.equal(capturedCtx.events, busEvents);

      const env = mk({ from: 'person-x', to: 'agent-a', marker: 'ASK', body: 'pushed immediately' });
      const res = await capturedCtx.emitInbound({ envelope: env, sender_kind: 'person' });
      assert.equal(res.bridged, true);
      assert.equal(source.published.length, 1);
      assert.equal(source.published[0].envelope.protocol.sequence, 1);
      assert.deepEqual(source.published[0].meta.origin, { extension: 'push-bridge', sender_kind: 'person' });
      assert.ok(lifecycle.includes('ack:1'));

      failAck = true;
      const next = mk({ from: 'person-x', to: 'agent-a', marker: 'ASK', body: 'Second push' });
      const item = { envelope: next, sender_kind: 'person', cursorKey: 'relay', cursor: 'second' };
      assert.equal((await capturedCtx.emitInbound(item)).bridged, true);
      assert.equal((await host.store.getCheckpoint('push-bridge')).cursors.relay, 'second');
      await capturedCtx.emitInbound(item);
      assert.equal(source.published.length, 2);

      const retry = {
        envelope: mk({ from: 'person-x', to: 'agent-a', marker: 'ASK', body: 'Retry this push' }),
        sender_kind: 'person', cursorKey: 'relay', cursor: 'third',
      };
      source.setFailPublish(new BusError('network', 'Relay unavailable'));
      assert.deepEqual(await capturedCtx.emitInbound(retry), {
        bridged: false, reason: 'error', code: 'network',
      });
      assert.equal((await host.store.getCheckpoint('push-bridge')).cursors.relay, 'second');
      assert.equal(source.published.length, 2);
      source.setFailPublish(null);
      failAck = false;
      assert.equal((await capturedCtx.emitInbound(retry)).bridged, true);
      assert.equal((await host.store.getCheckpoint('push-bridge')).cursors.relay, 'third');
      assert.equal(source.published.length, 3);
      assert.equal((await host.status()).extensions['push-bridge'].healthy, true);

      await host.pause('push-bridge');
      await host.resume('push-bridge');
      assert.deepEqual(lifecycle.slice(-2), ['pause', 'resume']);

      const controlEvents = busEvents.history({ pattern: 'control.*' }).map((e) => e.type);
      assert.deepEqual(controlEvents, ['control.paused', 'control.resumed']);
    } finally {
      await host.close();
    }
    assert.equal(capturedCtx.signal.aborted, true);
  });
});

// ============================================================================
// 3. Batching (`onBatch`), InterceptorPipeline, SecretScrubber & BusEventBus Tap
// ============================================================================

describe('ExtensionHost v2: onBatch, InterceptorPipeline, SecretScrubber & runtime BusEventBus tap', () => {
  it('delivers contiguous events via onBatch and isolates permanent errors inside a batch', async () => {
    const source = makeTrackedSource('nats');
    const batches = [];
    const singles = [];
    let poisonId = null;

    class BatchExt extends BackboneExtension {
      constructor(opts) {
        super(opts);
        this.batchSize = 2;
      }
      capabilities() {
        return { replicate: true, ingest: false, rooms: true, tap: false, ui_enhance: false };
      }
      async onEvent(ev) {
        if (ev.envelope?.id === poisonId) {
          throw new BusError('too_large', 'single poison item');
        }
        singles.push(ev.envelope.id);
      }
      async onBatch(events) {
        if (events.some((e) => e.envelope?.id === poisonId)) {
          throw new BusError('too_large', 'batch contains poison item');
        }
        batches.push(events.map((e) => e.envelope.id));
      }
    }

    const ext = new BatchExt({ name: 'batcher', mode: 'replicate', markers: ['PROGRESS'] });
    const store = new MemoryExtensionStore();
    const host = new ExtensionHost({ extensions: [ext], eventSource: source, store, pollMs: 0 });
    await host.start();
    try {
      const e1 = mk({ body: 'b1' });
      const e2 = mk({ body: 'b2' });
      const e3 = mk({ body: 'b3' });
      const eFiltered = mk({ marker: 'HANDOFF', body: 'filtered out' });
      const e4 = mk({ body: 'b4' });
      const e5 = mk({ body: 'b5' });
      source.push({ kind: 'post', envelope: e1, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: e2, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: e3, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: eFiltered, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: e4, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: e5, targets: ['agent-b'] });

      await host.syncOnce();
      // [e1, e2] -> batch (maxBatch=2); [e3] flushed before eFiltered -> single; [e4, e5] -> batch!
      assert.deepEqual(batches, [[e1.id, e2.id], [e4.id, e5.id]]);
      assert.deepEqual(singles, [e3.id]);
      const st = await host.status();
      assert.equal(st.extensions.batcher.checkpoint.seq, 6);
      assert.equal(st.extensions.batcher.stats.delivered, 5);
      assert.equal(st.extensions.batcher.stats.batches, 2);

      // Poison pill inside a 2-event batch isolates the failing item and delivers the healthy sibling!
      const e6 = mk({ body: 'good-in-poison-batch' });
      const e7 = mk({ body: 'poison-in-batch' });
      poisonId = e7.id;
      source.push({ kind: 'post', envelope: e6, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: e7, targets: ['agent-b'] });
      await host.syncOnce();
      assert.ok(singles.includes(e6.id));
      const dead = await store.listDeadLetters('batcher');
      assert.equal(dead.length, 1);
      assert.equal(dead[0].seq, 8);
    } finally {
      await host.close();
    }
  });

  it('executes outbound/inbound InterceptorPipelines, blocks immutable slot tampering, and applies additive SecretScrubber', async () => {
    const source = makeTrackedSource('nats');
    const seen = [];
    const ext = new FakeExtension({
      name: 'intercept-ext',
      mode: 'bridge',
      onReceive: (ev) => seen.push(ev),
    });
    const scrubber = createScrubber({
      extraRules: [['org-code', /\bORG_SECRET_[0-9]{6}\b/]],
    });
    const host = new ExtensionHost({
      extensions: [ext],
      eventSource: source,
      store: new MemoryExtensionStore(),
      scrubber,
      pollMs: 0,
    });

    // Immutable security slots cannot accept custom interceptors
    for (const slot of ['core_pause', 'core_gate', 'core_loop', 'core_filter', 'core_scrub', 'core_deliver']) {
      assert.throws(() => host.useOutbound(slot, async (_c, next) => next()), (e) => e.code === 'bad_config');
    }
    for (const slot of ['core_pause', 'core_gate', 'core_validate', 'core_loop', 'core_filter', 'core_scrub', 'core_publish']) {
      assert.throws(() => host.useInbound(slot, async (_c, next) => next()), (e) => e.code === 'bad_config');
    }

    // Mutable outbound enrichment + veto
    const afterDelivered = [];
    const h1 = host.useOutbound('before_deliver', async (ctx, next) => {
      if (ctx.prepared?.envelope?.body?.includes('DROP_ME')) {
        return { veto: true, reason: 'policy_drop' };
      }
      ctx.prepared = { ...ctx.prepared, trace_tag: 'enriched-by-interceptor' };
      return next();
    });
    const h2 = host.useOutbound('after_deliver', async (ctx, next) => {
      if (ctx.result?.delivered) afterDelivered.push(ctx.prepared.envelope.id);
      return next();
    });

    // Mutable inbound veto
    const h3 = host.useInbound('before_publish', async (ctx, next) => {
      if (ctx.bridged?.body?.includes('BLOCK_INBOUND')) {
        return { veto: true, reason: 'inbound_policy_veto' };
      }
      return next();
    });

    await host.start();
    try {
      const mKeep = mk({ body: 'hello ORG_SECRET_123456' });
      const mDrop = mk({ body: 'please DROP_ME' });
      source.push({ kind: 'post', envelope: mKeep, targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: mDrop, targets: ['agent-b'] });

      ext.pushInbound(mk({ from: 'agent-b', to: 'agent-a', body: 'BLOCK_INBOUND payload' }));
      ext.pushInbound(mk({ from: 'agent-b', to: 'agent-a', body: 'allowed ORG_SECRET_999999' }));

      await host.syncOnce();

      assert.equal(seen.length, 1);
      assert.equal(seen[0].envelope.id, mKeep.id);
      assert.equal(seen[0].trace_tag, 'enriched-by-interceptor');
      assert.match(seen[0].envelope.body, /\[redacted:org-code\]/);
      assert.equal(seen[0].envelope.body.includes('123456'), false);
      assert.deepEqual(afterDelivered, [mKeep.id]);

      // Inbound: first vetoed, second published with custom scrubber applied
      assert.equal(source.published.length, 1);
      assert.match(source.published[0].envelope.body, /\[redacted:org-code\]/);
      assert.equal(source.published[0].envelope.body.includes('999999'), false);

      // Verify bypass attempt in mutable slot is rejected by InterceptorPipeline
      h1.close();
      h2.close();
      h3.close();
      const badHook = host.useOutbound('before_deliver', async () => ({ delivered: true, advance: true }));
      source.push({ kind: 'post', envelope: mk({ body: 'bypass attempt' }), targets: ['agent-b'] });
      await assert.rejects(() => host.syncOnce(), (e) => e.code === 'interceptor_bypass');
      badHook.close();
    } finally {
      await host.close();
    }
  });

  it('forwards runtime BusEventBus events to tap extensions via attachRuntimeEvents() with re-entrancy isolation', async () => {
    const busEvents = new BusEventBus({ maxHistory: 50 });
    const tap = new WiretapExtension({ name: 'runtime-tap', mode: 'tap' });
    const rep = new FakeExtension({ name: 'rep-only', mode: 'replicate' });
    let crashTapCalls = 0;
    const crashingTap = new FakeExtension({
      name: 'crash-tap',
      mode: 'tap',
      failOn: () => {
        crashTapCalls++;
        return new BusError('extension_failed', 'tap boom');
      },
    });

    const host = new ExtensionHost({
      extensions: [tap, rep, crashingTap],
      eventSource: null,
      store: new MemoryExtensionStore(),
      events: busEvents,
      pollMs: 0,
    });
    const sub = host.attachRuntimeEvents();
    await host.start();
    try {
      await busEvents.emitAsync({
        type: 'identity.takeover',
        tier: 'runtime',
        source: 'identity',
        actor: 'agent-a',
        data: { endpoint: 'agent-a-2' },
      });

      // Wiretap captured runtime security event (plus earlier extension.started events)
      const runtimeRecords = tap.records.filter((r) => r.kind === 'runtime');
      assert.ok(runtimeRecords.some((r) => r.event_type === 'identity.takeover' && r.actor === 'agent-a'));
      // Non-tap replicator did NOT receive runtime events
      assert.equal(rep.events.length, 0);
      // Crashing tap did NOT enter infinite extension.fault recursion
      assert.ok(crashTapCalls < 10);
    } finally {
      sub.close();
      await host.close();
    }
  });

  it('caps LRU adapter caches in SlackExtension and respects touchOnPoll=false default', async () => {
    const closedAgents = [];
    let touchCalls = 0;
    const ext = new SlackExtension({
      name: 'slack-lru',
      mode: 'bridge',
      agent: 'agent-a',
      watchAgents: ['agent-a'],
      maxAdapters: 2,
      adapterFactory: ({ agent }) => ({
        agent,
        _touch() {
          touchCalls++;
        },
        async send(env) {
          return { adapter: 'slack', id: env.id, duplicate: false, delivered: [env.to] };
        },
        async history() {
          return [];
        },
        async close() {
          closedAgents.push(agent);
        },
      }),
    });

    await ext.onEvent({ seq: 1, kind: 'post', envelope: mk({ from: 'agent-1' }) });
    await ext.onEvent({ seq: 2, kind: 'post', envelope: mk({ from: 'agent-2' }) });
    await ext.onEvent({ seq: 3, kind: 'post', envelope: mk({ from: 'agent-3' }) });
    assert.equal(ext.cachedAdapterCount, 2);
    assert.deepEqual(closedAgents, ['agent-1']);

    await ext.pollInbound({ transactional: true });
    assert.equal(touchCalls, 0, 'pollInbound must not call _touch() when touchOnPoll is false');
    await ext.stop();
  });
});

// ============================================================================
// 4. ExtensionStore SPI, FileExtensionStore DLQ, KVExtensionStore & Leader Lease
// ============================================================================

describe('ExtensionStore SPI: Memory, File, Registry & live KVExtensionStore', () => {
  let tmpDir;
  beforeEach(() => {
    tmpDir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'ab-extstore-v2-')));
  });
  afterEach(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

  it('registers file, nats, and memory stores in EXTENSION_STORE_TYPES with prototype safety', () => {
    assert.deepEqual(Object.keys(EXTENSION_STORE_TYPES).sort(), ['file', 'memory', 'nats']);
    assert.equal(EXTENSION_STORE_REGISTRY.has('constructor'), false);
    assert.throws(() => createExtensionStore('toString'), (e) => e.code === 'bad_store');

    const mem = createExtensionStore('memory');
    checkExtensionStore(mem, { requireSubclass: true });
    const file = createExtensionStore('file', { stateDir: tmpDir });
    checkExtensionStore(file, { requireSubclass: true });
  });

  it('bounds passive deduplication history and the in-memory dead-letter queue per extension', async () => {
    const store = new MemoryExtensionStore();
    for (let i = 0; i <= 4096; i += 1) {
      await store.markInboundSeen('audit', `message-${i}`);
    }
    assert.equal(await store.hasInboundSeen('audit', 'message-0'), false);
    assert.equal(await store.hasInboundSeen('audit', 'message-1'), true);
    assert.equal(await store.hasInboundSeen('audit', 'message-4096'), true);
    assert.equal(await store.hasInboundSeen('relay', 'message-4096'), false);

    for (let seq = 0; seq <= 1024; seq += 1) {
      await store.addDeadLetter('audit', { id: `failed-${seq}`, event: { seq }, attempts: 1 });
    }
    assert.equal(await store.removeDeadLetter('audit', 'failed-0'), false);
    assert.equal(await store.removeDeadLetter('relay', 'failed-1'), false);
    assert.deepEqual((await store.listDeadLetters('audit', { limit: 1 })).map(({ id }) => id), ['failed-1']);
    assert.deepEqual(await store.listDeadLetters('audit', { limit: 0 }), []);
    assert.equal(await store.clearDeadLetters('audit'), 1024);
    assert.equal(await store.clearDeadLetters('audit'), 0);
  });

  it('lets a passive extension store inspect state without changing checkpoints, pause flags, or dead letters', async () => {
    const writer = new FileExtensionStore(tmpDir);
    const reader = new FileExtensionStore(tmpDir, { readOnly: true });
    await writer.setCheckpoint('audit', { seq: 12, cursors: { local: 'first' } });
    await writer.setCheckpoint('audit', { cursors: { relay: 'second' } });
    await writer.markInboundSeen('audit', 'incoming');
    await writer.setPaused('audit', true);
    const record = await writer.addDeadLetter('audit', {
      event: { seq: 13, kind: 'post', envelope: mk({ body: 'Pending inspection' }) },
      error: new BusError('timeout', 'Delivery timed out'),
    });

    const checkpoint = await reader.getCheckpoint('audit');
    assert.equal(checkpoint.seq, 12);
    assert.deepEqual(checkpoint.cursors, { local: 'first', relay: 'second' });
    assert.equal(await reader.isPaused('audit'), true);
    assert.equal(await reader.hasInboundSeen('audit', 'incoming'), true);
    assert.deepEqual(await reader.listDeadLetters('audit', { limit: 0 }), []);
    assert.deepEqual(await reader.listDeadLetters('audit', { limit: 1 }), [record]);

    for (const mutate of [
      () => reader.setCheckpoint('audit', { seq: 30 }),
      () => reader.setPaused('audit', false),
      () => reader.markInboundSeen('audit', 'unseen'),
      () => reader.addDeadLetter('audit', record),
      () => reader.removeDeadLetter('audit', record.id),
      () => reader.clearDeadLetters('audit'),
    ]) {
      await assert.rejects(mutate, { code: 'read_only' });
    }
    assert.deepEqual(await writer.getCheckpoint('audit'), checkpoint);
    assert.equal(await writer.isPaused('audit'), true);
    assert.equal(await writer.hasInboundSeen('audit', 'unseen'), false);
    assert.deepEqual(await writer.listDeadLetters('audit'), [record]);
  });

  it('honors the legacy global pause file along with per-extension controls', async () => {
    const store = new FileExtensionStore(tmpDir);
    const legacyDir = path.join(tmpDir, 'paused');
    fs.mkdirSync(legacyDir);
    const legacyPause = path.join(legacyDir, 'ALL');
    fs.writeFileSync(legacyPause, 'paused');
    assert.equal(await store.isPaused('audit'), true);
    assert.equal(await store.isPaused('relay'), true);

    await store.setPaused('audit', true);
    await store.setPaused('ALL', true);
    fs.rmSync(legacyPause);
    assert.equal(await store.isPaused('relay'), true);
    await store.setPaused('ALL', false);
    assert.equal(await store.isPaused('relay'), false);
    assert.equal(await store.isPaused('audit'), true);
    await store.setPaused('audit', false);
    assert.equal(await store.isPaused('audit'), false);
  });

  it('recovers from unexpected on-disk metadata while keeping extension queues independent', async () => {
    const store = new FileExtensionStore(tmpDir);
    const audit = path.join(tmpDir, 'extensions', 'audit');
    fs.mkdirSync(audit, { recursive: true });
    fs.writeFileSync(path.join(audit, 'checkpoint.json'), JSON.stringify({
      seq: -1, cursors: ['invalid'], updated_at: 7,
    }));
    fs.writeFileSync(path.join(audit, 'inbound-seen.json'), JSON.stringify({ previous: true }));
    fs.writeFileSync(path.join(audit, 'dlq.json'), JSON.stringify({ id: 'invalid' }));

    assert.deepEqual(await store.getCheckpoint('audit'), { seq: 0, cursors: {}, updated_at: null });
    assert.equal(await store.hasInboundSeen('audit', 'previous'), false);
    assert.deepEqual(await store.listDeadLetters('audit'), []);
    assert.equal(await store.removeDeadLetter('audit', 'missing'), false);
    assert.equal(await store.clearDeadLetters('audit'), 0);

    await store.markInboundSeen('audit', 'recovered');
    assert.equal(await store.hasInboundSeen('audit', 'recovered'), true);
    const first = await store.addDeadLetter('audit', {
      event: { seq: 13, kind: 'post', envelope: mk({ body: 'First delivery' }) },
      attempts: 1,
    });
    await store.addDeadLetter('audit', { ...first, attempts: 2 });
    await store.addDeadLetter('relay', { ...first, attempts: 3 });
    assert.deepEqual((await store.listDeadLetters('audit')).map((record) => record.attempts), [2]);
    assert.equal(await store.clearDeadLetters('audit'), 1);
    assert.deepEqual(await store.listDeadLetters('audit'), []);
    assert.deepEqual((await store.listDeadLetters('relay')).map((record) => record.attempts), [3]);
  });

  it('persists FileExtensionStore checkpoints, inbound-seen, and DLQ with file locking and CLI dlq/health commands', async () => {
    const store = new FileExtensionStore(tmpDir);
    await store.setCheckpoint('audit', { seq: 12, cursors: { c1: '0001' } });
    assert.equal((await store.getCheckpoint('audit')).seq, 12);

    const rec1 = await store.addDeadLetter('audit', {
      event: { seq: 13, kind: 'post', envelope: mk({ body: 'dlq item 1' }) },
      error: new BusError('too_large', 'too big'),
      attempts: 1,
    });
    const rec2 = await store.addDeadLetter('audit', {
      event: { seq: 14, kind: 'post', envelope: mk({ body: 'dlq item 2' }) },
      error: new BusError('timeout', 'timed out'),
      attempts: 3,
    });
    assert.equal(rec1.seq, 13);
    assert.equal(rec2.seq, 14);
    assert.equal((await store.listDeadLetters('audit')).length, 2);
    assert.equal(await store.removeDeadLetter('audit', 13), true);
    assert.equal(await store.removeDeadLetter('audit', 999), false);
    assert.equal((await store.listDeadLetters('audit')).length, 1);

    // Exercise CLI `extension health`, `extension dlq list`, `extension dlq replay`, `extension dlq purge`
    const rootDir = path.join(tmpDir, 'cli-root');
    const cliStateDir = path.join(rootDir, 'state');
    const tapPath = path.join(tmpDir, 'cli-tap.ndjson');
    const cfgPath = path.join(tmpDir, 'config.json');
    fs.writeFileSync(cfgPath, JSON.stringify({
      agent: 'agent-a',
      routes: ['local'],
      extensions: {
        audit: { type: 'wiretap', mode: 'tap', path: tapPath },
      },
    }));

    const cliStore = new FileExtensionStore(cliStateDir);
    await cliStore.addDeadLetter('audit', {
      event: { seq: 5, kind: 'post', envelope: mk({ body: 'replayed via cli' }) },
      error: new BusError('extension_failed', 'transient disk error'),
      attempts: 2,
    });
    await cliStore.addDeadLetter('audit', {
      event: { seq: 6, kind: 'post', envelope: mk({ body: 'purged via cli' }) },
      error: new BusError('too_large', 'oversize'),
      attempts: 1,
    });

    const runCli = (args) => {
      const r = spawnSync(process.execPath, [BIN, ...args], {
        env: { PATH: process.env.PATH, HOME: tmpDir, AGENT_BUS_CONFIG: cfgPath, AGENT_BUS_ROOT: rootDir },
        cwd: tmpDir,
        encoding: 'utf8',
      });
      return { code: r.status, out: r.stdout, err: r.stderr };
    };

    const health = runCli(['extension', 'health', '--json']);
    assert.equal(health.code, 0, health.err);
    assert.equal(JSON.parse(health.out).ok, true);
    assert.equal(JSON.parse(health.out).extensions.audit.dlq_count, 2);

    const listed = runCli(['extension', 'dlq', 'list', 'audit', '--json']);
    assert.equal(listed.code, 0, listed.err);
    assert.equal(JSON.parse(listed.out).total, 2);

    const replayed = runCli(['extension', 'dlq', 'replay', 'audit', '5', '--json']);
    assert.equal(replayed.code, 0, replayed.err);
    assert.equal(JSON.parse(replayed.out).replayed, 1);
    assert.equal(fs.readFileSync(tapPath, 'utf8').trim().split('\n').length, 1);

    const purged = runCli(['extension', 'dlq', 'purge', 'audit', '--json']);
    assert.equal(purged.code, 0, purged.err);
    assert.equal(JSON.parse(purged.out).purged, 1);
    assert.equal((await cliStore.listDeadLetters('audit')).length, 0);
  });

  it('persists checkpoints, pause, inbound-seen, DLQ, and LeaseCoordinator leader locks in live KVExtensionStore', {
    skip: !binary && 'set AGENT_BUS_NATS_SERVER to a real nats-server binary',
    timeout: 20_000,
  }, async () => {
    const broker = await startJetStreamServer();
    const pool = new NatsConnectionPool();
    const store1 = createExtensionStore('nats', {
      config: { servers: broker.servers, provision: true, bucket: 'AGENT_BUS_EXT_TEST' },
      pool,
    });
    const store2 = new KVExtensionStore({
      config: { servers: broker.servers, provision: false, bucket: 'AGENT_BUS_EXT_TEST' },
      pool,
    });

    try {
      const h = await store1.health();
      assert.equal(h.ok, true);
      assert.equal(h.bucket, 'AGENT_BUS_EXT_TEST');

      // Checkpoints & cursors shared across two replicas
      await store1.setCheckpoint('slack', { seq: 7, cursors: { 'slack:agent-a': '1700.001' } });
      const cp = await store2.getCheckpoint('slack');
      assert.equal(cp.seq, 7);
      assert.equal(cp.cursors['slack:agent-a'], '1700.001');

      // Pause & global ALL pause
      assert.equal(await store2.isPaused('slack'), false);
      await store1.setPaused('slack', true);
      assert.equal(await store2.isPaused('slack'), true);
      await store1.setPaused('slack', false);
      assert.equal(await store2.isPaused('slack'), false);
      await store1.setPaused('ALL', true);
      assert.equal(await store2.isPaused('slack'), true);
      await store1.setPaused('ALL', false);

      // Inbound dedupe
      assert.equal(await store2.hasInboundSeen('slack', 'msg-abc-1'), false);
      await store1.markInboundSeen('slack', 'msg-abc-1');
      assert.equal(await store2.hasInboundSeen('slack', 'msg-abc-1'), true);

      // DLQ add, list, remove, clear
      await store1.addDeadLetter('slack', {
        event: { seq: 8, kind: 'post', envelope: mk({ body: 'kv dlq 8' }) },
        error: new BusError('too_large', 'too large for slack'),
        attempts: 1,
      });
      await store1.addDeadLetter('slack', {
        event: { seq: 9, kind: 'post', envelope: mk({ body: 'kv dlq 9' }) },
        error: new BusError('timeout', 'timed out'),
        attempts: 3,
      });
      const dead = await store2.listDeadLetters('slack');
      assert.deepEqual(dead.map((d) => d.seq), [8, 9]);
      assert.equal(await store2.removeDeadLetter('slack', 8), true);
      assert.equal((await store1.listDeadLetters('slack')).length, 1);
      assert.equal(await store1.clearDeadLetters('slack'), 1);
      assert.equal((await store2.listDeadLetters('slack')).length, 0);

      // Leader election lease via LeaseCoordinator on JetStream KV
      let observedOwner = null;
      await store1.withLeaderLease('host-primary', 'replica-1', async ({ token: fence }) => {
        assert.ok(fence);
        observedOwner = 'replica-1';
        await assert.rejects(
          () => store2.withLeaderLease('host-primary', 'replica-2', async () => {}, { ttlMs: 5000 }),
          (e) => e.code === 'lease_busy',
        );
      }, { ttlMs: 5000 });
      assert.equal(observedOwner, 'replica-1');

      // After replica-1 releases, replica-2 acquires cleanly
      const acquiredBy2 = await store2.withLeaderLease('host-primary', 'replica-2', async () => true, { ttlMs: 5000 });
      assert.equal(acquiredBy2, true);
    } finally {
      await store1.close();
      await store2.close();
      await pool.closeAll();
      await broker.stop();
    }
  });
});

// ============================================================================
// 5. Bridged Human Provenance & ProtocolBarrier SPI on Live NATS Authority
// ============================================================================

describe('NATS Authority & Adapter v2: bridged person provenance, capabilities & protocolBarrier SPI', {
  skip: !binary && 'set AGENT_BUS_NATS_SERVER to a real nats-server binary',
  timeout: 30_000,
}, () => {
  it('preserves senderKind === "person" across Slack -> ExtensionHost -> NatsAuthority -> NatsAdapter and rejects invalid origin', async () => {
    const f = await natsFixture();
    const fakeSlack = await new FakeSlack({ botToken: BOT, appToken: APP }).start();
    const ch = fakeSlack.addChannel({ name: 'agent-bus' });

    const { a, b } = f.adapters;
    assert.equal(a.capabilities().network, true);

    const bridge = new SlackExtension({
      name: 'slack-human',
      mode: 'bridge',
      agent: 'agent-a',
      humanTo: 'agent-a',
      watchAgents: ['agent-a'],
      users: { 'agent-b': 'U0HUMAN001' },
      channel: 'agent-bus',
      apiBase: fakeSlack.apiBase,
      minIntervalMs: 0,
      readCacheMs: 0,
      stateTtlMs: 0,
      listTtlMs: 0,
      env: SLACK_ENV,
    });

    const source = createNatsEventSource({
      config: f.configs,
      name: 'nats',
      env: f.envFor('ops'),
      adapter: b,
    });

    const host = new ExtensionHost({
      extensions: [bridge],
      eventSource: source,
      store: new MemoryExtensionStore(),
      backboneName: 'nats',
      pollMs: 0,
    });

    try {
      await host.start();

      // Human posts plain message in Slack -> bridged to agent-a over real NatsAuthority
      fakeSlack.postAs({ channel: ch.id, user: 'U0HUMAN001', text: 'please check the deployment' });
      await host.syncOnce();

      const inboxA = await f.reopen(a).history();
      assert.equal(inboxA.length, 1);
      assert.equal(inboxA[0].envelope.from, 'agent-b');
      assert.equal(inboxA[0].envelope.marker, 'ASK');
      assert.equal(a.senderKind(inboxA[0].raw), 'person');
      assert.deepEqual(inboxA[0].raw.origin, { extension: 'slack-human', sender_kind: 'person' });

      // Regular agent send defaults to senderKind === 'agent'
      const regularMsg = mk({ from: 'agent-b', to: 'agent-a', body: 'agent status update' });
      await b.send(regularMsg);
      const afterRegular = await f.reopen(a).history({}, inboxA[0].cursor);
      assert.equal(afterRegular.length, 1);
      assert.equal(a.senderKind(afterRegular[0].raw), 'agent');

      // Authority strictly rejects invalid origin metadata
      await assert.rejects(
        () => b.send(mk({ from: 'agent-b', to: 'agent-a' }), { origin: { extension: 'slack-human', sender_kind: 'robot' } }),
        (e) => e.code === 'bad_request',
      );
      await assert.rejects(
        () => b.send(mk({ from: 'agent-b', to: 'agent-a' }), { origin: { extension: '../evil', sender_kind: 'person' } }),
        (e) => e.code === 'bad_request',
      );
      await assert.rejects(
        () => b.send(mk({ from: 'agent-b', to: 'agent-a' }), { origin: { extension: 'slack-human', sender_kind: 'person', extra: 1 } }),
        (e) => e.code === 'bad_request',
      );
    } finally {
      await host.close();
      await fakeSlack.stop();
      await f.cleanup();
    }
  });

  it('installs signed protocol barriers via NatsAdapter.installProtocolBarrier(stage) capability SPI', async () => {
    const f = await natsFixture();
    const directory = path.join(f.root, 'identities');
    fs.mkdirSync(directory, { mode: 0o700 });
    const config = {
      ...structuredClone(DEFAULTS),
      root: path.join(f.root, 'admin'),
      agent: 'agent-d',
      routes: ['nats'],
      adapters: { nats: { ...f.configs, type: 'nats' } },
      identity: { directory, collision_policy: 'name' },
      record: { ...DEFAULTS.record, queue_dir: path.join(f.root, 'admin', 'records') },
      protocol: { publishers: ['agent-d'] },
    };
    const env = { ...f.envFor('agent-d'), HOME: config.root, AGENT_BUS_CONNECTION_ID: 'pub-1' };
    const identity = await ensureIdentity({ config, principal: 'agent-d', host: 'codex', session: 'pub-1', title: 'pub-1', cwd: f.root, env });
    config.registry = { agents: { 'agent-d': { may_send: '*', identity_devices: [identity.device] } }, roles: {} };
    await identity.refresh();

    initProtocolKeys({ config });
    const adapterD = new NatsAdapter({ agent: identity.mailbox, principal: 'agent-d', identity, config: f.configs, env });
    let runtime;
    try {
      runtime = await protocolRuntime({
        config,
        env,
        identity,
        beforeActivate: (stage) => adapterD.installProtocolBarrier(stage),
      });
      await f.stopAuthority();
      await f.startAuthority(config, runtime);

      const first = await runtime.registry.current();
      const published = await runtime.registry.publish(
        { ...builtinProtocol, id: 'spi-barrier-v1' },
        { actor: 'agent-d', expectedRevision: first.revision },
      );
      assert.equal(published.sequence, 1);
    } finally {
      await adapterD.close();
      await runtime?.close();
      await f.cleanup();
    }
  });
});

// ============================================================================
// 6. Webhook & Subprocess Registration, Config Validation & Compose Sidecar
// ============================================================================

describe('Extension Ecosystem: webhook & subprocess registration, config validation & docker-compose', () => {
  let tmpDir;
  beforeEach(() => {
    tmpDir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'ab-ext-eco-')));
  });
  afterEach(() => fs.rmSync(tmpDir, { recursive: true, force: true }));

  const put = (rel, obj) => {
    const file = path.join(tmpDir, rel);
    fs.mkdirSync(path.dirname(file), { recursive: true });
    fs.writeFileSync(file, JSON.stringify(obj));
    return file;
  };
  const envFor = () => ({
    AGENT_BUS_CONFIG: path.join(tmpDir, 'user', 'config.json'),
    AGENT_BUS_ROOT: path.join(tmpDir, 'state'),
    HOME: tmpDir,
  });

  it('registers webhook and subprocess in EXTENSION_REGISTRY / EXTENSION_TYPES and supports scoped overlays', () => {
    assert.deepEqual(Object.keys(EXTENSION_TYPES).sort(), ['fake', 'slack', 'subprocess', 'webhook', 'wiretap']);
    assert.equal(EXTENSION_REGISTRY.has('webhook'), true);
    assert.equal(EXTENSION_REGISTRY.has('subprocess'), true);
    assert.equal(EXTENSION_REGISTRY.has('toString'), false);

    const hook = createExtension('ops-hook', {
      type: 'webhook',
      mode: 'replicate',
      url: 'https://hooks.example.com/events',
      secret_env: 'OPS_HOOK_KEY',
      batch_size: 10,
    });
    assert.ok(hook instanceof WebhookExtension);
    assert.equal(hook.batchSize, 10);

    const sub = createExtension('custom-sidecar', {
      type: 'subprocess',
      mode: 'tap',
      command: process.execPath,
      args: ['worker.mjs'],
      sha256: 'a'.repeat(64),
      env_vars: ['MY_SIDECAR_OPT'],
    });
    assert.ok(sub instanceof SubprocessExtension);
    assert.equal(sub.mode, 'tap');

    // Scoped overlay via EXTENSION_REGISTRY.extend does not mutate global EXTENSION_TYPES
    const extended = EXTENSION_REGISTRY.extend({
      custom: (name) => new FakeExtension({ name, mode: 'replicate' }),
    });
    assert.equal(extended.has('custom'), true);
    assert.equal(EXTENSION_REGISTRY.has('custom'), false);
    assert.equal(Object.hasOwn(EXTENSION_TYPES, 'custom'), false);
  });

  it('validates webhook and subprocess configs and rejects raw secrets, SSRF URLs, and invalid fields', () => {
    put('user/config.json', {
      agent: 'agent-a',
      routes: ['local'],
      extensions: {
        hook: {
          type: 'webhook',
          mode: 'tap',
          url: 'https://hooks.example.com/bus',
          health_url: 'https://hooks.example.com/healthz',
          secret_env: 'MY_WEBHOOK_SIGNING_KEY',
          headers: { 'X-Team': 'platform' },
          include_kinds: ['post', 'archive'],
          timeout_ms: 5000,
          batch_size: 25,
          allow_http: false,
          allow_private: false,
        },
        sidecar: {
          type: 'subprocess',
          mode: 'replicate',
          command: process.execPath,
          args: ['--version'],
          cwd: tmpDir,
          sha256: 'b'.repeat(64),
          env_vars: ['SIDECAR_ENDPOINT'],
          timeout_ms: 10_000,
          max_frame_bytes: 65536,
          config: { topic: 'bus-events' },
        },
      },
    });
    const { config } = loadConfig({ cwd: tmpDir, env: envFor() });
    assert.equal(config.extensions.hook.url, 'https://hooks.example.com/bus');
    assert.equal(config.extensions.sidecar.max_frame_bytes, 65536);

    const loadBad = (extCfg) => {
      put('user/config.json', { agent: 'agent-a', routes: ['local'], extensions: extCfg });
      return () => loadConfig({ cwd: tmpDir, env: envFor() });
    };

    const rawToken = ['gh', 'p_', 'ConfigRejectToken012345678901234567'].join('');
    // Webhook rejections
    assert.throws(loadBad({ h: { type: 'webhook', url: 'http://hooks.example.com/events' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', url: 'https://169.254.169.254/latest' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', mode: 'bridge', url: 'https://hooks.example.com/events' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', url: 'https://hooks.example.com/events', ['sec' + 'ret']: 'raw-val' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', url: 'https://hooks.example.com/events', headers: { 'X-Auth': rawToken } } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', url: 'https://hooks.example.com/events', headers: { 'X-Agent-Bus-Signature-256': 'nope' } } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ h: { type: 'webhook', url: 'https://hooks.example.com/events', secret_env: 'bad-env-name' } }), (e) => e.code === 'bad_config');

    // Subprocess rejections
    assert.throws(loadBad({ s: { type: 'subprocess' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ s: { type: 'subprocess', command: 'node', sha256: 'not-hex' } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ s: { type: 'subprocess', command: 'node', env_vars: ['BAD-NAME'] } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ s: { type: 'subprocess', command: 'node', max_frame_bytes: 128 } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ s: { type: 'subprocess', command: 'node', config: { ['api_' + 'key']: 'never-inline' } } }), (e) => e.code === 'bad_config');
    assert.throws(loadBad({ s: { type: 'subprocess', command: 'node', config: { note: rawToken } } }), (e) => e.code === 'bad_config');
  });

  it('delivers batched events end-to-end through ExtensionHost -> WebhookExtension (created via createExtension)', async () => {
    const deliveries = [];
    const server = http.createServer((req, res) => {
      const chunks = [];
      req.on('data', (c) => chunks.push(c));
      req.on('end', () => {
        deliveries.push({
          eventHeader: req.headers['x-agent-bus-event'],
          body: JSON.parse(Buffer.concat(chunks).toString('utf8')),
        });
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.end('{"ok":true}');
      });
    });
    await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
    const port = server.address().port;

    const hook = createExtension('live-hook', {
      type: 'webhook',
      mode: 'replicate',
      url: `http://127.0.0.1:${port}/events`,
      batch_size: 2,
      allow_http: true,
    });
    const source = makeTrackedSource('nats');
    const host = new ExtensionHost({
      extensions: [hook],
      eventSource: source,
      store: new MemoryExtensionStore(),
      pollMs: 0,
    });

    await host.start();
    try {
      source.push({ kind: 'post', envelope: mk({ body: 'hook-1' }), targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: mk({ body: 'hook-2' }), targets: ['agent-b'] });
      source.push({ kind: 'post', envelope: mk({ body: 'hook-3' }), targets: ['agent-b'] });
      await host.syncOnce();

      // 2 events delivered as one batch, then 1 remaining event delivered singly!
      assert.equal(deliveries.length, 2);
      assert.equal(deliveries[0].eventHeader, 'batch');
      assert.equal(deliveries[0].body.count, 2);
      assert.equal(deliveries[1].eventHeader, 'post');
    } finally {
      await host.close();
      await new Promise((resolve) => server.close(resolve));
    }
  });

  it('includes the optional extensions profile sidecar in deploy/nats/docker-compose.yml', () => {
    const composePath = path.join(import.meta.dirname, '..', 'deploy', 'nats', 'docker-compose.yml');
    const compose = fs.readFileSync(composePath, 'utf8');
    assert.match(compose, /^\s{2}extensions:/m);
    assert.match(compose, /profiles:\s*\["extensions"\]/);
    assert.match(compose, /"extension",\s*"run"/);
  });
});
