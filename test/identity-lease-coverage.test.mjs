import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import { createEnvelope } from '../lib/envelope.mjs';
import { identityDirectory } from '../lib/identity-directory.mjs';
import { ensureIdentity, verifyBusOperation } from '../lib/identity.mjs';

function fixture(t, policy) {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-lease-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, 'directory');
  fs.mkdirSync(directory);
  const events = [];
  const opts = {
    cwd: root, host: 'codex', session: 'review',
    config: {
      ...structuredClone(DEFAULTS), root, agent: 'owner',
      identity: { directory, collision_policy: policy },
    },
    env: { HOME: root, AGENT_BUS_CONNECTION_ID: 'first' },
    events: { emit: (event) => events.push(event) },
  };
  return { opts, events };
}

test('lease contenders observe registration but cannot rename or refresh it without takeover', async (t) => {
  const { opts, events } = fixture(t, 'separate');
  const first = await ensureIdentity({ ...opts, title: 'First', metadata: { team: 'review' } });
  const contender = { ...opts, connection: 'other' };
  const standby = await ensureIdentity(contender);
  assert.equal(standby.address, first.address);
  assert.equal(standby.writable, false);
  await assert.rejects(ensureIdentity({ ...contender, rename: 'Replacement' }), { code: 'lease_held' });
  assert.throws(() => standby.signBusOperation('owner', 'history', {}), { code: 'lease_held' });
  const changed = await ensureIdentity({ ...contender, rename: 'Replacement', takeover: true, clearMeta: true });
  assert.equal(changed.address, first.address);
  assert.equal(changed.alias, 'replacement');
  assert.deepEqual(changed.metadata, {});
  assert.equal(changed.writable, true);
  assert.ok(events.some((event) => event.type === 'identity.takeover' && event.data.lease_was_active));
  assert.ok(events.some((event) => event.type === 'identity.renamed' && event.data.old_alias === 'first'));
  assert.ok(events.some((event) => event.type === 'identity.metadata_updated' && event.data.cleared));
  await assert.rejects(first.refresh({ write: true }), { code: 'lease_held' });

  const proof = changed.signBusOperation('owner', 'history', {});
  const dir = identityDirectory(opts.config, opts.env);
  await dir.remove('sessions.' + proof.id);
  await assert.rejects(changed.refresh(), { code: 'identity_binding' });
  await assert.rejects(changed.refresh({ write: true }), { code: 'identity_binding' });
  const operation = { config: opts.config, env: opts.env, endpoint: changed.mailbox, actor: 'owner', action: 'history', data: {} };
  assert.equal(await verifyBusOperation(operation), false);
  assert.equal(await verifyBusOperation({ ...operation, proof }), false);
});

test('claim helpers respect mailbox policy and reject missing or changed witnesses', async (t) => {
  const separate = fixture(t, 'separate');
  const local = await ensureIdentity(separate.opts);
  const messages = [{ envelope: { id: 'local-message' } }];
  assert.equal(await local.withAckClaims(messages, (batch, signal) => {
    assert.deepEqual(batch, messages);
    assert.equal(signal.aborted, false);
    return 'processed';
  }), 'processed');
  assert.deepEqual(await local.ackEnvelopeFields('local-message'), {});
  const untouched = Object.freeze({ id: 'local-ack' });
  assert.equal(await local.bindAckProof('local-message', untouched), untouched);

  const shared = fixture(t, 'shared');
  const pooled = await ensureIdentity(shared.opts);
  await assert.rejects(pooled.ackEnvelopeFields('unclaimed'), { code: 'claim_required' });
  await assert.rejects(pooled.bindAckProof('unclaimed', { id: 'fake-ack' }), { code: 'claim_required' });
  await assert.rejects(pooled.withAckClaims([{ envelope: { id: 'invalid id' } }], () => {
    assert.fail('invalid message reached the worker');
  }), { code: 'bad_id' });
  await pooled.withAckClaims(messages, async (chosen) => {
    assert.equal(chosen.length, 1);
    const fields = await pooled.ackEnvelopeFields('local-message');
    assert.ok(fields.id);
    const signed = pooled.signEnvelope(createEnvelope({
      ...fields, from: pooled.mailbox, to: 'recipient', marker: 'ACK', subject: 'Fixture',
      body: 'Acknowledged', reply_to: 'local-message',
    }));
    const saved = await pooled.bindAckProof('local-message', signed);
    assert.deepEqual(saved.session_auth, signed.session_auth);
    await assert.rejects(pooled.bindAckProof('local-message', { ...signed, body: 'Changed' }), { code: 'claim_conflict' });
    await assert.rejects(pooled.bindAckProof('local-message', { ...signed, id: 'different' }), { code: 'claim_required' });
  });
});
