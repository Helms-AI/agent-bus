import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { afterEach, describe, it } from 'node:test';
import { inspect } from 'node:util';
import { DEFAULTS, loadConfig, validateConfig } from '../lib/config.mjs';
import { normalizeRule, parseIdentity, ruleTemplate, selectRule, validateRule } from '../lib/enroll-auto.mjs';
import { decodeGrant, decodeRequest, encodeBlob } from '../lib/enroll-blob.mjs';
import { generateKeyPair } from '../lib/enroll-crypto.mjs';
import { Enroller, noticeOf } from '../lib/enroll.mjs';
import { deepMerge } from '../lib/util.mjs';
import { BOT, WHO, cleanup, files, hubText, secretsOf, tmp, world } from './helpers/enroll-world.mjs';
import { mismatchedWords } from './helpers/fingerprint.mjs';

afterEach(cleanup);

const errors = [];
async function refused(promise, code) {
  try { await promise; } catch (e) { errors.push(e); assert.equal(e.code, code, `expected ${code}, got ${e.code}: ${e.message}`); return e; }
  return assert.fail(`expected ${code}, but it succeeded`);
}
const fence = (b) => `Posted by the new agent:\n\`\`\`\n${b}\n\`\`\`\n`;
const RULE = { agent: 'agent-n', identity: WHO, adapters: ['slack', 'vault'], role: 'worker', ticket_pattern: '^PROJ-108$', max_per_day: 2 };
const idOf = (rule) => normalizeRule(rule, 0).id;
// replace: these tests ask again after a grant that was never accepted; the refusal of that is tested in enroll.test.mjs
const ask = (R, to = 'coord', adapters = ['slack', 'vault']) => R.enr.request({ to, adapters, post: false, replace: true });
const clean = (w, agent) => {
  assert.equal(w.A.router.agents[agent], undefined, 'no registry entry was added');
  assert.equal(w.A.enr.auto.lastAudit().length, 0, 'nothing was audited as approved');
  assert.equal(w.A.enr.auto.usedTodayByRule(idOf(RULE)), 0, 'no slot was used');
};

describe('standing approval: the flow with no person', () => {
  it('a matching authenticated identity approves a pasted request; the grant is accepted; everything is audited; nothing secret is anywhere', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R();
    const req = await ask(R);
    const res = await w.A.enr.autoApprove({ request: fence(req.blob), identity: WHO, where: 'PROJ-108' });
    assert.deepEqual(res.auto, { rule: 0, identity: WHO, where: 'PROJ-108', used_today: 1, limit: 2 });
    assert.ok(res.blob.startsWith('agent-bus-enroll-grant/2 ') && res.blob_bytes < 3000);
    assert.deepEqual(Object.keys(res.adapters), ['slack', 'vault']);
    assert.equal(w.A.router.agents['agent-n'].may_send.includes('ACK'), true);
    assert.deepEqual(w.A.router.roles.worker, ['agent-n']);
    assert.equal(w.A.router.agents.coord.kind, 'agent', 'the automated approver is not written in as a person');

    // standing approval answers with a pasted grant, and tells the agent on the bus where it was posted (no ciphertext)
    const notices = w.hub.box('agent-n').inbox.map((m) => m.envelope).filter((e) => e.marker === 'ENROLL-GRANT');
    assert.equal(notices.length, 1);
    assert.deepEqual([noticeOf(notices[0]).where, noticeOf(notices[0]).grant_id, res.notice], ['PROJ-108', res.grant_id, { delivered: ['fake'] }]);
    assert.ok(!notices[0].body.includes('agent-bus-enroll-grant/2') && JSON.parse(notices[0].body).ct === undefined);

    const secrets = secretsOf(w, { header: decodeGrant(res.blob).h });
    assert.ok(R.store.get('enroll-key/agent-n').includes('PRIVATE KEY'), 'positive control');
    const joined = await R.enr.accept({ blob: res.blob });
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), BOT, 'positive control');
    assert.deepEqual(joined.adapters, ['slack', 'vault']);

    // audit line, record, status
    const [audit] = w.A.enr.auto.lastAudit();
    assert.deepEqual({ ...audit, at: undefined, grant_id: undefined, fingerprint: audit.fingerprint.length }, { at: undefined, agent: 'agent-n', source: 'jira', id: WHO.id, adapters: ['slack', 'vault'], fingerprint: 64, rule: 0, where: 'PROJ-108', grant_id: undefined });
    const recs = w.A.router.sink.list('pending');
    assert.deepEqual(recs.map((r) => [r.marker, r.target?.issue]), [['ENROLL-APPROVED', 'PROJ-108']]);
    assert.match(recs[0].text, /standing approval \(rule 0\): authenticated as jira:712020:test-account-0001; approved by coord/);
    const st = await w.A.enr.autoStatus();
    assert.equal(st.rules[0].used_today, 1);
    assert.deepEqual(st.rules[0].covers_known, ['agent-n']);
    assert.deepEqual(st.uncovered, []);
    assert.equal(st.last_approvals.length, 1);

    const haystack = [res.blob, req.blob, JSON.stringify(res), JSON.stringify(joined), JSON.stringify(st), hubText(w.hub),
      ...files(w.dirA, [path.join(w.dirA, 'creds')]).map((f) => fs.readFileSync(f, 'utf8')), ...files(w.dirR, [path.join(w.dirR, 'creds')]).map((f) => fs.readFileSync(f, 'utf8')),
      ...errors.map((e) => `${e.message}\n${JSON.stringify(e.details ?? null)}\n${inspect(e, { depth: 6 })}`)].join('\n');
    for (const s of secrets) assert.ok(!haystack.includes(s), `a secret of ${s.length} characters appears somewhere it must not`);
  });

  it('with no rule configured there is no automatic approval, and the human path is still required and still works', async () => {
    const w = world();
    const R = w.R();
    const req = await ask(R);
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO }), 'no_rule');
    clean(w, 'agent-n');
    // the automated session is not an approver: the human path refuses it
    await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true }), 'not_approver');
    // a listed approver still approves with the words
    const forRyan = await ask(R, 'ryan');
    const asRyan = new Enroller({ router: Object.assign(Object.create(Object.getPrototypeOf(w.A.router)), w.A.router, { self: 'ryan' }), store: w.A.store, registryPath: w.A.registryPath, env: w.approverEnv, now: w.now });
    await refused(asRyan.approve(mismatchedWords(forRyan.words).join(' '), { request: forRyan.blob, blob: true }), 'fingerprint_mismatch');
    const res = await asRyan.approve(forRyan.words, { request: forRyan.blob, blob: true, adapters: ['vault'] });
    assert.equal(res.agent, 'agent-n');
  });

  it('human approval is untouched when rules exist but none matches the request', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R('agent-m', tmp('auto-m'));
    const req = await ask(R);
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'no_rule');
    await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true }), 'not_approver');
  });
});

