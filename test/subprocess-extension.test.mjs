import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, it } from 'node:test';
import { createEnvelope } from '../lib/envelope.mjs';
import { BusError } from '../lib/errors.mjs';
import { extensionConformance } from '../lib/extensions/conformance.mjs';
import { FakeExtension } from '../lib/extensions/fake.mjs';
import { ExtensionHost, MemoryExtensionStore } from '../lib/extensions/host.mjs';
import { SUBPROCESS_PROTOCOL_VERSION, SubprocessExtension } from '../lib/extensions/subprocess.mjs';
import { registerSecret, unregisterSecret } from '../lib/secrets.mjs';

const WORKER_SCRIPT = `
import fs from 'node:fs';
import readline from 'node:readline';

const stateFile = process.env.WORKER_STATE_FILE || null;
const state = {
  initialized: null,
  envKeys: Object.keys(process.env).sort(),
  events: [],
  batches: [],
  acks: [],
  nacks: [],
  shutdownCalled: false,
};

function persist() {
  if (!stateFile) return;
  const next = stateFile + '.tmp';
  fs.writeFileSync(next, JSON.stringify(state));
  fs.renameSync(next, stateFile);
}

function send(obj) {
  process.stdout.write(JSON.stringify(obj) + '\\n');
}

function reply(id, result) {
  send({ jsonrpc: '2.0', id, result });
}

function fail(id, message, code = 'worker_error') {
  send({ jsonrpc: '2.0', id, error: { code: -32000, message, data: { code } } });
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });

rl.on('line', (line) => {
  if (!line.trim()) return;
  let msg;
  try {
    msg = JSON.parse(line);
  } catch {
    return;
  }

  if (msg.id === undefined) {
    if (msg.method === 'ackInbound') {
      state.acks.push(...(msg.params?.ids ?? []));
      persist();
    } else if (msg.method === 'nackInbound') {
      state.nacks.push(msg.params);
      persist();
    }
    return;
  }

  const cfg = state.initialized?.config ?? {};
  switch (msg.method) {
    case 'initialize': {
      state.initialized = msg.params;
      persist();
      const c = msg.params?.config ?? {};
      if (c.badCaps) {
        reply(msg.id, { protocol_version: 1, capabilities: { replicate: false, ingest: false, rooms: false, tap: false, ui_enhance: false } });
        return;
      }
      const mode = msg.params?.mode ?? 'replicate';
      const caps = c.capabilities ?? (
        mode === 'tap'
          ? { replicate: false, ingest: false, rooms: true, tap: true, ui_enhance: false }
          : mode === 'bridge'
            ? { replicate: true, ingest: true, rooms: true, tap: false, ui_enhance: false }
            : { replicate: true, ingest: false, rooms: true, tap: false, ui_enhance: false }
      );
      reply(msg.id, {
        protocol_version: 1,
        capabilities: caps,
        batch: c.batch !== false,
        poll_inbound: Boolean(c.pollInbound),
      });
      if (Array.isArray(c.pushOnInit) && c.pushOnInit.length > 0) {
        send({ jsonrpc: '2.0', method: 'inbound', params: { items: c.pushOnInit } });
      }
      return;
    }
    case 'event': {
      const ev = msg.params?.event;
      if (cfg.logStderrOnEvent) {
        process.stderr.write(cfg.logStderrOnEvent + '\\n');
      }
      if (cfg.crashOnBody && ev?.envelope?.body?.includes(cfg.crashOnBody)) {
        process.exit(42);
      }
      state.events.push(ev);
      persist();
      if (ev?.envelope?.body === 'TRIGGER_INBOUND' && cfg.inboundReply) {
        send({ jsonrpc: '2.0', method: 'inbound', params: { items: [cfg.inboundReply] } });
      }
      reply(msg.id, { delivered: true, count: state.events.length });
      return;
    }
    case 'eventBatch': {
      const list = msg.params?.events ?? [];
      state.batches.push(list);
      state.events.push(...list);
      persist();
      reply(msg.id, { delivered: list.length });
      return;
    }
    case 'pollInbound': {
      const items = Array.isArray(cfg.polledItems) ? cfg.polledItems.splice(0) : [];
      reply(msg.id, { items });
      return;
    }
    case 'health': {
      reply(msg.id, { ok: true, received: state.events.length, acks: state.acks.length });
      return;
    }
    case 'shutdown': {
      state.shutdownCalled = true;
      persist();
      if (cfg.ignoreShutdown) {
        return;
      }
      reply(msg.id, { ok: true });
      setTimeout(() => process.exit(0), 5);
      return;
    }
    default:
      fail(msg.id, 'unknown method ' + msg.method, 'method_not_found');
  }
});
`;

