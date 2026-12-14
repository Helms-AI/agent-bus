import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import { ensureIdentity, importIdentityBinding, verifyBusOperation, listIdentitySessions } from '../lib/identity.mjs';

test('first offline registration retains an alias and is reconciled when storage appears', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-offline-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, 'unavailable');
  const config = { ...structuredClone(DEFAULTS), root, agent: null, identity: { directory } };
  const env = { HOME: root, AGENT_BUS_CONNECTION_ID: 'fixture' };
  const opts = { config, env, cwd: root, host: 'codex', session: 'native', title: 'Fixture Review' };
  const offline = await ensureIdentity(opts);
  assert.equal(offline.alias, 'fixture-review');
  assert.equal(offline.online, false);
  assert.equal(offline.writable, false);
  await assert.rejects(ensureIdentity({ ...opts, rename: 'Replacement' }), { code: 'directory_offline' });
  await assert.rejects(ensureIdentity({ ...opts, takeover: true }), { code: 'directory_offline' });
  fs.mkdirSync(directory);
  const synchronized = await ensureIdentity(opts);
  assert.equal(synchronized.address, offline.address);
  assert.equal(synchronized.online, true);
  assert.equal(synchronized.writable, true);
});

test('anonymous endpoint discovery and binding transfer work without a registry layer', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-anonymous-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const config = { ...structuredClone(DEFAULTS), root, agent: null };
  delete config.registry;
  delete config.identity;
  const env = { HOME: root, AGENT_BUS_CONNECTION_ID: 'local' };
  const opts = { config, env, cwd: root, host: 'codex', session: 'fixture' };
  const source = await ensureIdentity(opts);
  assert.equal(source.agent, source.address);
  assert.equal(source.lookup('unknown'), null);
  assert.equal(source.ownerOf(source.address), null);
  assert.equal(source.isEndpoint(source.address), true);
  assert.deepEqual(await source.visibleSessions(), [{ address: source.address, agent: source.address, lease_active: true }]);
  assert.equal((await listIdentitySessions({ config, env }))[0].principal, null);
  const data = { address: source.address };
  const proof = source.signBusOperation(source.address, 'history', data);
  assert.equal(source.verifyBusOperation(source.address, source.mailbox, 'history', data, proof), true);
  assert.equal(await verifyBusOperation({ config, env, actor: source.address, endpoint: source.mailbox, action: 'history', data, proof }), true);

  const binding = path.join(root, 'anonymous.binding');
  source.exportBinding(binding);
  const events = [];
  importIdentityBinding({
    ...opts, session: 'receiver', events: { emit: (event) => events.push(event) },
  }, binding);
  assert.equal(events[0].actor, null);
  assert.equal(events[0].data.principal, null);
  assert.equal(events[0].data.replaced, false);
  const receiving = await ensureIdentity({ ...opts, session: 'receiver' });
  assert.equal(receiving.address, source.address);
});