describe('standing approval: each refusal, and nothing changes', () => {
  const rules = (over = {}) => [{ ...RULE, ...over }];
  const cases = [
    ['no_rule: another agent', { rules: rules({ agent: 'agent-z' }) }, {}, 'no_rule'],
    ['identity_mismatch: another account', {}, { identity: { source: 'jira', id: '712020:someone-else' } }, 'identity_mismatch'],
    ['identity_mismatch: the right id from another source', {}, { identity: { source: 'teams', id: WHO.id } }, 'identity_mismatch'],
    ['rule_expired', { rules: rules({ expires: '2026-12-01' }) }, {}, 'rule_expired'],
    ['adapters_not_allowed', { rules: rules({ adapters: ['slack'] }) }, {}, 'adapters_not_allowed'],
    ['where_not_allowed: another ticket', {}, { where: 'PROJ-999' }, 'where_not_allowed'],
    ['where_not_allowed: none given', {}, { where: undefined }, 'where_not_allowed'],
    ['request_too_old', {}, { advance: 31 * 60_000 }, 'request_too_old'],
    ['request_too_old: by the provider\'s own timestamp', {}, { postedAt: '2026-12-07T09:00:00.000Z' }, 'request_too_old'],
    ['ambiguous_rule', { rules: [RULE, { ...RULE }] }, {}, 'ambiguous_rule'],
    ['auto_disabled: the environment switch', { env: { AGENT_BUS_ENROLL_AUTO: 'off' } }, {}, 'auto_disabled'],
  ];
  for (const [name, setup, over, code] of cases) {
    it(name, async () => {
      const w = world({ rules: setup.rules ?? [RULE], env: setup.env });
      const R = w.R();
      const req = await ask(R);
      if (over.advance) w.clock.t += over.advance;
      const e = await refused(w.A.enr.autoApprove({ request: req.blob, identity: over.identity ?? WHO, where: 'where' in over ? over.where : 'PROJ-108', postedAt: over.postedAt }), code);
      assert.ok(e.message.length > 20, 'the reason is explained');
      clean(w, 'agent-n');
    });
  }

  it('a request is accepted on the provider\'s fresh timestamp even if the request line itself is older', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R();
    const req = await ask(R);
    w.clock.t += 40 * 60_000;
    const res = await w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108', postedAt: new Date(w.clock.t - 60_000).toISOString() });
    assert.equal(res.agent, 'agent-n');
  });

  it('auto_disabled: paused; anyone may pause, only a listed approver may resume', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R();
    const req = await ask(R);
    w.A.enr.setAutoPaused(true);
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'auto_disabled');
    assert.throws(() => w.A.enr.setAutoPaused(false), (e) => e.code === 'not_approver');
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'auto_disabled');
    const asRyan = new Enroller({ router: Object.assign(Object.create(Object.getPrototypeOf(w.A.router)), w.A.router, { self: 'ryan' }), store: w.A.store, registryPath: w.A.registryPath, env: w.approverEnv, now: w.now });
    assert.deepEqual(asRyan.setAutoPaused(false), { paused: false });
    assert.equal((await w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' })).agent, 'agent-n');
  });

  it('rate_limited: max_per_day approvals per agent, counted per agent, and a refused attempt does not use one', async () => {
    const rate = { ...RULE, agent: 'agent-*', ticket_pattern: undefined, max_per_day: 1 };
    const w = world({ rules: [rate] });
    const a = w.R('agent-n');
    const b = w.R('agent-m', tmp('auto-m'));
    const r1 = await ask(a);
    await refused(w.A.enr.autoApprove({ request: r1.blob, identity: { ...WHO, id: 'x' } }), 'identity_mismatch');
    assert.equal(w.A.enr.auto.usedToday(idOf(rate), 'agent-n'), 0, 'a refusal takes no slot');
    await w.A.enr.autoApprove({ request: r1.blob, identity: WHO });
    w.clock.t += 16 * 60_000; // the grant has expired, so only the daily limit stands in the way
    const r2 = await ask(a);
    await refused(w.A.enr.autoApprove({ request: r2.blob, identity: WHO }), 'rate_limited');
    const rb = await ask(b);
    assert.equal((await w.A.enr.autoApprove({ request: rb.blob, identity: WHO })).auto.used_today, 1, 'another agent has its own count');
    w.clock.t += 24 * 3_600_000; // tomorrow
    const r3 = await ask(a);
    assert.equal((await w.A.enr.autoApprove({ request: r3.blob, identity: WHO, postedAt: new Date(w.clock.t).toISOString() })).agent, 'agent-n');
  });

  it('a failed approval gives its slot back', async () => {
    const w = world({ rules: [{ ...RULE, max_per_day: 1, adapters: ['slack', 'nope'] }] });
    const R = w.R();
    const req = await R.enr.request({ to: 'coord', adapters: ['nope'], post: false });
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'unknown_adapter');
    assert.equal(w.A.enr.auto.usedToday(idOf({ ...RULE, adapters: ['slack', 'nope'] }), 'agent-n'), 0);
    assert.equal(w.A.router.agents['agent-n'], undefined);
  });
});

