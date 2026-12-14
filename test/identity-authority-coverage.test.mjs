import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import {
  ensureIdentity, importIdentityBinding, listIdentitySessions, normalizeMetadata,
  openIdentityVerifier, parseMetadataList, publicIdentity,
} from '../lib/identity.mjs';

function fixture(t, policy = 'separate') {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-authority-'));
  t.after(() => fs.rmSync(base, { recursive: true, force: true }));
  const directory = path.join(base, 'directory');
  fs.mkdirSync(directory);
  const config = (device, agent = 'owner') => ({
    ...structuredClone(DEFAULTS),
    agent,
    root: path.join(base, device),
    identity: { directory, collision_policy: policy },
  });
  const env = { HOME: base, AGENT_BUS_CONNECTION_ID: 'fixture-connection' };
  const opts = (config, session, fields = {}) => ({
    config, env, cwd: base, session, host: 'codex', ...fields,
  });
  return { base, config, env, opts };
}

test('persistent authority validates a shared operation and expires its binding', async (t) => {
  const f = fixture(t, 'shared');
  const first = f.config('first');
  const second = f.config('second');
  const anchor = await ensureIdentity(f.opts(first, 'anchor', { title: 'Anchor' }));
  const other = await ensureIdentity(f.opts(second, 'peer', { title: 'Peer' }));
  for (const config of [first, second]) {
    config.registry = { roles: {}, agents: { owner: { identity_devices: [anchor.device, other.device] } } };
  }
  const joined = await ensureIdentity(f.opts(second, 'peer', { join: anchor.address }));
  const verifier = await openIdentityVerifier({ config: first, env: f.env });
  t.after(() => verifier.close());
  const data = { nonce: 'fixture', payload: { address: joined.mailbox } };
  const proof = joined.signBusOperation('owner', 'history', data);
  const operation = { actor: 'owner', endpoint: joined.mailbox, action: 'history', data, proof };
  assert.equal(verifier.principalForEndpoint(joined.mailbox), null);
  assert.equal(await verifier.verifyOperation(operation), true);
  assert.equal(await verifier.verifyOperation(operation), true);
  assert.equal(verifier.principalForEndpoint(joined.mailbox), 'owner');
  assert.equal(verifier.principalForEndpoint('missing'), null);
  assert.equal(await verifier.verifyOperation({ ...operation, proof: null }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, proof: { ...proof, id: 1 } }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, proof: { ...proof, id: 'unknown' } }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, proof: { ...proof, id: 'a'.repeat(64) } }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, actor: 'invalid actor' }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, endpoint: 'invalid endpoint' }), false);
  assert.equal(await verifier.verifyOperation({ ...operation, time: proof.at + 24 * 60 * 60_000 }), false);
  assert.throws(() => joined.signBusOperation('unrelated', 'history', data), { code: 'lease_held' });
  assert.throws(() => joined.signProtocolReceipt({ session: joined.address, agent: 'unrelated' }), { code: 'identity_binding' });
  assert.equal(joined.verifyProtocolReceipt({ session: 'unrelated', agent: 'owner' }, { id: proof.id, sig: proof.sig }), false);
});

test('binding import validates privacy and principal before explicit replacement', async (t) => {
  const f = fixture(t);
  const src = f.config('source');
  const dst = f.config('destination');
  const source = await ensureIdentity(f.opts(src, 'source'));
  const destination = f.opts(dst, 'target', { connection: 'destination-client' });
  const original = await ensureIdentity(destination);
  const file = path.join(f.base, 'session-binding');
  assert.throws(() => source.exportBinding('relative'), { code: 'identity_binding' });
  source.exportBinding(file);
  assert.throws(() => source.exportBinding(file), { code: 'identity_binding' });
  assert.throws(() => importIdentityBinding(destination, 'relative'), { code: 'identity_binding' });
  assert.throws(() => importIdentityBinding(destination, path.join(f.base, 'missing')), { code: 'identity_binding' });
  fs.chmodSync(file, 0o644);
  assert.throws(() => importIdentityBinding(destination, file), { code: 'identity_binding' });
  fs.chmodSync(file, 0o600);
  assert.throws(() => importIdentityBinding(destination, file), { code: 'identity_binding' });
  assert.throws(() => importIdentityBinding({ ...destination, principal: 'unrelated' }, file, true), { code: 'identity_binding' });
  const malformed = path.join(f.base, 'malformed');
  fs.writeFileSync(malformed, '{', { mode: 0o600 });
  assert.throws(() => importIdentityBinding(destination, malformed, true), { code: 'identity_binding' });
  assert.equal((await ensureIdentity(destination)).address, original.address);
  const events = [];
  importIdentityBinding({ ...destination, events: { emit: (event) => events.push(event) } }, file, true);
  const imported = await ensureIdentity(destination);
  assert.equal(imported.address, source.address);
  assert.equal(imported.writable, false);
  assert.equal(events.length, 1);
  assert.equal(events[0].type, 'identity.binding_imported');
  assert.equal(events[0].data.replaced, true);
  assert.doesNotMatch(JSON.stringify(events), /endorsement|"priv"/);
});

test('advisory metadata and inactive directories are safe to query', async (t) => {
  const f = fixture(t);
  const config = f.config('queries', null);
  const noDirectory = { ...config, identity: {} };
  assert.deepEqual(await listIdentitySessions({ config: noDirectory, env: f.env }), []);
  assert.equal(fs.existsSync(noDirectory.root), false);
  assert.deepEqual(await listIdentitySessions({ config: { ...config, registry: { agents: { owner: {} } } }, env: f.env }), []);
  await assert.rejects(listIdentitySessions({ config, principal: 'not an id' }), { code: 'bad_config' });
  await assert.rejects(ensureIdentity(f.opts(config, 'bad', { principal: 'not an id' })), { code: 'bad_config' });
  await assert.rejects(ensureIdentity(f.opts(config, 'bad', { metadata: {}, clearMeta: true })), { code: 'bad_metadata' });
  await assert.rejects(ensureIdentity(f.opts(config, 'bad', { rename: '!' })), { code: 'invalid_name' });
  assert.deepEqual(publicIdentity({}).metadata, {});
  assert.equal(parseMetadataList(undefined), undefined);
  assert.deepEqual(parseMetadataList('channel=review'), { channel: 'review' });
  for (const v of [false, 'invalid', '=value', 'UPPER=value', 'name=two words']) {
    assert.throws(() => parseMetadataList(v), { code: 'bad_metadata' });
  }
  assert.throws(() => normalizeMetadata(['invalid']), { code: 'bad_metadata' });
  assert.throws(() => normalizeMetadata({ key: 1 }), { code: 'bad_metadata' });
});