function createWorkerFixture() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ab-subext-'));
  const scriptPath = path.join(dir, 'worker.mjs');
  const stateFile = path.join(dir, 'state.json');
  fs.writeFileSync(scriptPath, WORKER_SCRIPT, 'utf8');
  const sha256 = crypto.createHash('sha256').update(fs.readFileSync(scriptPath)).digest('hex');
  return {
    dir,
    scriptPath,
    stateFile,
    sha256,
    readState() {
      return fs.existsSync(stateFile) ? JSON.parse(fs.readFileSync(stateFile, 'utf8')) : null;
    },
    cleanup() {
      fs.rmSync(dir, { recursive: true, force: true });
    },
  };
}

function makeEnvelope(over = {}) {
  return createEnvelope({
    from: 'agent-a',
    to: 'agent-b',
    marker: 'PROGRESS',
    subject: 'PROJ-1 subprocess check',
    body: 'hello from backbone',
    ...over,
  });
}

describe('SubprocessExtension (Tier 3 Out-of-Process Protocol v1)', () => {
  it('verifies sha256 digest pin (passing match and rejecting mismatch before spawn)', async () => {
    const fx = createWorkerFixture();
    try {
      const badExt = new SubprocessExtension({
        name: 'pinned-bad',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        sha256: '0'.repeat(64),
        env_vars: ['WORKER_STATE_FILE'],
        env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
      });

      await assert.rejects(
        () => badExt.start({ backbone: 'nats' }),
        (err) => err instanceof BusError && err.code === 'digest_mismatch',
      );
      assert.equal(fx.readState(), null, 'child must never spawn on digest mismatch');

      const goodExt = new SubprocessExtension({
        name: 'pinned-ok',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        sha256: fx.sha256,
        env_vars: ['WORKER_STATE_FILE'],
        env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
      });
      try {
        await goodExt.start({ backbone: 'nats' });
        assert.equal(goodExt.started, true);
        assert.equal(fx.readState().initialized.protocol_version, SUBPROCESS_PROTOCOL_VERSION);
        const h = await goodExt.health();
        assert.equal(h.ok, true);
      } finally {
        await goodExt.stop();
      }
      assert.equal(fx.readState().shutdownCalled, true);
    } finally {
      fx.cleanup();
    }
  });

  it('isolates parent environment variables and rejects incompatible capabilities', async () => {
    const fx = createWorkerFixture();
    try {
      const ext = new SubprocessExtension({
        name: 'env-isolated',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        env_vars: ['WORKER_STATE_FILE', 'ALLOWED_VAR'],
        env: {
          PATH: process.env.PATH,
          WORKER_STATE_FILE: fx.stateFile,
          ALLOWED_VAR: 'visible',
          PARENT_SENSITIVE_CRED: 'must-not-leak',
        },
      });
      try {
        await ext.start({});
        const st = fx.readState();
        assert.ok(st.envKeys.includes('ALLOWED_VAR'));
        assert.equal(st.envKeys.includes('PARENT_SENSITIVE_CRED'), false);
      } finally {
        await ext.stop();
      }

      const badCapsExt = new SubprocessExtension({
        name: 'bad-caps',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        config: { badCaps: true },
      });
      await assert.rejects(
        () => badCapsExt.start({}),
        (err) => err instanceof BusError && err.code === 'bad_extension',
      );
    } finally {
      fx.cleanup();
    }
  });

  it('delivers scrubbed events via onEvent and batches via onBatch, scrubbing stderr too', async () => {
    const fx = createWorkerFixture();
    const runtimeVal = 'subproc-runtime-val-55443322';
    registerSecret(runtimeVal);
    try {
      const ext = new SubprocessExtension({
        name: 'batch-worker',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        env_vars: ['WORKER_STATE_FILE'],
        env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
        config: { batch: true, logStderrOnEvent: `diag line with ${runtimeVal}` },
      });
      try {
        await ext.start({ backbone: 'nats' });
        assert.equal(ext.supportsBatch, true);

        const e1 = makeEnvelope({ body: `msg carrying ${runtimeVal}` });
        await ext.onEvent({ seq: 1, kind: 'post', envelope: e1, targets: ['agent-b'] });

        const e2 = makeEnvelope({ body: 'batch item 2' });
        const e3 = makeEnvelope({ body: 'batch item 3' });
        const batchRes = await ext.onBatch([
          { seq: 2, kind: 'post', envelope: e2, targets: ['agent-b'] },
          { seq: 3, kind: 'post', envelope: e3, targets: ['agent-b'] },
        ]);
        assert.equal(batchRes.delivered, 2);

        const st = fx.readState();
        assert.equal(st.events.length, 3);
        assert.equal(st.batches.length, 1);
        assert.equal(st.batches[0].length, 2);
        assert.equal(JSON.stringify(st.events[0]).includes(runtimeVal), false);
        assert.match(st.events[0].envelope.body, /\[redacted\]/);

        // Wait briefly for stderr flush and verify scrubbing
        await new Promise((r) => setTimeout(r, 25));
        const stderrJoined = ext.stderrLines.join('\n');
        assert.equal(stderrJoined.includes(runtimeVal), false);
        assert.match(stderrJoined, /\[redacted\]/);
      } finally {
        await ext.stop();
      }
    } finally {
      unregisterSecret(runtimeVal);
      fx.cleanup();
    }
  });

  it('supports bridge mode inbound push (emitInbound), pull (pollInbound), and ackInbound/nackInbound', async () => {
    const fx = createWorkerFixture();
    try {
      const pushedEnv = makeEnvelope({ body: 'pushed via notification' });
      const polledEnv = makeEnvelope({ body: 'polled via rpc' });

      // 1. Push via ctx.emitInbound + ackInbound / nackInbound
      const emitted = [];
      const pushExt = new SubprocessExtension({
        name: 'bridge-push',
        mode: 'bridge',
        command: process.execPath,
        args: [fx.scriptPath],
        env_vars: ['WORKER_STATE_FILE'],
        env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
        config: { pushOnInit: [{ envelope: pushedEnv }] },
      });
      try {
        await pushExt.start({
          backbone: 'nats',
          emitInbound: async (item) => {
            emitted.push(item);
          },
        });
        // The worker handles lines in order. Its health reply follows earlier notifications.
        assert.equal((await pushExt.health()).ok, true);
        assert.equal(emitted.length, 1);
        assert.equal(emitted[0].envelope.id, pushedEnv.id);

        await pushExt.ackInbound([pushedEnv.id]);
        await pushExt.nackInbound('bad-id-1', 'policy_denied');
        assert.equal((await pushExt.health()).ok, true);

        const st = fx.readState();
        assert.deepEqual(st.acks, [pushedEnv.id]);
        assert.equal(st.nacks.length, 1);
        assert.equal(st.nacks[0].id, 'bad-id-1');
        assert.equal(st.nacks[0].reason, 'policy_denied');
      } finally {
        await pushExt.stop();
      }

      // 2. Buffered inbound + pollInbound RPC when emitInbound is not supplied
      const pullExt = new SubprocessExtension({
        name: 'bridge-pull',
        mode: 'bridge',
        command: process.execPath,
        args: [fx.scriptPath],
        env_vars: ['WORKER_STATE_FILE'],
        env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
        config: {
          pollInbound: true,
          pushOnInit: [{ envelope: pushedEnv }],
          polledItems: [{ envelope: polledEnv }],
        },
      });
      try {
        await pullExt.start({ backbone: 'nats' });
        assert.equal((await pullExt.health()).ok, true);
        const items = await pullExt.pollInbound({});
        const ids = items.map((i) => i.envelope.id);
        assert.ok(ids.includes(pushedEnv.id));
        assert.ok(ids.includes(polledEnv.id));
      } finally {
        await pullExt.stop();
      }
    } finally {
      fx.cleanup();
    }
  });

  it('isolates subprocess crashes in ExtensionHost and reports process_exited on health()', async () => {
    const fx = createWorkerFixture();
    try {
      const crashing = new SubprocessExtension({
        name: 'crash-sub',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        config: { crashOnBody: 'BOOM' },
      });
      const healthy = new FakeExtension({ name: 'healthy-sibling', mode: 'replicate' });

      const events = [];
      const source = {
        name: 'nats',
        async readAfter(seq = 0) {
          return events.filter((e) => e.seq > seq);
        },
        async health() {
          return { ok: true };
        },
        async close() {},
      };

      const faults = [];
      const host = new ExtensionHost({
        extensions: [crashing, healthy],
        eventSource: source,
        store: new MemoryExtensionStore(),
        pollMs: 0,
        onError: (e) => faults.push(e),
      });

      await host.start();
      try {
        events.push({
          seq: 1,
          cursor: '0000000000000001',
          kind: 'post',
          ts: new Date().toISOString(),
          envelope: makeEnvelope({ body: 'trigger BOOM crash' }),
          targets: ['agent-b'],
        });
        await host.syncOnce();

        const st = await host.status();
        assert.equal(st.extensions['crash-sub'].healthy, false);
        assert.equal(st.extensions['crash-sub'].stats.errors, 1);
        assert.equal(st.extensions['healthy-sibling'].healthy, true);
        assert.equal(st.extensions['healthy-sibling'].stats.delivered, 1);
        assert.ok(faults.some((f) => f.extension === 'crash-sub' && f.code === 'process_exited'));

        const h = await crashing.health();
        assert.equal(h.ok, false);
        assert.equal(h.code, 'process_exited');
      } finally {
        await host.close();
      }
    } finally {
      fx.cleanup();
    }
  });

  it('escalates to SIGTERM when child ignores graceful shutdown', async () => {
    const fx = createWorkerFixture();
    try {
      const ext = new SubprocessExtension({
        name: 'stubborn',
        mode: 'replicate',
        command: process.execPath,
        args: [fx.scriptPath],
        shutdown_timeout_ms: 150,
        config: { ignoreShutdown: true },
      });
      await ext.start({});
      await ext.stop();
      const h = await ext.health();
      assert.equal(h.ok, false);
      assert.equal(h.code, 'process_exited');
    } finally {
      fx.cleanup();
    }
  });
});

extensionConformance(async () => {
  const fx = createWorkerFixture();
  const extension = new SubprocessExtension({
    name: 'subproc-conf',
    mode: 'replicate',
    command: process.execPath,
    args: [fx.scriptPath],
    sha256: fx.sha256,
    env_vars: ['WORKER_STATE_FILE'],
    env: { ...process.env, WORKER_STATE_FILE: fx.stateFile },
  });
  return {
    extension,
    readDelivered: async () => fx.readState()?.events ?? [],
    cleanup: async () => fx.cleanup(),
  };
}, { label: 'SubprocessExtension' });