describe('standing approval: identity is the caller\'s, never the request\'s', () => {
  it('a request that carries an identity is refused, and one that merely names a covered agent needs the covering identity', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R();
    const req = await ask(R);
    const o = decodeRequest(req.blob);
    const forged = encodeBlob('request', { ...o, identity: WHO });
    await refused(w.A.enr.autoApprove({ request: forged, identity: { source: 'jira', id: '712020:attacker' }, where: 'PROJ-108' }), 'blob_malformed');
    // the attacker generates a key and names the covered agent: without the covering identity nothing happens
    const k = generateKeyPair();
    const spoof = encodeBlob('request', { ...o, public_key: k.publicKey.toString('hex'), fingerprint: 'x' });
    await refused(w.A.enr.autoApprove({ request: spoof, identity: WHO, where: 'PROJ-108' }), 'blob_malformed');
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: { source: 'jira', id: '712020:attacker' }, where: 'PROJ-108' }), 'identity_mismatch');
    // an agent the rules do not cover cannot be enrolled by the covering identity either
    const other = w.R('agent-x', tmp('auto-x'));
    await refused(w.A.enr.autoApprove({ request: (await ask(other)).blob, identity: WHO, where: 'PROJ-108' }), 'no_rule');
    // an identity that is not <source>:<id> is refused before anything is read
    for (const bad of [undefined, {}, { source: 'jira', id: '' }, { source: 'jira', id: '*' }, { source: 'Jira', id: 'x' }]) {
      await refused(w.A.enr.autoApprove({ request: req.blob, identity: bad }), 'bad_identity');
    }
    clean(w, 'agent-n');
  });

  it('a request for another approver is refused', async () => {
    const w = world({ rules: [RULE] });
    const req = await ask(w.R(), 'someone-else');
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'wrong_approver');
  });
});

describe('standing approval: one live grant per agent', () => {
  it('refuses a request line used again after its grant, even once the grant has expired', async () => {
    const w = world({ rules: [RULE] });
    const R = w.R();
    const req = await ask(R);
    const res = await w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' });
    await R.enr.accept({ blob: res.blob });
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'already_granted');
    w.clock.t += 16 * 60_000;
    await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'already_granted');
    assert.equal(w.A.enr.auto.usedTodayByRule(idOf(RULE)), 1);
  });

  it('refuses a second key for the same agent while a grant is outstanding; allows a fresh request once it has expired', async () => {
    const w = world({ rules: [RULE] });
    const real = w.R('agent-n');
    const rival = w.R('agent-n', tmp('auto-rival'));
    const first = await ask(real);
    const second = await ask(rival);
    assert.notEqual(first.words, second.words);
    const grant = await w.A.enr.autoApprove({ request: first.blob, identity: WHO, where: 'PROJ-108' });
    const e = await refused(w.A.enr.autoApprove({ request: second.blob, identity: WHO, where: 'PROJ-108' }), 'competing_key');
    assert.match(e.message, /only one live grant per agent/);
    await real.enr.accept({ blob: grant.blob });
    assert.equal(w.A.enr.auto.usedTodayByRule(idOf(RULE)), 1, 'the refused rival took no slot');
    w.clock.t += 16 * 60_000;
    assert.equal((await w.A.enr.autoApprove({ request: second.blob, identity: WHO, where: 'PROJ-108' })).agent, 'agent-n');
  });
});

