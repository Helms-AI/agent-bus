import assert from 'node:assert/strict';
import fs from 'node:fs';
import test from 'node:test';
import { BusError } from '../lib/errors.mjs';
import { noticeOf } from '../lib/enroll.mjs';
import { forgetSecrets } from '../lib/secrets.mjs';
import { cleanup, WHO, world } from './helpers/enroll-world.mjs';

test.afterEach(() => {
  cleanup();
  forgetSecrets();
});

test('request validation and failed posting preserve existing enrollment intent', async () => {
  const w = world();
  const requester = w.R();
  const pending = () => requester.enr.status().pending;
  for (const [options, code] of [
    [{}, 'no_approver_address'],
    [{ to: 'not an address' }, 'bad_approver_address'],
    [{ to: 'coord', approverKey: false }, 'bad_key'],
    [{ to: 'coord', approverKey: 'invalid' }, 'bad_key'],
    [{ to: 'coord', adapters: 'fake' }, 'bad_adapters'],
    [{ to: 'coord', adapters: ['not a name'] }, 'bad_adapters'],
  ]) {
    await assert.rejects(requester.enr.request(options), { code });
    assert.equal(pending(), null);
  }
  const failure = new BusError('offline', 'fixture transport unavailable');
  requester.router.send = async () => { throw failure; };
  await assert.rejects(requester.enr.request({ to: 'coord' }), { code: 'offline' });
  assert.equal(requester.store.get('enroll-key/agent-n'), undefined);
  assert.equal(pending(), null);
  requester.router.config.enroll.to = 'coord';
  const requested = await requester.enr.request({
    adapters: ['fake', 'fake'], post: false, approverKey: w.A.signingKey,
  });
  assert.equal(requested.approver_key, w.A.signingKey);
  assert.equal(pending().to, 'coord');
  const previous = requester.store.get('enroll-key/agent-n');
  assert.ok(previous);
  await assert.rejects(requester.enr.request({ replace: true }), { code: 'offline' });
  assert.equal(requester.store.get('enroll-key/agent-n') === previous, true);
  assert.equal(pending().fingerprint, requested.words);
});

test('approval rolls back registry on delivery failure and degrades offline notices', async () => {
  const w = world();
  const requester = w.R();
  w.A.router.config.registry.approvers = ['coord'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const options = { request: request.blob, blob: true };
  await assert.rejects(w.A.enr.approve(request.words, { ...options, role: 'not a role' }), { code: 'bad_role' });
  for (const markers of [false, [3], ['*']]) {
    await assert.rejects(w.A.enr.approve(request.words, { ...options, may_send: markers }), { code: 'bad_may_send' });
  }

  const attempted = [];
  w.A.router.send = async ({ marker }) => {
    attempted.push(marker);
    throw new BusError('offline', 'fixture delivery failed');
  };
  await assert.rejects(w.A.enr.approve(request.words, { ...options, role: 'worker', post: true }), { code: 'offline' });
  assert.deepEqual(attempted, ['ENROLL-GRANT']);
  assert.equal(w.A.router.agents['agent-n'], undefined);
  assert.deepEqual(w.A.router.roles.worker, []);
  const persisted = JSON.parse(fs.readFileSync(w.A.registryPath, 'utf8'));
  assert.equal(persisted.agents['agent-n'], undefined);
  assert.deepEqual(w.A.enr.status().enrolled, []);

  const grant = await w.A.enr.approve(request.words, { ...options, ticket: 'review-channel' });
  assert.ok(grant.blob);
  assert.ok(grant.notes.some((note) => note.includes('notice could not be sent')));
  assert.ok(grant.notes.some((note) => note.includes('ENROLL-APPROVED message could not be delivered')));
  assert.deepEqual(attempted, ['ENROLL-GRANT', 'ENROLL-GRANT', 'ENROLL-APPROVED']);
  assert.deepEqual(w.A.enr.status().enrolled, ['agent-n']);
  assert.equal(noticeOf({ body: JSON.stringify({ v: 1, notice: 'grant_posted', ct: 'present' }) }), null);
});

test('standing enrollment reports refused timestamps and continues reporting while offline', async () => {
  const w = world({
    rules: [{ agent: 'agent-*', identity: WHO, adapters: ['vault'], expires: '2026-12-06' }],
    extraAgents: {
      'agent-outside': { may_send: ['ACK'], kind: 'person' },
      unmapped: { may_send: ['ACK'] },
    },
  });
  const requester = w.R();
  w.A.enr.auto.attempt({ agent: 'last-attempt', outcome: 'refused' });
  const request = await requester.enr.request({ to: 'coord', adapters: ['vault'], post: false });
  const status = await w.A.enr.autoStatus();
  assert.equal(status.rules[0].expired, true);
  assert.ok(status.uncovered.some(({ agent }) => agent === 'unmapped'));
  assert.equal(status.uncovered.some(({ agent }) => agent === 'agent-outside'), false);

  w.A.router.config.registry.auto_approve = [{ agent: 'agent-*', identity: WHO, adapters: ['vault'] }];
  await assert.rejects(w.A.enr.autoApprove({ request: request.blob, identity: WHO, postedAt: 'not a date' }), { code: 'bad_posted_at' });
  w.A.router.receive = async () => { throw new BusError('offline', 'fixture unavailable'); };
  const offline = await w.A.enr.autoStatus();
  assert.equal(offline.rules[0].expires, null);
  assert.equal(offline.last_refusals.at(-1).outcome, 'bad_posted_at');
  assert.ok(offline.uncovered.some(({ agent }) => agent === 'last-attempt'));
  w.A.router.config.registry.approvers = ['coord', 'unmapped'];
  w.A.router.config.registry.agents.coord.kind = 'person';
  w.A.router.config.registry.agents.unmapped.kind = 'person';
  await assert.rejects(w.A.enr.revoke('unmapped'), { code: 'is_approver' });
  await assert.rejects(w.A.enr.revoke('invalid user'), { code: 'bad_agent' });
  assert.throws(() => w.A.enr.autoRelease('invalid user'), { code: 'bad_agent' });
});
