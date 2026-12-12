import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { test } from 'node:test';
import { validateExtensionsConfig } from '../lib/extension-config.mjs';
import { ExtensionHost } from '../lib/extensions/host.mjs';
import { createExtension } from '../lib/extensions/index.mjs';
import { SubprocessExtension } from '../lib/extensions/subprocess.mjs';

const tap = { type: 'subprocess', mode: 'tap', command: process.execPath, projection: 'metrics' };
const worker = `
  import fs from 'node:fs';
  import { createInterface } from 'node:readline';
  const capabilities = { tap: true, rooms: true, replicate: false, ingest: false, ui_enhance: false };
  for await (const line of createInterface({ input: process.stdin })) {
    fs.appendFileSync(process.argv[2], line + '\\n');
    const { id, method } = JSON.parse(line);
    if (id === Number(process.argv[4])) {
      console.log(JSON.stringify({ jsonrpc: '2.0', id, error: { message: 'test failure', data: { code: 'failed_delivery' } } }));
      continue;
    }
    if (method === 'initialize' && process.argv[3] !== 'default') {
      console.log(JSON.stringify({ jsonrpc: '2.0', method: 'inbound', params: { envelope: { id: 'invalid' } } }));
    }
    const result = method === 'initialize'
      ? { protocol_version: 1, capabilities, poll_inbound: true, batch: process.argv[3] === 'batch' }
      : { ok: true };
    console.log(JSON.stringify({ jsonrpc: '2.0', id, result }));
    if (method === 'shutdown') break;
  }
`;

test('metrics projection requires a subprocess tap in config, factory and constructor', () => {
  for (const patch of [
    { projection: null }, { projection: '' }, { projection: false }, { projection: 'other' },
    { projection: {} }, { mode: undefined }, { mode: 'replicate' }, { mode: 'bridge' },
  ]) {
    const cfg = { ...tap, ...patch };
    assert.throws(() => validateExtensionsConfig({ extensions: { metrics: cfg } }), { code: 'bad_config' });
    assert.throws(() => createExtension('metrics', cfg), { code: 'bad_config' });
    assert.throws(() => new SubprocessExtension(cfg), { code: 'bad_config' });
  }
  const cfg = { type: 'wiretap', mode: 'tap', projection: 'metrics' };
  assert.throws(() => validateExtensionsConfig({ extensions: { metrics: cfg } }), { code: 'bad_config' });
  assert.throws(() => createExtension('metrics', cfg), { code: 'bad_config' });
});

async function startTap(t, mode, failId = 0) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'tap-'));
  let ext;
  t.after(async () => {
    try {
      await ext?.stop();
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
  const script = path.join(dir, 'worker.mjs');
  const capture = path.join(dir, 'frames.jsonl');
  fs.writeFileSync(script, worker);
  const cfg = { ...tap, args: [script, capture, mode, String(failId)], config: { label: 'private' } };
  if (mode === 'default') delete cfg.projection;
  const config = { extensions: { traffic: cfg } };
  validateExtensionsConfig(config);
  const host = new ExtensionHost({ config });
  assert.equal((await host.status()).extensions.traffic.projection, cfg.projection);
  ext = createExtension('traffic', cfg);
  const pushed = [];
  await ext.start({ emitInbound: async (item) => { pushed.push(item); } });
  if (mode !== 'default') {
    assert.deepEqual(pushed, []);
    assert.deepEqual(await ext.pollInbound(), []);
  }
  const frames = () => fs.readFileSync(capture, 'utf8').trim().split('\n').map((line) => JSON.parse(line));
  const [init] = frames();
  assert.equal(init.method, 'initialize');
  assert.deepEqual(init.params.config, { label: 'private' });
  assert.equal(init.params.projection, cfg.projection);
  return { ext, frames };
}

for (const mode of ['batch', 'sequential', 'default']) {
  test(`subprocess wire fields for ${mode} event delivery`, async (t) => {
    const { ext, frames } = await startTap(t, mode);
    const request = {
      id: 'a', needs: 'answer', marker: 'QUESTION', ts: '2026-12-12T12:20:29Z', reply_to: null,
    };
    const first = {
      kind: 'post', ts: '2026-12-12T12:20:30Z', seq: 1, cursor: 'private', targets: ['private'],
      origin: { private: true }, source: 'private',
      envelope: {
        ...request, room: 'private', from: 'private', to: 'private', thread: 'private',
        subject: 'private', body: 'private', refs: ['private'], via: ['private'],
      },
    };
    await ext.onEvent(first);
    const [, single] = frames();
    assert.equal(single.method, 'event');
    if (mode === 'default') {
      assert.deepEqual(single.params, { event: first });
      return;
    }
    assert.deepEqual(single.params, {
      event: { kind: 'post', ts: first.ts, seq: 1, envelope: { ...request, is_room: true } },
    });
    const reply = { id: 'b', reply_to: 'a', marker: 'ANSWER', needs: 'none', ts: '2026-12-12T12:20:34Z' };
    await ext.onBatch([
      first,
      { kind: 'post', envelope: { via: ['traffic'] } },
      { kind: 'post', envelope: { ...reply, room: null, from: 'private', to: 'private' } },
      { kind: 'create', room: { name: 'private' }, envelope: first.envelope },
      { kind: 'runtime', id: 'private', actor: 'private', data: { private: true } },
      { kind: 'runtime', id: 'private', actor: 'private', data: { private: true } },
      { kind: 'post', ts: { private: true }, envelope: { ...reply, id: 'c', reply_to: { private: true } } },
    ]);
    const events = [
      { kind: 'post', envelope: { ...reply, is_room: false } },
      { kind: 'create' }, { kind: 'runtime' },
      { kind: 'post', envelope: { ...reply, id: 'c', reply_to: null, is_room: false } },
    ];
    const sent = frames().slice(2).map(({ method, params }) => ({ method, params }));
    assert.deepEqual(sent, mode === 'batch'
      ? [{ method: 'eventBatch', params: { events } }]
      : events.map((event) => ({ method: 'event', params: { event } })));
  });
}

for (const mode of ['batch', 'sequential']) {
  test(`deduplication commits successful events only after ${mode} failure`, async (t) => {
    const { ext, frames } = await startTap(t, mode, mode === 'batch' ? 2 : 3);
    const events = ['a', 'a', 'b', 'c', 'b'].map((id) => ({ kind: 'post', envelope: { id } }));
    await assert.rejects(ext.onBatch(events), { code: 'failed_delivery' });
    await ext.onBatch(events);
    await ext.onEvent(events[0]);
    const sent = frames().slice(1).map(({ params }) =>
      (params.events ?? [params.event]).map((event) => event.envelope.id));
    assert.deepEqual(sent, mode === 'batch'
      ? [['a', 'b', 'c'], ['a', 'b', 'c']]
      : [['a'], ['b'], ['b'], ['c']]);
  });
}
