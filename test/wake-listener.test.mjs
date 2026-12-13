import assert from 'node:assert/strict';
import { test } from 'node:test';
import { mkdtempSync, readFileSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { execFileSync } from 'node:child_process';
import { reconcile } from '../plugins/agent-bus/scripts/wake-listener.mts';

function setup(t) {
  const directory = mkdtempSync(join(tmpdir(), 'wake-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const connection = {
    directory,
    profile: 'east',
    namespace: 'shared',
    kind: 'agent',
    endpoint: 'reader',
    allowed: ['notify', 'resume'],
    since: 0,
  };
  const message = {
    id: 'item',
    timestamp: new Date().toISOString(),
    mentions: ['reader'],
    responders: ['reader'],
    body: 'Private content',
  };
  const inbox = async (op, params) => {
    if (op === 'status') return { connected: true, endpoint: 'reader', actorKind: connection.kind };
    assert.equal(params.mentionedOnly, true);
    return { messages: params.cursor ? [] : [message], nextCursor: 'after' };
  };
  return { connection, message, inbox };
}

test('recover a lost acceptance by opaque ID without issuing a second wake', async (t) => {
  const { connection, inbox } = setup(t);
  const calls = [];
  const host = async (op, params) => {
    calls.push(op);
    if (op === 'capabilities') return { modes: ['resume'] };
    assert.match(params.requestId, /^[a-f0-9]{64}$/);
    if (op === 'wake') {
      assert.deepEqual(Object.keys(params).sort(), ['mode', 'requestId']);
      assert.equal(params.mode, 'resume');
      throw Error('lost reply');
    }
    return { requestId: params.requestId, state: 'accepted' };
  };
  await assert.rejects(reconcile(connection, { inbox, host }));
  await reconcile(connection, { inbox, host });
  await reconcile(connection, { inbox, host });
  assert.deepEqual(calls, ['capabilities', 'wake', 'status']);
  const text = readFileSync(join(connection.directory, 'checkpoint.json'), 'utf8');
  assert.doesNotMatch(text, /Private content/);
  assert.equal(JSON.parse(text).cursor, 'after');
});

test('passive, expired and deferred notifications never authorize wake', async (t) => {
  for (const extra of [{ timestamp: '2000-01-01T00:00:00Z', ttlSeconds: 1 }, { disposition: 'deferred' }]) {
    const { connection, inbox, message } = setup(t);
    Object.assign(message, extra);
    await reconcile(connection, { inbox, host: () => assert.fail() });
  }
  const { connection } = setup(t);
  await assert.rejects(
    reconcile(connection, {
      inbox: async () => ({ actorKind: 'operator', endpoint: 'reader', connected: true }),
      host: () => assert.fail(),
    }),
    /mismatch/,
  );
});

test('only the named responder gets the stronger mode and an operator never launches', async (t) => {
  for (const kind of ['agent', 'operator']) {
    const { connection, message, inbox } = setup(t);
    connection.kind = kind;
    if (kind === 'operator') connection.allowed = ['notify'];
    else message.responders = ['other'];
    const modes = [];
    const host = async (op, p) => {
      if (op === 'capabilities') return { modes: ['notify', 'resume', 'launch'] };
      modes.push(p.mode);
      return { requestId: p.requestId, state: 'accepted' };
    };
    await reconcile(connection, { inbox, host });
    assert.deepEqual(modes, ['notify']);
  }
});

test('exec host runs a fixed notification handler at most once and rejects content', (t) => {
  const {
    connection: { directory },
  } = setup(t);
  writeFileSync(join(directory, 'notify'), '#!/bin/sh\necho yes >> calls\n', { mode: 0o700 });
  const requestId = 'a'.repeat(64);
  const request = (op, params) =>
    JSON.parse(
      execFileSync(process.execPath, ['plugins/agent-bus/scripts/session-wakeup-host.mts', directory], {
        encoding: 'utf8',
        input: JSON.stringify({ spi: '0.2', contract: 'session-wakeup@1', id: 'test', op, params }) + '\n',
      }),
    );
  assert.deepEqual(request('capabilities', {}).result.modes, ['notify']);
  assert.equal(request('wake', { requestId, mode: 'notify', text: 'forbidden' }).ok, false);
  assert.equal(request('wake', { requestId, mode: 'launch' }).result.state, 'declined');
  for (let i = 0; i < 2; i++)
    assert.equal(request('wake', { requestId, mode: 'notify' }).result.state, 'accepted');
  assert.equal(request('status', { requestId }).result.state, 'accepted');
  assert.equal(readFileSync(join(directory, 'calls'), 'utf8'), 'yes\n');
});
