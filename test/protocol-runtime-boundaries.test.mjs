import assert from 'node:assert/strict';
import { createHmac, randomBytes } from 'node:crypto';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { builtinProtocol } from '../lib/protocol-bundle.mjs';
import { initProtocolKeys } from '../lib/protocol-keys.mjs';
import { protocolRuntime } from '../lib/protocol-runtime.mjs';

/** @param {() => boolean | Promise<boolean>} ready @returns {Promise<void>} */
async function until(ready) {
  for (let attempt = 0; attempt < 100; attempt += 1) {
    if (await ready()) return;
    await delay(20);
  }
  assert.fail('Protocol watcher did not reach the expected state');
}

test('protocol runtime delivers supported revisions and reports unsupported watch and reload', async t => {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-protocol-runtime-'));
  const config = { root, protocol: { publishers: ['admin'] }, markers: ['PROGRESS'] };
  const proofKey = randomBytes(32);
  /** @param {object} data @returns {string} */
  const sign = data => createHmac('sha256', proofKey).update(JSON.stringify(data)).digest('hex');
  const identity = {
    agent: 'operator',
    address: 'fixture-session',
    writable: true,
    signProtocolReceipt: sign,
    /** @param {object} data @param {string} proof @returns {boolean} */
    verifyProtocolReceipt: (data, proof) => sign(data) === proof,
  };
  initProtocolKeys({ config });
  /** @type {Array<{code: string, revision: string, sequence: number, message: string}>} */
  const events = [];
  const runtime = await protocolRuntime({
    config,
    identity,
    events: {
      /** @param {{type: string, data: {code: string, revision: string, sequence: number, message: string}}} event */
      emit(event) {
        if (event.type === 'protocol.reload_failed') events.push(event.data);
      },
    },
    scrubber: {
      /** @param {{code: string, revision: string, message: string}} data */
      redactDeep(data) { return { ...data, message: 'redacted fixture diagnostic' }; },
    },
  });
  t.after(async () => {
    await runtime.close();
    rmSync(root, { recursive: true, force: true });
  });

  const head = await runtime.registry.current();
  const draft = { marker: 'PROGRESS', subject: 'fixture progress' };
  await assert.rejects(runtime.admit(draft), { code: 'protocol_stale' });
  await assert.rejects(runtime.prepare({ ...draft, marker: 'OTHER' }), { code: 'invalid_envelope' });
  const supported = await runtime.registry.publish({ ...builtinProtocol, instructions: 'Read fixture directions.' },
    { expectedRevision: head.revision, actor: 'admin' });
  await assert.rejects(runtime.readyForWork(), { code: 'protocol_context_required' });
  /** @type {string[]} */
  const received = [];
  /** @type {Error[]} */
  const errors = [];
  const watcher = await runtime.watch(snapshot => { received.push(snapshot.revision); }, {
    deliver: true,
    pollMs: 30,
    onError: error => errors.push(error),
  });
  try {
    await until(async () => (await runtime.registry.receipts()).some(
      receipt => receipt.revision === supported.revision && receipt.status === 'delivered'));
    assert.deepEqual(received, [supported.revision]);
    assert.equal((await runtime.readyForWork()).revision, supported.revision);
    const prepared = await runtime.prepare(draft);
    const reply = await runtime.prepare({ ...draft, subject: 'reply' }, { original: prepared });
    assert.deepEqual(reply.protocol, prepared.protocol);

    const unsupported = await runtime.registry.publish({
      ...builtinProtocol, capabilities: [...builtinProtocol.capabilities, 'future-fixture-capability'],
    }, { expectedRevision: supported.revision, actor: 'admin' });
    await until(() => errors.length > 0);
    assert.deepEqual(received, [supported.revision]);
    assert.match(errors[0]?.message ?? '', /lacks future-fixture-capability/);
    assert.deepEqual(events[0], {
      code: 'unsupported_protocol',
      revision: unsupported.revision,
      sequence: unsupported.sequence,
      message: 'redacted fixture diagnostic',
    });
    await assert.rejects(runtime.reload(), { code: 'unsupported_protocol' });
    assert(events.length >= 2);
    assert((await runtime.registry.receipts()).some(
      receipt => receipt.revision === unsupported.revision && receipt.status === 'unsupported'));
  } finally {
    await watcher.close();
  }
});
