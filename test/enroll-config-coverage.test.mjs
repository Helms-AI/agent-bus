import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import { Enroller } from '../lib/enroll.mjs';
import { FakeAdapter } from '../lib/adapters/fake.mjs';
import { forgetSecrets } from '../lib/secrets.mjs';
import { cleanup, WHO, world } from './helpers/enroll-world.mjs';

test.afterEach(() => {
  cleanup();
  forgetSecrets();
});

test('standing approval applies rule adapters when a requester has no configured routes', async () => {
  const w = world({ rules: [{ agent: 'agent-*', identity: WHO, adapters: ['vault'] }] });
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', post: false });
  const original = w.A.router.adapters.get('vault');
  original.mint = async ({ agent }) => ({ credentials: { ROLE_KEY: agent } });
  const allowed = await w.A.enr.autoApprove({ request: request.blob, identity: WHO });
  assert.deepEqual(Object.keys(allowed.adapters), ['vault']);
  assert.equal(allowed.auto.used_today, 1);
  const config = { routes: null, adapters: { vault: { fixture: 'keep' } } };
  fs.writeFileSync(requester.configPath, JSON.stringify(config), { mode: 0o600 });
  const accepted = await requester.enr.accept({ blob: allowed.blob });
  assert.deepEqual(accepted.adapters, ['vault']);
  const saved = JSON.parse(fs.readFileSync(requester.configPath, 'utf8'));
  assert.deepEqual(saved.routes, ['local', 'vault']);
  assert.equal(saved.adapters.vault.fixture, 'keep');
  assert.equal(requester.store.get('vault/ROLE_KEY') === 'agent-n', true);
});

test('revoke reports manual configuration separately from issued credentials', async () => {
  const w = world({ extraAgents: { 'manual-worker': { may_send: ['ACK'] } } });
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  w.A.router.adapters = new Map([['vault', w.A.router.adapters.get('vault')]]);
  await assert.rejects(w.A.enr.revoke(), { code: 'bad_agent' });
  assert.throws(() => w.A.enr.autoRelease(), { code: 'bad_agent' });
  const revoked = await w.A.enr.revoke('manual-worker');
  assert.deepEqual(Object.keys(revoked.adapters), ['vault']);
  assert.deepEqual(revoked.adapters.vault.rotate, []);
  assert.ok(revoked.notes.some((note) => note.includes('another config file')));
  assert.equal(w.A.router.agents['manual-worker'], undefined);
  assert.deepEqual(w.A.enr.status().enrolled, []);
});

test('default approval options tolerate a minimal adapter and refuse no adapter', async () => {
  const w = world();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  const requester = w.R();
  const request = await requester.enr.request({ to: 'coord', post: false });
  const options = { request: request.blob, blob: true };
  w.A.router.adapters = new Map();
  await assert.rejects(w.A.enr.approve(request.words, options), { code: 'no_adapters' });
  const adapter = new FakeAdapter({ agent: 'coord', hub: w.hub });
  adapter.issue = async () => null;
  w.A.router.adapters.set('fake', adapter);
  w.A.router.config.enroll = {};
  delete w.A.router.config.adapters.fake;
  const result = await w.A.enr.approve(request.hash.slice(0, 12), options);
  assert.deepEqual(Object.keys(result.adapters), ['fake']);
  assert.deepEqual(w.A.router.agents['agent-n'].may_send, ['ACK']);

  const noConfig = new Enroller({ router: requester.router, store: requester.store });
  assert.throws(() => noConfig._writeUserConfig('agent-n', {}), { code: 'no_config_path' });
  const statusRouter = { self: null, state: requester.router.state, config: { registry: { approvers: [] } } };
  assert.equal(new Enroller({ router: statusRouter, store: requester.store }).status().pending, null);
});
