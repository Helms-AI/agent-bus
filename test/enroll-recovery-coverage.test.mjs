import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { Enroller } from '../lib/enroll.mjs';
import { forgetSecrets } from '../lib/secrets.mjs';
import { cleanup, world } from './helpers/enroll-world.mjs';

test.afterEach(() => {
  cleanup();
  forgetSecrets();
});

function approveFixture() {
  const w = world();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  return w;
}

test('enrollment can recover after publishing configuration without rewriting credentials', async () => {
  const w = approveFixture();
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const { blob } = await w.A.enr.approve(request.words, { request: request.blob, blob: true });
  const complete = requester.enr._complete.bind(requester.enr);
  requester.enr._complete = () => { throw new Error('fixture interruption before completion'); };
  await assert.rejects(requester.enr.accept({ blob }), /fixture interruption/);
  assert.ok(fs.existsSync(requester.configPath));
  const journal = path.join(w.dirR, 'state', 'enroll', 'transactions', 'agent-n.json');
  assert.equal(JSON.parse(fs.readFileSync(journal, 'utf8')).result.agent, 'agent-n');
  requester.enr._complete = complete;
  requester.store.set = () => { assert.fail('already installed credentials were written again'); };
  const recovered = await requester.enr.accept({ blob });
  assert.equal(recovered.agent, 'agent-n');
  assert.equal(fs.existsSync(journal), false);
  assert.equal(requester.enr.status().pending, null);
  await assert.rejects(requester.enr.accept({ blob }), { code: 'grant_replayed' });
});

test('explicit request replacement discards an incomplete transaction journal', async () => {
  const w = approveFixture();
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const { blob } = await w.A.enr.approve(request.words, { request: request.blob, blob: true });
  const store = requester.store.set.bind(requester.store);
  requester.store.set = (key, value) => {
    if (key.startsWith('vault/')) throw new Error('fixture store unavailable');
    return store(key, value);
  };
  await assert.rejects(requester.enr.accept({ blob }), /fixture store unavailable/);
  const journal = path.join(w.dirR, 'state', 'enroll', 'transactions', 'agent-n.json');
  assert.equal(fs.existsSync(journal), true);
  await assert.rejects(requester.enr.request({ to: 'coord', post: false }), { code: 'enrollment_in_progress' });
  const replacement = await requester.enr.request({ to: 'coord', post: false, replace: true });
  assert.equal(replacement.replaced.forced, true);
  assert.notEqual(replacement.request_id, request.request_id);
  assert.equal(fs.existsSync(journal), false);
  await assert.rejects(requester.enr.accept({ blob }), { code: 'grant_wrong_recipient' });
});

test('constructor key pins reject excessive clock skew before installing a legitimate grant', async () => {
  const w = approveFixture();
  const requester = w.R();
  delete requester.router.config.enroll.approver_keys;
  const enroller = new Enroller({
    router: requester.router, store: requester.store, now: w.now,
    registryPath: requester.registryPath, userConfigPath: requester.configPath,
    adapterFactory: requester.enr.adapterFactory,
    approverKeys: { coord: ['invalid', w.A.signingKey, w.A.signingKey] },
  });
  const request = await enroller.request({ to: 'coord', adapters: ['vault'], post: false });
  const original = w.clock.t;
  w.clock.t += 6 * 60_000;
  const { blob } = await w.A.enr.approve(request.words, { request: request.blob, blob: true });
  w.clock.t = original;
  await assert.rejects(enroller.accept({ blob, approverKey: w.A.signingKey }), { code: 'grant_malformed' });
  assert.equal(fs.existsSync(requester.configPath), false);
  w.clock.t += 6 * 60_000;
  assert.equal((await enroller.accept({ blob })).agent, 'agent-n');
});