describe('standing approval: releasing the one-live-grant hold', () => {
  const asApprover = (w, self = 'ryan') => new Enroller({ router: Object.assign(Object.create(Object.getPrototypeOf(w.A.router)), w.A.router, { self }), store: w.A.store, registryPath: w.A.registryPath, env: w.approverEnv, now: w.now });

  it('a listed approver releases the hold; the next request with a different key is approved by the matching rule; the line is audited', async () => {
    const w = world({ rules: [RULE] });
    const real = w.R('agent-n');
    const rival = w.R('agent-n', tmp('auto-rival'));
    const first = await ask(real);
    const second = await ask(rival);
    const grant = await w.A.enr.autoApprove({ request: first.blob, identity: WHO, where: 'PROJ-108' });
    await refused(w.A.enr.autoApprove({ request: second.blob, identity: WHO, where: 'PROJ-108' }), 'competing_key');

    w.clock.t += 60_000;
    const ryan = asApprover(w);
    const out = ryan.autoRelease('agent-n');
    assert.deepEqual(out.released, { grant_id: grant.grant_id, fingerprint: grant.hash, expires_at: grant.expires_at });
    assert.equal(out.by, 'ryan');
    assert.equal(w.A.enr.auto.outstanding('agent-n'), null, 'the hold is gone');

    // the audit line: agent, grant id, who, when; no secret and no grant line
    const lines = fs.readFileSync(path.join(w.dirA, 'state', 'enroll', 'auto', 'releases.jsonl'), 'utf8').trim().split('\n').map((l) => JSON.parse(l));
    assert.equal(lines.length, 1);
    assert.deepEqual(lines[0], { at: new Date(w.clock.t).toISOString(), agent: 'agent-n', grant_id: grant.grant_id, fingerprint: grant.hash, grant_expires_at: grant.expires_at, released_by: 'ryan' });
    assert.equal(w.A.enr.auto.lastAudit().length, 1, 'a release is not an approval: the approvals list is unchanged');
    assert.ok(!fs.readFileSync(path.join(w.dirA, 'state', 'enroll', 'auto', 'releases.jsonl'), 'utf8').includes(grant.blob));

    // a new request with a different key is now approved by the matching rule, and is the new hold
    const again = await w.A.enr.autoApprove({ request: second.blob, identity: WHO, where: 'PROJ-108' });
    assert.notEqual(again.hash, grant.hash);
    assert.equal(w.A.enr.auto.outstanding('agent-n').grant_id, again.grant_id);
    assert.equal((await w.A.enr.autoStatus()).last_releases.length, 1);
  });

  it('refuses an agent that is not a listed approver, and does nothing', async () => {
    const w = world({ rules: [RULE] });
    const grant = await w.A.enr.autoApprove({ request: (await ask(w.R())).blob, identity: WHO, where: 'PROJ-108' });
    const e = (() => { try { w.A.enr.autoRelease('agent-n'); } catch (err) { return err; } return null; })();
    assert.equal(e?.code, 'not_approver', 'coord is an automated session, not a listed approver');
    assert.throws(() => asApprover(w, 'agent-n').autoRelease('agent-n'), (err) => err.code === 'not_approver');
    assert.equal(w.A.enr.auto.outstanding('agent-n').grant_id, grant.grant_id, 'the hold is still there');
    assert.equal(fs.existsSync(path.join(w.dirA, 'state', 'enroll', 'auto', 'releases.jsonl')), false);
    assert.throws(() => asApprover(w).autoRelease('../x'), (err) => err.code === 'bad_agent');
  });

  it('says so when nothing is held: never granted, already released, or expired; and writes no audit line', async () => {
    const w = world({ rules: [RULE] });
    const ryan = asApprover(w);
    assert.deepEqual(ryan.autoRelease('agent-n'), { agent: 'agent-n', released: null });
    await w.A.enr.autoApprove({ request: (await ask(w.R())).blob, identity: WHO, where: 'PROJ-108' });
    assert.ok(ryan.autoRelease('agent-n').released);
    assert.equal(ryan.autoRelease('agent-n').released, null, 'a second release is a no-op');
    await w.A.enr.autoApprove({ request: (await ask(w.R())).blob, identity: WHO, where: 'PROJ-108' });
    w.clock.t += 16 * 60_000;
    assert.equal(ryan.autoRelease('agent-n').released, null, 'an expired hold is nothing to release');
    assert.equal(fs.readFileSync(path.join(w.dirA, 'state', 'enroll', 'auto', 'releases.jsonl'), 'utf8').trim().split('\n').length, 1);
  });
});

