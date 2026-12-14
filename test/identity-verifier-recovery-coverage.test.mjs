import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import { createEnvelope } from '../lib/envelope.mjs';
import { identityDirectory } from '../lib/identity-directory.mjs';
import { ensureIdentity, openIdentityVerifier } from '../lib/identity.mjs';

test('a cached verifier recovers a shared anchor and rejects malformed proofs', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-verifier-recovery-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, 'directory');
  fs.mkdirSync(directory);
  const config = {
    ...structuredClone(DEFAULTS), root, agent: 'owner',
    identity: { directory, collision_policy: 'shared' },
  };
  const env = { HOME: root, AGENT_BUS_CONNECTION_ID: 'fixture' };
  const options = { config, env, cwd: root, host: 'codex', session: 'anchor' };
  const first = await ensureIdentity(options);
  const second = await ensureIdentity({ ...options, session: 'peer', join: first.address });
  const data = {};
  const anchorProof = first.signBusOperation('owner', 'history', data);
  const proof = second.signBusOperation('owner', 'history', data);
  const dir = identityDirectory(config, env);
  await dir.remove('sessions.' + anchorProof.id);

  const verifier = await openIdentityVerifier({ config, env });
  t.after(() => verifier.close());
  const operation = { actor: 'owner', endpoint: second.mailbox, action: 'history', data, proof };
  assert.equal(await verifier.verifyOperation(operation), false);
  assert.equal(await verifier.verifyOperation(operation), false);
  await ensureIdentity(options);
  assert.equal(await verifier.verifyOperation(operation), true);
  assert.equal(await verifier.verifyOperation({ ...operation, proof: { ...proof, sig: 77 } }), false);

  await second.refresh();
  const receipt = { session: second.address, agent: 'owner', revision: 1 };
  const signed = second.signProtocolReceipt(receipt);
  assert.equal(second.verifyProtocolReceipt(receipt, signed), true);
  assert.equal(second.verifyProtocolReceipt({ ...receipt, agent: 'different' }, signed), false);
  assert.equal(second.verifyProtocolReceipt(receipt, { ...signed, sig: 77 }), false);
  const envelope = second.signEnvelope(createEnvelope({
    from: second.mailbox, to: 'recipient', marker: 'PROGRESS', subject: 'Fixture', body: 'Status',
  }));
  assert.equal(second.verifyEnvelope(envelope), true);
  assert.equal(second.verifyEnvelope({ ...envelope, session_auth: { ...envelope.session_auth, sig: 77 } }), false);
});

test('session registration refuses a damaged local binding without overwriting it', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-damaged-binding-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const config = { ...structuredClone(DEFAULTS), agent: 'owner', root };
  const env = { HOME: root };
  const options = { config, env, cwd: root, host: 'codex', session: 'fixture' };
  await ensureIdentity(options);
  const bindings = path.join(root, 'identity', 'device', 'sessions');
  const [filename] = fs.readdirSync(bindings);
  const file = path.join(bindings, filename);
  const original = JSON.parse(fs.readFileSync(file, 'utf8'));
  const damaged = JSON.stringify({ ...original, endorsement: 'invalid' });
  fs.writeFileSync(file, damaged, { mode: 0o600 });
  await assert.rejects(ensureIdentity(options), { code: 'identity_binding' });
  assert.equal(fs.readFileSync(file, 'utf8') === damaged, true);
});
