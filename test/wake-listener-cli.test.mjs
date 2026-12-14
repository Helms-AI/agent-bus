import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import { once } from 'node:events';
import { chmodSync, existsSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { reconcile } from '../plugins/agent-bus/scripts/wake-listener.mts';
import { test } from 'node:test';

const cli = fileURLToPath(new URL('../plugins/agent-bus/scripts/wake-listener.mts', import.meta.url));

/** @param {import('node:test').TestContext} t @param {boolean} [wrongReply] */
function fixture(t, wrongReply = false) {
  const root = realpathSync(mkdtempSync(join(tmpdir(), 'agent-bus-wake-cli-')));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const binary = join(root, 'fixture-inbox');
  const provider = join(root, 'fixture-notifier');
  const calls = join(root, 'calls.jsonl');
  const poke = join(root, 'poke');
  const env = {
    HOME: root, PATH: process.env.PATH,
    AGENT_BUS_BIN: binary,
    AGENT_BUS_WAKE_DIR: root,
    AGENT_BUS_WAKE_SINCE: '2001-01-01T00:00:00Z',
  };
  const args = ['sample', 'fixture', 'agent', 'reader', provider];
  const directory = join(root, 'sample.agent.reader');
  writeFileSync(binary, `#!${process.execPath}
if (process.argv.includes('watch-events')) {
  const { existsSync, unlinkSync } = require('node:fs');
  setInterval(() => {
    if (!existsSync(${JSON.stringify(poke)})) return;
    unlinkSync(${JSON.stringify(poke)});
    process.stdout.write('fixture event\\n');
  }, 10);
} else {
  let input = '';
  process.stdin.setEncoding('utf8').on('data', chunk => { input += chunk; });
  process.stdin.on('end', () => {
    const request = JSON.parse(input);
    if (request.contract !== 'agent-messaging@1' || process.env.AGENT_BUS_PROFILE !== 'sample') process.exit(2);
    const result = request.op === 'status'
      ? { connected: true, endpoint: 'reader', actorKind: 'agent' }
      : { nextCursor: 'after', messages: request.params.cursor ? [] : [{
          id: 'item', timestamp: new Date().toISOString(), mentions: ['reader'], body: 'fixture body',
        }] };
    process.stdout.write(JSON.stringify({ spi: '0.2', ok: true, id: ${wrongReply} ? 'unrelated' : request.id, result }));
  });
}
`, { mode: 0o700 });
  writeFileSync(provider, `#!${process.execPath}
const { appendFileSync } = require('node:fs');
let input = '';
process.stdin.setEncoding('utf8').on('data', chunk => { input += chunk; });
process.stdin.on('end', () => {
  const request = JSON.parse(input);
  if (request.contract !== 'session-wakeup@1') process.exit(2);
  const result = request.op === 'capabilities'
    ? { modes: ['notify'] }
    : { requestId: request.params.requestId, state: 'accepted' };
  appendFileSync(${JSON.stringify(calls)}, JSON.stringify(request) + '\\n');
  process.stdout.write(JSON.stringify({ spi: '0.2', ok: true, id: request.id, result }));
});
`, { mode: 0o700 });
  return { root, env, args, directory, provider, calls, poke };
}

/** @param {string} filepath @param {(content: string) => boolean} accept */
async function awaitStatus(filepath, accept) {
  for (let attempt = 0; attempt < 150; attempt += 1) {
    if (existsSync(filepath) && accept(readFileSync(filepath, 'utf8'))) return;
    await delay(30);
  }
  assert.fail(`Fixture did not report expected state for ${filepath}`);
}

test('wake listener binds a trusted local connection, notifies once, and shuts down its watcher', async (t) => {
  const { root, env, args, directory, calls, poke } = fixture(t);
  const heartbeat = join(directory, 'heartbeat.json');
  const launch = () => {
    const child = spawn(process.execPath, [cli, ...args], { cwd: root, env, stdio: ['ignore', 'ignore', 'pipe'] });
    const closed = once(child, 'close');
    t.after(async () => {
      if (child.exitCode !== null || child.signalCode !== null) return;
      child.kill('SIGTERM');
      const fallback = setTimeout(() => child.kill('SIGKILL'), 2500);
      try { await closed; } finally { clearTimeout(fallback); }
    });
    return { child, closed };
  };

  const first = launch();
  await awaitStatus(heartbeat, text => JSON.parse(text).online === true);
  const binding = readFileSync(join(directory, 'binding.json'), 'utf8');
  const checkpoint = readFileSync(join(directory, 'checkpoint.json'), 'utf8');
  assert.equal(JSON.parse(checkpoint).cursor, 'after');
  assert.doesNotMatch(checkpoint, /fixture body/);
  const logged = readFileSync(calls, 'utf8');
  const requests = logged.trim().split('\n').map(line => JSON.parse(line));
  assert.deepEqual(requests.map(request => request.op), ['capabilities', 'wake']);
  assert.deepEqual(Object.keys(requests[1].params).sort(), ['mode', 'requestId']);
  assert.equal(requests[1].params.mode, 'notify');
  assert.match(requests[1].params.requestId, /^[a-f0-9]{64}$/);
  assert.doesNotMatch(logged, /fixture body/);
  const initialHeartbeat = JSON.parse(readFileSync(heartbeat, 'utf8')).at;
  writeFileSync(poke, '');
  await awaitStatus(heartbeat, text => JSON.parse(text).at > initialHeartbeat);
  assert.equal(readFileSync(calls, 'utf8'), logged);
  first.child.kill('SIGTERM');
  assert.deepEqual(await first.closed, [0, null]);
  assert.equal(JSON.parse(readFileSync(heartbeat, 'utf8')).online, false);

  const reopened = launch();
  await awaitStatus(heartbeat, text => JSON.parse(text).online === true);
  reopened.child.kill('SIGTERM');
  assert.deepEqual(await reopened.closed, [0, null]);
  assert.equal(readFileSync(calls, 'utf8'), logged);
  assert.equal(readFileSync(join(directory, 'binding.json'), 'utf8'), binding);
});

test('wake listener rejects an invalid start time, changed binding and non-private root', async (t) => {
  const { root, env, args, directory, provider, calls } = fixture(t);
  const run = (fixtureEnv) => spawnSync(process.execPath, [cli, ...args], {
    cwd: root, env: fixtureEnv, encoding: 'utf8', timeout: 4000,
  });
  const malformed = run({ ...env, AGENT_BUS_WAKE_SINCE: 'not-a-date' });
  assert.equal(malformed.status, 1, malformed.stderr);
  assert.match(malformed.stderr, /Check the private connection binding/);
  assert.ok(!existsSync(join(directory, 'binding.json')));

  writeFileSync(join(directory, 'binding.json'), JSON.stringify({
    profile: 'sample', namespace: 'other', kind: 'agent', endpoint: 'reader', since: 0, provider,
  }), { mode: 0o600 });
  const changed = run(env);
  assert.equal(changed.status, 1, changed.stderr);
  assert.match(changed.stderr, /Check the private connection binding/);
  assert.ok(!existsSync(calls));

  chmodSync(root, 0o755);
  const permission = run(env);
  assert.equal(permission.status, 1, permission.stderr);
  assert.match(permission.stderr, /Check the private connection binding/);
  assert.ok(!existsSync(calls));
});

test('wake reconciliation honors an off preference and rejects unsupported local modes', async (t) => {
  const { root, provider, env } = fixture(t);
  /** @type {Parameters<typeof reconcile>[0]} */
  const connection = {
    directory: root, profile: 'sample', namespace: 'fixture', kind: 'agent', endpoint: 'reader',
    allowed: ['notify'], binary: env.AGENT_BUS_BIN, provider, since: 0,
  };
  const checkpoint = join(root, 'checkpoint.json');
  const preferences = join(root, 'preferences.json');
  const item = {
    id: 'notice', timestamp: new Date().toISOString(), mentions: ['reader'], responders: ['reader'],
  };
  /** @type {Parameters<typeof reconcile>[1]} */
  const ports = {
    inbox: async (op) => op === 'status'
      ? { connected: true, endpoint: 'reader', actorKind: 'agent' }
      : { messages: [item], nextCursor: 'next' },
    host: async () => assert.fail('the fixture must not issue a wake'),
  };
  writeFileSync(preferences, '{"mentions":"off","requests":"off"}', { mode: 0o600 });
  await reconcile(connection, ports);
  assert.deepEqual(JSON.parse(readFileSync(checkpoint, 'utf8')), { cursor: 'next', receipts: [] });
  writeFileSync(preferences, '{"mentions":"notify","requests":"resume"}');
  await assert.rejects(reconcile(connection, ports), /Local mode not authorized/);
  writeFileSync(preferences, '{"mentions":"launch","requests":"off"}');
  await assert.rejects(reconcile(connection, ports), /Invalid preferences/);
  assert.deepEqual(JSON.parse(readFileSync(checkpoint, 'utf8')), { cursor: 'next', receipts: [] });
});

test('wake reconciliation keeps its cursor on pending receipt and never repeats a known decline', async (t) => {
  const { root, provider, env } = fixture(t);
  /** @type {Parameters<typeof reconcile>[0]} */
  const connection = {
    directory: root, profile: 'sample', namespace: 'fixture', kind: 'agent', endpoint: 'reader',
    allowed: ['notify'], binary: env.AGENT_BUS_BIN, provider, since: Date.parse('2001-01-01T00:00:00Z'),
  };
  const checkpoint = join(root, 'checkpoint.json');
  const live = { id: 'current', timestamp: new Date().toISOString(), mentions: ['reader'] };
  const expired = { ...live, id: 'expired', deadline: '2000-01-01T00:00:00Z' };
  const actions = [];
  /** @type {Parameters<typeof reconcile>[1]} */
  const ports = {
    inbox: async (op) => op === 'status'
      ? { connected: true, endpoint: 'reader', actorKind: 'agent' }
      : { messages: [expired, live], nextCursor: 'done' },
    host: async (op, params) => {
      actions.push(op);
      if (op === 'capabilities') return { modes: ['notify'] };
      if (op === 'wake') return { state: 'pending', requestId: params.requestId };
      return { state: 'declined', requestId: params.requestId };
    },
  };
  await assert.rejects(reconcile(connection, ports), /Reconciliation pending/);
  const pending = JSON.parse(readFileSync(checkpoint, 'utf8'));
  assert.equal(pending.cursor, '');
  assert.equal(pending.receipts.length, 1);
  assert.equal(pending.receipts[0].state, 'pending');
  await reconcile(connection, ports);
  await reconcile(connection, ports);
  const resolved = JSON.parse(readFileSync(checkpoint, 'utf8'));
  assert.equal(resolved.cursor, 'done');
  assert.equal(resolved.receipts[0].state, 'declined');
  assert.deepEqual(actions, ['capabilities', 'wake', 'status']);
});

test('a mismatched wire response reports offline and never contacts the notification provider', async (t) => {
  const { root, env, args, directory, calls } = fixture(t, true);
  const heartbeat = join(directory, 'heartbeat.json');
  const child = spawn(process.execPath, [cli, ...args], { cwd: root, env, stdio: 'ignore' });
  const closed = once(child, 'close');
  try {
    await awaitStatus(heartbeat, text => JSON.parse(text).online === false);
    assert.ok(!existsSync(calls));
    assert.ok(!existsSync(join(directory, 'checkpoint.json')));
  } finally {
    if (child.exitCode === null && child.signalCode === null) child.kill('SIGTERM');
    assert.deepEqual(await closed, [0, null]);
  }
});

test('wake reconciliation keeps the cursor when the host withdraws the authorized capability', async (t) => {
  const { root, env, provider } = fixture(t);
  /** @type {Parameters<typeof reconcile>[0]} */
  const connection = {
    directory: root, profile: 'sample', namespace: 'fixture', kind: 'agent', endpoint: 'reader',
    allowed: ['notify'], binary: env.AGENT_BUS_BIN, provider, since: 0,
  };
  const item = { id: 'current', timestamp: new Date().toISOString(), mentions: ['reader'] };
  const calls = [];
  /** @type {Parameters<typeof reconcile>[1]} */
  const ports = {
    inbox: async (op) => op === 'status'
      ? { connected: true, endpoint: 'reader', actorKind: 'agent' }
      : { messages: [item], nextCursor: 'advanced' },
    host: async (op) => {
      calls.push(op);
      if (op !== 'capabilities') assert.fail('wake must require a current capability');
      return { modes: [] };
    },
  };
  await assert.rejects(reconcile(connection, ports), /Reconciliation pending/);
  const stored = JSON.parse(readFileSync(join(root, 'checkpoint.json'), 'utf8'));
  assert.equal(stored.cursor, '');
  assert.equal(stored.receipts[0].state, 'queued');
  assert.deepEqual(calls, ['capabilities']);
});
