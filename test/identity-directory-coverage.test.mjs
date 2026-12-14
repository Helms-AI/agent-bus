import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import { identityDirectory } from '../lib/identity-directory.mjs';
import { ensureIdentity, listIdentitySessions, verifyBusOperation } from '../lib/identity.mjs';

test('directory readers discard damaged rows while keeping verified sessions visible', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-directory-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, 'directory');
  fs.mkdirSync(directory);
  const config = {
    ...structuredClone(DEFAULTS), agent: 'owner', root, identity: { directory },
    registry: { roles: { reviewers: ['owner'] }, agents: {} },
  };
  const env = { HOME: root, AGENT_BUS_CONNECTION_ID: 'fixture' };
  const opts = { env, config, cwd: root, host: 'codex', session: 'legitimate' };
  const trusted = await ensureIdentity(opts);
  assert.equal(trusted.lookup('reviewers'), null);
  const dir = identityDirectory(config, env);
  const row = (id, changes = {}) => ({
    data: {
      id, address: 'fixture-' + id.slice(0, 10), mailbox: 'fixture-mail', alias: 'fixture',
      ...changes,
    },
  });
  for (const [letter, changes] of [
    ['a', { metadata: { key: ['wrong'] } }],
    ['b', { mailbox: 'bad mailbox' }],
    ['c', { alias: 'bad alias' }],
    ['d', {}],
  ]) {
    const id = letter.repeat(64);
    await dir.change('sessions.' + id, () => row(id, changes));
  }
  assert.deepEqual((await trusted.visibleSessions()).map(({ address }) => address), [trusted.address]);
  assert.deepEqual((await trusted.listSessions()).map(({ address }) => address), [trusted.address]);
  assert.deepEqual(await listIdentitySessions({ config, env, host: '' }), []);
  config.registry.agents = { unrelated: {} };
  assert.deepEqual(await trusted.visibleSessions(), []);
  assert.deepEqual(await trusted.listSessions(), []);
  assert.equal(await verifyBusOperation({
    config, env, actor: 'not an address', endpoint: trusted.mailbox, action: 'history', data: {}, proof: {},
  }), false);
});

test('standalone local session retains unsigned compatibility for its own static mailbox', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-legacy-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const config = {
    ...structuredClone(DEFAULTS), root, agent: 'owner',
    registry: { roles: {}, agents: { owner: { may_send: ['ACK'] } } },
  };
  const env = { HOME: root, AGENT_BUS_CONNECTION_ID: 'local-fixture' };
  const identity = await ensureIdentity({ config, env, host: 'cli', cwd: root });
  assert.equal(identity.legacy, true);
  assert.equal(identity.mailbox, identity.address);
  const note = Object.freeze({ body: 'fixture event' });
  assert.equal(identity.signEnvelope(note), note);
  const data = { address: 'owner' };
  const proof = identity.signBusOperation('owner', 'history', data);
  assert.equal(await verifyBusOperation({ config, env, actor: 'owner', endpoint: 'owner', action: 'history', data, proof }), true);
});
