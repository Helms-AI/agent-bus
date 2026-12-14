import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import test from 'node:test';
import { Enroller } from '../lib/enroll.mjs';
import { decodeGrant } from '../lib/enroll-blob.mjs';
import { BusError } from '../lib/errors.mjs';
import { forgetSecrets } from '../lib/secrets.mjs';
import { ENV_CA } from './helpers/enroll-adapters.mjs';
import { CA, cleanup, world } from './helpers/enroll-world.mjs';

test.afterEach(() => {
  cleanup();
  forgetSecrets();
});

test('post-verification plan validation refuses malformed bundles before journaling', async () => {
  const w = world();
  const requester = w.R();
  const baseline = {
    v: 1, agent: 'agent-n', approver: 'coord', role: null,
    adapters: {
      vault: {
        type: 'vault', credentials: { ROLE_KEY: 'fixture-key' },
        config: { endpoint: 'https://vault.example.test' },
      },
    },
    registry: { agents: { 'agent-n': { may_send: ['ACK'] } } },
  };
  const header = { approver: 'coord', adapters: ['vault'], grant_id: 'fixture' };
  const tx = path.join(w.dirR, 'transaction.json');
  const grant = { blob: true, envelope: { id: 'fixture' } };
  for (const [edit, detail] of [
    [(b) => { b.v = 0; }, 'expected form'],
    [(b) => { b.adapters.fake = b.adapters.vault; }, 'adapters differ'],
    [(b) => { b.role = true; }, 'role'],
    [(b) => { b.role = 'not a role'; }, 'role'],
    [(b) => { delete b.adapters.vault.type; }, 'adapter vault'],
    [(b) => { delete b.adapters.vault.credentials; }, 'adapter vault'],
    [(b) => { b.adapters.vault.credentials = 'not an object'; }, 'adapter vault'],
    [(b) => { b.adapters.vault.config = null; }, 'adapter vault'],
    [(b) => { b.adapters.vault.credentials = {}; }, 'lacks the required'],
    [(b) => { b.adapters.vault.credentials.ROLE_KEY = false; }, 'credential ROLE_KEY'],
    [(b) => { delete b.registry; }, 'registry'],
    [(b) => { b.registry.agents['agent-n'] = null; }, 'registry'],
  ]) {
    const bundle = structuredClone(baseline);
    edit(bundle);
    await assert.rejects(requester.enr._apply(bundle, header, grant, tx, 'fixture'), (err) => (
      err.code === 'grant_malformed' && err.message.includes(detail)
    ));
    assert.equal(fs.existsSync(tx), false);
    assert.equal(fs.existsSync(requester.configPath), false);
    assert.equal(requester.store.get('vault/ROLE_KEY'), undefined);
  }
  const adapterFactory = requester.enr.adapterFactory;
  requester.enr.adapterFactory = (...args) => {
    const adapter = adapterFactory(...args);
    adapter.onEnroll = async () => ({ config: {}, steps: null });
    return adapter;
  };
  await assert.rejects(requester.enr._apply(baseline, header, grant, tx, 'fixture'), { code: 'bad_adapter' });
  assert.equal(fs.existsSync(tx), false);
});

test('bus accept reports an ACK failure after successful installation', async () => {
  const w = world();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const issued = await w.A.enr.approve(request.words, { request: request.blob, blob: true });
  const body = decodeGrant(issued.blob);
  const seen = [];
  const packets = [
    { envelope: { id: 'notice', from: 'coord', marker: 'ENROLL-GRANT', body: JSON.stringify({ v: 1, notice: 'grant_posted' }) } },
    { envelope: { id: 'malformed', from: 'coord', marker: 'ENROLL-GRANT', body: '{' } },
    { envelope: { id: 'grant', from: 'coord', marker: 'ENROLL-GRANT', body: JSON.stringify(body) } },
  ];
  requester.router.receive = async () => ({ messages: packets });
  requester.router.markHandled = async (items) => { seen.push(...items.map(({ envelope }) => envelope.id)); };
  requester.router.send = async ({ marker }) => {
    assert.equal(marker, 'ACK');
    throw new BusError('offline', 'fixture ACK failed');
  };
  const accepted = await requester.enr.accept();
  assert.deepEqual(requester.enr.lastNotice, { approver: 'coord', where: null, expires_at: null });
  assert.deepEqual(seen, ['notice', 'malformed', 'grant']);
  assert.deepEqual(accepted.adapters, ['vault']);
  assert.ok(accepted.notes.some((note) => note.includes('ACK to coord was not sent')));
  assert.ok(fs.existsSync(requester.configPath));
  assert.equal(requester.enr.status().pending, null);
});

test('credential environment preserves explicit values and exports only stored adapter credentials', async () => {
  const w = world();
  const wallet = w.A.router.adapters.get('vault');
  w.A.router.adapters = new Map([['vault', wallet]]);
  w.A.store.set('vault/CA_CERT', CA);
  w.A.store.set('unconfigured/CA_CERT', 'fixture-unused');
  const read = (env) => new Enroller({ router: w.A.router, env, store: w.A.store, now: w.now });
  const overrides = await read({ [ENV_CA]: 'already configured' }).credentialEnv();
  assert.deepEqual(overrides, {});
  const additions = await read({}).credentialEnv();
  assert.deepEqual(Object.keys(additions), [ENV_CA]);
  assert.equal(additions[ENV_CA] === CA, true);
});