describe('standing approval: it never takes over what a person set up', () => {
  it('refuses an existing hand-written entry, an approver and a marked entry; no credential is minted for them', async () => {
    const w = world({ rules: [{ agent: 'agent-*', identity: WHO, adapters: ['vault'] }, { agent: 'ryan', identity: WHO, adapters: ['vault'] }], extraAgents: { 'agent-q': { may_send: '*' }, 'agent-k': { may_send: ['ACK'], kind: 'agent' } } });
    const vault = w.A.router.adapters.get('vault');
    for (const agent of ['agent-q', 'agent-k']) {
      const e = await refused(w.A.enr.autoApprove({ request: (await w.R(agent, tmp(`auto-${agent}`)).enr.request({ to: 'coord', adapters: ['vault'], post: false })).blob, identity: WHO }), 'agent_exists');
      assert.match(e.message, /never takes over an existing entry/);
    }
    await refused(w.A.enr.autoApprove({ request: (await w.R('ryan', tmp('auto-ryan')).enr.request({ to: 'coord', adapters: ['vault'], post: false })).blob, identity: WHO }), 'agent_not_enrollable');
    assert.equal(vault.minted.length, 0, 'nothing was minted for any of them');
    assert.deepEqual(w.A.router.agents['agent-q'], { may_send: '*' }, 'the entry is untouched');
    assert.equal(w.A.enr.auto.lastAudit().length, 0);
  });

  it('an entry the human path created is not taken over; an entry created by the same rule may be re-enrolled; by another rule may not', async () => {
    const a = { agent: 'agent-*', identity: WHO, adapters: ['vault'] };
    const b = { agent: 'agent-n', identity: WHO, adapters: ['vault'] };
    const w = world({ rules: [a, b] });
    // the first rule that matches both... both match agent-n, so they are ambiguous: the owner must make them distinct
    await refused(w.A.enr.autoApprove({ request: (await w.R().enr.request({ to: 'coord', adapters: ['vault'], post: false })).blob, identity: WHO }), 'ambiguous_rule');
    const w2 = world({ rules: [a] });
    const R = w2.R();
    const first = await R.enr.request({ to: 'coord', adapters: ['vault'], post: false });
    const g1 = await w2.A.enr.autoApprove({ request: first.blob, identity: WHO });
    await R.enr.accept({ blob: g1.blob });
    assert.equal(w2.A.router.agents['agent-n'].enrolled.auto, true);
    assert.equal(w2.A.router.agents['agent-n'].enrolled.rule, normalizeRule(a, 0).id);
    w2.clock.t += 16 * 60_000;
    const again = await R.enr.request({ to: 'coord', adapters: ['vault'], post: false });
    assert.equal((await w2.A.enr.autoApprove({ request: again.blob, identity: WHO })).agent, 'agent-n', 'key rotation under the same rule');
    // the same entry under a different rule (a different agent pattern or identity) is refused
    const w3 = world({ rules: [{ ...a, agent: 'agent-n*' }] });
    w3.A.router.config.registry.agents['agent-n'] = { may_send: ['ACK'], enrolled: { auto: true, rule: 'some-other-rule' } };
    await refused(w3.A.enr.autoApprove({ request: (await w3.R().enr.request({ to: 'coord', adapters: ['vault'], post: false })).blob, identity: WHO }), 'agent_exists');
    // an entry the human path created has no standing-approval mark
    const w4 = world({ rules: [a] });
    w4.A.router.config.registry.agents['agent-n'] = { may_send: ['ACK'], enrolled: { at: 'x', by: 'ryan', fingerprint: 'y' } };
    await refused(w4.A.enr.autoApprove({ request: (await w4.R().enr.request({ to: 'coord', adapters: ['vault'], post: false })).blob, identity: WHO }), 'agent_exists');
  });

  it('the library keeps standing approval out of the human entry point', async () => {
    const w = world({ rules: [RULE] });
    const req = await ask(w.R());
    await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true, auto: { rule: 0, ruleId: 'x', identity: WHO } }), 'not_approver');
    assert.equal(w.A.router.agents['agent-n'], undefined);
  });
});

describe('standing approval: limits that hold across a family, and rules keep their counts when reordered', () => {
  it('a rule has a total per day across every agent it covers, as well as one per agent', async () => {
    const rule = { agent: 'bp-*', identity: WHO, adapters: ['slack'], max_per_day: 3, max_total_per_day: 2 };
    const w = world({ rules: [rule] });
    for (const n of [1, 2]) assert.equal((await w.A.enr.autoApprove({ request: (await ask(w.R(`bp-${n}`, tmp(`auto-t${n}`)), 'coord', ['slack'])).blob, identity: WHO })).agent, `bp-${n}`);
    const e = await refused(w.A.enr.autoApprove({ request: (await ask(w.R('bp-3', tmp('auto-t3')), 'coord', ['slack'])).blob, identity: WHO }), 'rate_limited');
    assert.match(e.message, /across every agent it covers/);
    assert.equal(w.A.enr.auto.usedToday(idOf(rule), 'bp-3'), 0, 'the per-agent slot was given back');
    assert.equal(w.A.router.agents['bp-3'], undefined);
  });

  it('counts belong to the rule, not to its place in the list', async () => {
    const rule = { ...RULE, max_per_day: 1, max_total_per_day: 5 };
    const other = { agent: 'zeta-*', identity: WHO, adapters: ['slack'] };
    const w = world({ rules: [rule, other] });
    await w.A.enr.autoApprove({ request: (await ask(w.R())).blob, identity: WHO, where: 'PROJ-108' });
    w.A.router.config.registry.auto_approve = [other, rule]; // the owner reorders the file
    w.clock.t += 16 * 60_000;
    await refused(w.A.enr.autoApprove({ request: (await ask(w.R())).blob, identity: WHO, where: 'PROJ-108' }), 'rate_limited');
  });
});

