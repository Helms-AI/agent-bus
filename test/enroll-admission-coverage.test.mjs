import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import { Enroller } from '../lib/enroll.mjs';
import { decodeRequest } from '../lib/enroll-blob.mjs';
import { forgetSecrets } from '../lib/secrets.mjs';
import { cleanup, world } from './helpers/enroll-world.mjs';

test.afterEach(() => {
  cleanup();
  forgetSecrets();
});

test('request review excludes expired and rejected inbox rows and deduplicates by key', async () => {
  const w = world();
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', post: false });
  const current = decodeRequest(request.blob);
  const publicBody = { v: 1, agent: current.agent, public_key: current.public_key, fingerprint: current.fingerprint };
  const packet = (id, fields = {}, handled = false) => ({
    handled,
    envelope: {
      id, marker: 'ENROLL-REQUEST', from: current.agent, ttl: null,
      ts: current.at, body: JSON.stringify(publicBody), ...fields,
    },
  });
  w.A.router.receive = async (opts) => {
    assert.deepEqual(opts, { includeHandled: true });
    return {
      messages: [
        packet('notification', { marker: 'PROGRESS' }),
        packet('pack-old', { ts: new Date(w.clock.t - 1000).toISOString() }),
        packet('wrong-address', {}, true),
        packet('expired', { ttl: 1, ts: new Date(w.clock.t - 5000).toISOString() }),
        packet('malformed', { body: '{' }),
        packet('wrong-sender', { from: 'other' }),
        packet('wrong-version', { body: JSON.stringify({ ...publicBody, v: 0 }) }),
        packet('wrong-fingerprint', { body: JSON.stringify({ ...publicBody, fingerprint: 'unrelated' }) }),
        packet('pack-new'),
      ],
    };
  };
  w.A.router.state.handledHow = async (self, id) => {
    assert.equal(self, 'coord');
    assert.equal(id, 'wrong-address');
    return 'rejected:unroutable';
  };
  const [item, ...remainder] = await w.A.enr.requests();
  assert.deepEqual(remainder, []);
  assert.equal(item.id, 'pack-new');
  assert.equal(item.words, request.words);
  assert.equal(item.granted, false);
  assert.deepEqual(item.adapters, []);
});

test('adapter issuance failures stay outside durable enrollment state', async () => {
  const w = world();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const adapter = w.A.router.adapters.get('vault');
  const originalMint = adapter.mint;
  for (const [result, code] of [
    [null, 'credential_missing'],
    [{ credentials: { ROLE_KEY: false } }, 'bad_adapter'],
    [{ credentials: { ROLE_KEY: '' } }, 'bad_adapter'],
    [{ credentials: { ROLE_KEY: 'x'.repeat(8200) } }, 'bad_adapter'],
  ]) {
    adapter.mint = async () => result;
    await assert.rejects(w.A.enr.approve(request.words, { request: request.blob, blob: true }), { code });
    assert.equal(w.A.router.agents['agent-n'], undefined);
    assert.equal(fs.existsSync(w.A.registryPath), false);
    assert.deepEqual(w.A.enr.status().enrolled, []);
  }
  adapter.mint = originalMint;
  const withoutRegistry = new Enroller({
    router: w.A.router, store: w.A.store, now: w.now, env: w.approverEnv,
  });
  await assert.rejects(withoutRegistry.approve(request.words, { request: request.blob, blob: true }), { code: 'no_registry_file' });
});

test('an offline grant requires the current pending request and its retained key', async () => {
  const w = world();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  const requester = w.R();
  const clean = w.R('agent-other', w.dirA);
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false, approverKey: w.A.signingKey });
  const { blob } = await w.A.enr.approve(request.words, { request: request.blob, blob: true });
  await assert.rejects(clean.enr.accept({ blob }), { code: 'no_pending_request' });
  await assert.rejects(requester.enr.accept({ blob, approverKey: 'wrong' }), { code: 'bad_key' });
  const privateKey = requester.store.get('enroll-key/agent-n');
  requester.store.delete('enroll-key/agent-n');
  await assert.rejects(requester.enr.accept({ blob }), { code: 'no_private_key' });
  assert.ok(requester.enr.status().pending);
  assert.equal(fs.existsSync(requester.configPath), false);
  requester.store.set('enroll-key/agent-n', privateKey);
  delete requester.router.config.enroll.approver_keys;
  const accepted = await requester.enr.accept({ blob });
  assert.equal(accepted.agent, 'agent-n');
  assert.equal(requester.enr.status().pending, null);
  await assert.rejects(requester.enr.accept({ blob }), { code: 'grant_replayed' });
});