describe('standing approval: a project folder cannot shape it', () => {
  it('ignores registry_file from a project file; its approvers and rules are not loaded', () => {
    const home = tmp('auto-home2');
    const project = tmp('auto-project2');
    const userFile = path.join(home, 'config.json');
    fs.writeFileSync(userFile, JSON.stringify({ registry: { agents: {}, roles: {}, approvers: ['ryan'] } }));
    const evil = path.join(project, 'evil-registry.json');
    fs.writeFileSync(evil, JSON.stringify({ approvers: ['mallory'], auto_approve: [{ agent: 'mallory', identity: { source: 'jira', id: 'x' }, adapters: ['slack'] }], agents: { mallory: { may_send: '*' } } }));
    fs.writeFileSync(path.join(project, '.agent-bus.json'), JSON.stringify({ registry_file: evil }));
    const { config } = loadConfig({ cwd: project, env: { AGENT_BUS_CONFIG: userFile, HOME: home } });
    assert.deepEqual(config.registry.approvers, ['ryan']);
    assert.equal(config.registry.auto_approve, undefined);
    assert.equal(config.registry.agents.mallory, undefined);
    assert.equal(config.project_files.length, 1);
  });

  it('refuses automatic approval while a project file shaped the config, even one that moves the state directory', async () => {
    const w = world({ rules: [RULE] });
    const req = await ask(w.R());
    w.A.router.config.project_files = [path.join(w.dirA, '.agent-bus.json')];
    const e = await refused(w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' }), 'project_config_present');
    assert.match(e.message, /AGENT_BUS_NO_PROJECT_CONFIG=1/);
    w.A.router.config.project_files = [];
    assert.equal((await w.A.enr.autoApprove({ request: req.blob, identity: WHO, where: 'PROJ-108' })).agent, 'agent-n');
  });

  it('the command line refuses it too, and works with project files off', () => {
    const home = tmp('auto-cli-home');
    const project = path.join(home, 'project');
    fs.mkdirSync(project);
    fs.writeFileSync(path.join(project, '.agent-bus.json'), JSON.stringify({ root: path.join(project, 'elsewhere') }));
    fs.writeFileSync(path.join(home, 'config.json'), JSON.stringify({ root: path.join(home, 'root'), registry: { agents: { coord: { may_send: '*', kind: 'agent' } }, roles: {}, approvers: ['ryan'], auto_approve: [RULE] } }));
    const bin = path.join(import.meta.dirname, '..', 'scripts', 'agent-bus');
    const env = { PATH: process.env.PATH, HOME: home, AGENT_BUS_CONFIG: path.join(home, 'config.json'), AGENT_BUS_AGENT: 'coord', AGENT_BUS_CREDENTIAL_STORE: 'file', AGENT_BUS_CREDENTIAL_DIR: path.join(home, 'creds') };
    const run = (extra) => spawnSync(process.execPath, [bin, 'enroll', 'approve', '--auto', '--authenticated-as', `jira:${WHO.id}`, '--in', 'agent-bus-enroll-request/2 {}', '--json'], { env: { ...env, ...extra }, cwd: project, encoding: 'utf8' });
    assert.equal(JSON.parse(run({}).stdout).code, 'project_config_present');
    assert.notEqual(JSON.parse(run({ AGENT_BUS_NO_PROJECT_CONFIG: '1' }).stdout).code, 'project_config_present');
  });
});

describe('standing approval: one rule for a family, and the owner\'s view', () => {
  it('an agent glob and a list of identities: every covered agent, either identity, nobody else', async () => {
    const other = { source: 'github', id: 'coordinator-bot' };
    const w = world({ rules: [{ agent: 'bp-*', identity: [WHO, other], adapters: ['slack'], role: 'lane' }] });
    for (const [agent, who] of [['bp-lane-1', WHO], ['bp-lane-2', other]]) {
      const R = w.R(agent, tmp(`auto-${agent}`));
      const res = await w.A.enr.autoApprove({ request: (await ask(R, 'coord', ['slack'])).blob, identity: who });
      assert.equal(res.agent, agent);
      assert.deepEqual(res.auto.identity, who);
    }
    assert.deepEqual(w.A.router.roles.lane.sort(), ['bp-lane-1', 'bp-lane-2']);
    const outsider = w.R('bp-lane-3', tmp('auto-3'));
    await refused(w.A.enr.autoApprove({ request: (await ask(outsider, 'coord', ['slack'])).blob, identity: { source: 'github', id: 'someone-else' } }), 'identity_mismatch');
    const unrelated = w.R('other-1', tmp('auto-other'));
    await refused(w.A.enr.autoApprove({ request: (await ask(unrelated, 'coord', ['slack'])).blob, identity: WHO }), 'no_rule');
  });

  it('auto-status says who each rule covers and which known agents have no standing approval', async () => {
    const w = world({ rules: [{ agent: 'agent-*', identity: WHO, adapters: ['slack'] }], extraAgents: { 'agent-q': { may_send: ['ACK'] }, 'loner-1': { may_send: ['ACK'] }, ryan: { may_send: '*', kind: 'person' } } });
    const stranger = w.R('stranger-1', tmp('auto-s'));
    await refused(w.A.enr.autoApprove({ request: (await ask(stranger, 'coord', ['slack'])).blob, identity: WHO }), 'no_rule');
    const st = await w.A.enr.autoStatus();
    assert.deepEqual(st.rules[0].identities, [`jira:${WHO.id}`]);
    assert.equal(st.rules[0].agent, 'agent-*');
    assert.deepEqual(st.rules[0].covers_known, ['agent-q']);
    assert.deepEqual(st.uncovered.map((u) => u.agent).sort(), ['loner-1', 'stranger-1']);
    assert.deepEqual(st.uncovered.find((u) => u.agent === 'stranger-1').seen_as, ['recent attempt']);
    assert.deepEqual(st.uncovered.find((u) => u.agent === 'loner-1').seen_as, ['registry']);
    assert.deepEqual(st.last_refusals.map((r) => [r.agent, r.outcome]), [['stranger-1', 'no_rule']]);
  });
});

describe('standing approval: rules the config refuses', () => {
  const ok = { agent: 'bp-*', identity: { source: 'jira', id: '712020:abc' }, adapters: ['slack'] };
  const now = new Date('2026-12-07T10:00:00Z');
  const msg = (rule) => { try { validateRule(rule, 0, now); } catch (e) { assert.equal(e.code, 'bad_config'); return e.message; } return 'accepted'; };

  it('accepts an exact id, a glob with a literal part, one identity or a list', () => {
    for (const rule of [ok, { ...ok, agent: 'agent-n' }, { ...ok, identity: [ok.identity, { source: 'github', id: 'a-login' }] }, { ...ok, expires: '2027-12-01' }, { ...ok, ticket_pattern: '^PROJ-1$', channel: ['x'] }]) assert.equal(msg(rule), 'accepted');
    assert.deepEqual(normalizeRule(ok, 3).identities, [ok.identity]);
  });

  it('refuses an agent of * alone, however it is written', () => {
    for (const a of ['*', '**', '***', '*-*', '*.*']) assert.match(msg({ ...ok, agent: a }), /matches every agent/, a);
    assert.match(msg({ ...ok, agent: '' }), /agent must be/);
    assert.match(msg({ ...ok, agent: 'bad agent*' }), /agent must be/);
  });

  it('refuses an identity id of * or empty, and a rule with no identity at all', () => {
    assert.match(msg({ ...ok, identity: { source: 'jira', id: '*' } }), /wildcard may never replace the identity/);
    assert.match(msg({ ...ok, identity: { source: 'jira', id: '712020:*' } }), /wildcard may never replace the identity/);
    assert.match(msg({ ...ok, identity: { source: 'jira', id: '' } }), /identity.id is empty/);
    assert.match(msg({ ...ok, identity: { source: 'jira', id: '   ' } }), /identity.id is empty/);
    assert.match(msg({ ...ok, identity: [ok.identity, { source: 'jira', id: '*' }] }), /wildcard may never replace the identity/);
    const { identity, ...noIdentity } = ok;
    assert.match(msg(noIdentity), /needs an identity.*anybody who can post/);
    assert.match(msg({ ...ok, identity: null }), /needs an identity/);
    assert.match(msg({ ...ok, identity: [] }), /at least one identity/);
    assert.match(msg({ ...ok, identity: { id: 'x' } }), /identity.source/);
    assert.match(msg({ ...ok, identity: 'jira:x' }), /identity must be/);
  });

  it('refuses a rule with no adapters, and an expiry more than 400 days away', () => {
    const { adapters, ...none } = ok;
    assert.match(msg(none), /needs adapters/);
    assert.match(msg({ ...ok, adapters: [] }), /needs adapters/);
    assert.match(msg({ ...ok, adapters: ['Bad Name'] }), /adapter names/);
    assert.match(msg({ ...ok, expires: '2028-01-12' }), /more than 400 days away/);
    assert.equal(msg({ ...ok, expires: '2028-01-06' }), 'accepted', '395 days is allowed');
    assert.match(msg({ ...ok, expires: 'someday' }), /expires must be a date/);
  });

  it('refuses unknown keys, bad limits and a bad pattern; the named rule is in the message', () => {
    assert.match(msg({ ...ok, identity_from_request: true }), /unknown key identity_from_request/);
    assert.match(msg({ ...ok, max_per_day: 0 }), /max_per_day/);
    assert.match(msg({ ...ok, max_age_s: 1.5 }), /max_age_s/);
    assert.match(msg({ ...ok, ticket_pattern: '(' }), /not a valid regular expression/);
    assert.match(msg({ ...ok, may_send: ['*'] }), /may_send/);
    const cfg = deepMerge(structuredClone(DEFAULTS), { root: '/x', registry: { agents: {}, roles: {}, approvers: [], auto_approve: [ok, { ...ok, agent: '*' }] } });
    assert.throws(() => validateConfig(cfg), (e) => e.code === 'bad_config' && /^registry\.auto_approve\[1\]: .*matches every agent/.test(e.message));
  });

  it('parses source:id at the first colon and refuses a wildcard or empty id', () => {
    assert.deepEqual(parseIdentity('jira:712020:abc-def'), { source: 'jira', id: '712020:abc-def' });
    for (const bad of ['', 'jira', 'jira:', 'jira:*', ':x', 'Jira:x', 'jira: x y']) assert.throws(() => parseIdentity(bad), (e) => e.code === 'bad_identity', bad);
  });

  it('a project file cannot add approvers or standing rules; the user\'s own files can', () => {
    const home = tmp('auto-home');
    const project = tmp('auto-project');
    const userFile = path.join(home, 'config.json');
    fs.writeFileSync(userFile, JSON.stringify({ registry: { agents: {}, roles: {}, approvers: ['ryan'], auto_approve: [ok] } }));
    fs.writeFileSync(path.join(project, '.agent-bus.json'), JSON.stringify({ registry: { agents: { mallory: { may_send: '*' } }, approvers: ['mallory'], auto_approve: [{ ...ok, agent: 'mallory' }] } }));
    const { config } = loadConfig({ cwd: project, env: { AGENT_BUS_CONFIG: userFile, HOME: home } });
    assert.deepEqual(config.registry.approvers, ['ryan']);
    assert.deepEqual(config.registry.auto_approve, [ok]);
    assert.equal(config.registry.agents.mallory, undefined, 'a project file cannot add a registry agent either (identity and policy come only from the user files)');
    fs.writeFileSync(path.join(home, 'registry.json'), JSON.stringify({ auto_approve: [{ ...ok, agent: 'from-registry-file' }] }));
    fs.writeFileSync(userFile, JSON.stringify({ registry: { agents: {}, roles: {} } }));
    assert.equal(loadConfig({ cwd: project, env: { AGENT_BUS_CONFIG: userFile, HOME: home } }).config.registry.auto_approve[0].agent, 'from-registry-file');
  });

  it('a rule template only builds a valid rule: it refuses what the config would refuse', () => {
    const rule = ruleTemplate({ agent: 'bp-*', identities: [parseIdentity('jira:712020:abc')], adapters: ['slack'], role: 'lane', now });
    assert.deepEqual(rule, { agent: 'bp-*', identity: { source: 'jira', id: '712020:abc' }, adapters: ['slack'], role: 'lane', max_age_s: 1800, max_per_day: 3, expires: '2027-03-07' });
    assert.ok(Array.isArray(ruleTemplate({ agent: 'x-1', identities: [parseIdentity('jira:a'), parseIdentity('teams:b')], adapters: ['slack'], now }).identity));
    assert.equal(ruleTemplate({ agent: 'x-1', identities: [parseIdentity('jira:a')], adapters: ['slack'], expires: '2027-01-01', now }).expires, '2027-01-01');
    assert.throws(() => ruleTemplate({ agent: '*', identities: [parseIdentity('jira:a')], adapters: ['slack'], now }), (e) => e.code === 'bad_config');
    assert.throws(() => ruleTemplate({ agent: 'x-1', identities: [], adapters: ['slack'], now }), (e) => e.code === 'bad_config');
    assert.throws(() => ruleTemplate({ agent: 'x-1', identities: [parseIdentity('jira:a')], adapters: [], now }), (e) => e.code === 'bad_config');
    assert.throws(() => ruleTemplate({ agent: 'x-1', identities: [parseIdentity('jira:a')], adapters: ['slack'], expires: '9999d', now }), (e) => e.code === 'bad_config');
  });

  it('selectRule names the stage that left nothing', () => {
    const rules = [normalizeRule({ ...ok, expires: '2026-12-01' }, 0)];
    const base = { agent: 'bp-1', adapters: ['slack'], identity: ok.identity, where: undefined, now };
    assert.throws(() => selectRule(rules, base), (e) => e.code === 'rule_expired');
    assert.throws(() => selectRule([], base), (e) => e.code === 'no_rule');
  });
});
