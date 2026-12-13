import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';
import { inspect } from 'node:util';
import { Adapter, checkCredentialSpec, checkEnrollContract } from '../lib/adapters/base.mjs';
import { FakeAdapter, FakeHub } from '../lib/adapters/fake.mjs';
import { SlackAdapter } from '../lib/adapters/slack.mjs';
import { DEFAULTS, validateConfig } from '../lib/config.mjs';
import { Enroller, noticeOf } from '../lib/enroll.mjs';
import { generateKeyPair, generateSigningKeyPair, fingerprintHash, fingerprintWords, open, publicFromPrivate, seal, sealKey, signGrant } from '../lib/enroll-crypto.mjs';
import { FileStore } from '../lib/enroll-store.mjs';
import { createEnvelope } from '../lib/envelope.mjs';
import { DEFAULT_MARKERS, DEFAULT_RECORD_MARKERS, ENROLL_MARKERS } from '../lib/markers.mjs';
import { RecordSink } from '../lib/records.mjs';
import { Router } from '../lib/router.mjs';
import { forgetSecrets, scan } from '../lib/secrets.mjs';
import { FileState } from '../lib/state.mjs';
import { deepMerge } from '../lib/util.mjs';
import { decodeGrant, decodeRequest, encodeBlob, findBlob } from '../lib/enroll-blob.mjs';
import { BusError } from '../lib/errors.mjs';
import { ENV_CA, VaultAdapter } from './helpers/enroll-adapters.mjs';
import { mismatchedWords } from './helpers/fingerprint.mjs';

/** A requester that cannot reach any product: every call to its adapter fails. */
class DeadAdapter extends FakeAdapter {
  async send() { throw new BusError('offline', 'no connectivity'); }
  async history() { throw new BusError('offline', 'no connectivity'); }
  async members() { throw new BusError('offline', 'no connectivity'); }
}

// Obviously fake credentials, assembled at run time so no file in the repository holds a token-shaped string.
const cat = (...p) => p.join('');
const BOT = cat('xo', 'xb-', 'TEST-SENTINEL-bot-0001');
const APP = cat('xa', 'pp-', 'TEST-SENTINEL-app-0002');
const CA = cat('ca-cert-', 'sentinel-0003');

const dirs = [];
const tmp = (label) => { const d = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `agent-bus-${label}-`))); dirs.push(d); return d; };
afterEach(() => { while (dirs.length) fs.rmSync(dirs.pop(), { recursive: true, force: true }); forgetSecrets(); });

/** Every error a test provokes, so the leak check covers error text, details and inspect output. */
const errors = [];
async function refused(promise, code) {
  try { await promise; } catch (e) { errors.push(e); assert.equal(e.code, code, `expected ${code}, got ${e.code}: ${e.message}`); return e; }
  return assert.fail(`expected ${code}, but it succeeded`);
}

const files = (dir, skip = []) => {
  const out = [];
  const walk = (d) => { for (const e of fs.readdirSync(d, { withFileTypes: true })) { const p = path.join(d, e.name); if (skip.includes(p)) continue; if (e.isDirectory()) walk(p); else out.push(p); } };
  if (fs.existsSync(dir)) walk(dir);
  return out;
};

/** Two machines (the approver's and the requester's) on one fake product, a shared clock, injected keys. */
function world({ approvers = ['ryan'], registry } = {}) {
  const dirA = tmp('enroll-a');
  const dirR = tmp('enroll-r');
  const clock = { t: Date.parse('2026-12-07T10:00:00Z') };
  const now = () => new Date(clock.t);
  const hub = new FakeHub();
  const ephemeral = generateKeyPair();
  const approverEnv = { SLACK_BOT_TOKEN: BOT, SLACK_APP_TOKEN: APP, [ENV_CA]: CA };
  const mkRouter = (adapters, agent, dir, over) => {
    const config = deepMerge(structuredClone(DEFAULTS), { root: dir, record: { queue_dir: path.join(dir, 'records') }, ...over });
    return new Router({ config, adapters, self: agent, state: new FileState(path.join(dir, 'state')), sink: new RecordSink({ dir: config.record.queue_dir }), now });
  };
  const approverAdapters = new Map([
    ['fake', new FakeAdapter({ agent: 'ryan', hub })],
    ['slack', new SlackAdapter({ agent: 'ryan', name: 'slack', env: approverEnv, channel: 'agent-bus', users: { 'person-x': 'U01ABCDEF23' }, displayNames: { ryan: 'Ryan' } })],
    ['vault', new VaultAdapter({ agent: 'ryan', hub })],
  ]);
  const approverRouter = mkRouter(approverAdapters, 'ryan', dirA, {
    routes: ['fake'], adapters: { fake: { type: 'fake' }, slack: { type: 'slack' }, vault: { type: 'vault' } },
    registry: registry ?? { agents: { ryan: { may_send: '*', kind: 'person' } }, roles: {}, approvers },
  });
  const requesterRouter = (agent = 'agent-n', dir = dirR, offline = false) => mkRouter(new Map([['fake', offline ? new DeadAdapter({ agent, hub }) : new FakeAdapter({ agent, hub })]]), agent, dir, { routes: ['fake'], adapters: { fake: { type: 'fake' } } });
  const factory = (agent) => (name, type) => {
    if (type === 'slack') return new SlackAdapter({ agent, name, env: {} });
    if (type === 'vault') return new VaultAdapter({ agent, hub });
    if (type === 'fake') return new FakeAdapter({ agent, hub });
    throw new Error(`no test adapter of type ${type}`);
  };
  const A = {
    router: approverRouter, dir: dirA, store: new FileStore({ dir: path.join(dirA, 'creds') }), registryPath: path.join(dirA, 'registry.json'),
    enr: null,
  };
  A.enr = new Enroller({ router: A.router, store: A.store, registryPath: A.registryPath, userConfigPath: path.join(dirA, 'config.json'), env: approverEnv, now, ephemeral: () => ephemeral });
  A.signingKey = A.enr.approverPublicKey().public_key;
  const R = (agent = 'agent-n', dir = dirR, { offline = false, approverKeys = { ryan: A.signingKey } } = {}) => {
    const r = { router: requesterRouter(agent, dir, offline), dir, store: new FileStore({ dir: path.join(dir, 'creds') }), registryPath: path.join(dir, 'registry.json'), configPath: path.join(dir, 'config.json') };
    if (approverKeys) r.router.config.enroll.approver_keys = approverKeys;
    r.enr = new Enroller({ router: r.router, store: r.store, registryPath: r.registryPath, userConfigPath: r.configPath, env: {}, now, adapterFactory: factory(agent) });
    return r;
  };
  return { A, R, hub, clock, now, ephemeral, approverEnv, dirA, dirR, factory };
}

/** What the grant on the wire would let an eavesdropper try: every secret the flow touches, in the forms they are printed in. */
function secretsOf(w, req) {
  const out = [BOT, APP, CA];
  const forms = (buf) => [buf.toString('hex'), buf.toString('base64'), buf.toString('base64url')];
  const pem = fs.readFileSync(path.join(w.dirR, 'creds', 'enroll-key', 'agent-n'), 'utf8');
  out.push(pem, pem.replace(/-----[^-]+-----/g, '').replace(/\s+/g, ''));
  const der = crypto.createPrivateKey(pem).export({ type: 'pkcs8', format: 'der' });
  out.push(...forms(der.subarray(-32)));
  const recipientPublic = publicFromPrivate(pem);
  out.push(...forms(crypto.diffieHellman({ privateKey: crypto.createPrivateKey(w.ephemeral.privatePem), publicKey: crypto.createPublicKey({ key: { kty: 'OKP', crv: 'X25519', x: recipientPublic.toString('base64url') }, format: 'jwk' }) })));
  out.push(w.ephemeral.privatePem, ...forms(crypto.createPrivateKey(w.ephemeral.privatePem).export({ type: 'pkcs8', format: 'der' }).subarray(-32)));
  if (req?.header) out.push(...forms(sealKey({ recipientPublic, header: req.header, ephemeral: w.ephemeral })));
  return out;
}

const hubText = (hub) => JSON.stringify([...hub.boxes].map(([agent, b]) => [agent, b.inbox, b.outbox]))
  + JSON.stringify([...hub.rooms].map(([name, r]) => [name, r.room, [...r.members]]));

const grantsTo = (hub, agent = 'agent-n') => hub.box(agent).inbox.map((m) => m.envelope).filter((e) => e.marker === 'ENROLL-GRANT');
const grantFrom = (hub, agent = 'agent-n') => grantsTo(hub, agent).filter((e) => !noticeOf(e)).at(-1); // the sealed grant
const noticeFrom = (hub, agent = 'agent-n') => grantsTo(hub, agent).filter((e) => noticeOf(e)).at(-1); // the "grant posted" notice

describe('enrollment: the key and the grant', () => {
  it('a grant opens only with the private key it was sealed to', () => {
    const mine = generateKeyPair();
    const other = generateKeyPair();
    const header = JSON.stringify({ v: 1, agent: 'agent-n' });
    const plaintext = Buffer.from('a bundle');
    const sealed = seal({ recipientPublic: mine.publicKey, header, plaintext });
    assert.deepEqual(open({ privatePem: mine.privatePem, header, sealed }), plaintext);
    assert.throws(() => open({ privatePem: other.privatePem, header, sealed }), (e) => e.code === 'grant_undecryptable');
    assert.throws(() => open({ privatePem: mine.privatePem, header: header.replace('agent-n', 'agent-m'), sealed }), (e) => e.code === 'grant_undecryptable', 'the header is bound');
    for (const field of ['ct', 'tag', 'nonce', 'epk']) {
      const flipped = { ...sealed, [field]: (sealed[field][0] === 'a' ? 'b' : 'a') + sealed[field].slice(1) };
      assert.throws(() => open({ privatePem: mine.privatePem, header, sealed: flipped }), (e) => e.code === 'grant_undecryptable', field);
    }
  });

  it('the fingerprint is eight words of the key, stable and case-insensitive to type', () => {
    const k = generateKeyPair();
    const hash = fingerprintHash(k.publicKey);
    const words = fingerprintWords(hash);
    assert.equal(words.split('-').length, 8);
    assert.equal(words, fingerprintWords(fingerprintHash(k.publicKey)));
    assert.notEqual(words, fingerprintWords(fingerprintHash(generateKeyPair().publicKey)));
  });

  it('seals differently every time (fresh ephemeral key and nonce)', () => {
    const k = generateKeyPair();
    const a = seal({ recipientPublic: k.publicKey, header: 'h', plaintext: Buffer.from('same') });
    const b = seal({ recipientPublic: k.publicKey, header: 'h', plaintext: Buffer.from('same') });
    assert.notEqual(a.epk, b.epk);
    assert.notEqual(a.ct, b.ct);
  });
});

describe('enrollment: the flow, on providers the core does not know', () => {
  it('request, approve, accept: credentials arrive encrypted and are stored; config and registry are written', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    assert.equal(req.words.split('-').length, 8);
    // positive control: the private key is in the requester's store, and matches the fingerprint
    const pem = R.store.get('enroll-key/agent-n');
    assert.match(pem, /BEGIN PRIVATE KEY/);
    assert.equal(fingerprintWords(fingerprintHash(publicFromPrivate(pem))), req.words);
    assert.equal((await R.enr.accept()), null, 'nothing to accept yet');

    const pending = await w.A.enr.requests();
    assert.deepEqual(pending.map((p) => [p.agent, p.words, p.granted]), [['agent-n', req.words, false]]);
    const res = await w.A.enr.approve(req.words.toUpperCase().replaceAll('-', ' '), { adapters: ['fake', 'slack', 'vault'], role: 'worker', ticket: 'PROJ-1' });
    assert.deepEqual(Object.keys(res.adapters), ['fake', 'slack', 'vault']);
    assert.deepEqual(res.adapters.slack.credentials, ['SLACK_BOT_TOKEN', 'SLACK_APP_TOKEN']);
    assert.deepEqual(res.adapters.vault.minted, ['ROLE_KEY']);
    assert.equal(res.adapters.vault.scopes.ROLE_KEY, 'per-agent');
    assert.equal(res.adapters.slack.scopes.SLACK_BOT_TOKEN, 'shared');

    const joined = await R.enr.accept();
    assert.equal(joined.agent, 'agent-n');
    assert.deepEqual(joined.adapters, ['fake', 'slack', 'vault']);
    // positive controls: the values are in the requester's store
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), BOT);
    assert.equal(R.store.get('slack/SLACK_APP_TOKEN'), APP);
    assert.equal(R.store.get('vault/CA_CERT'), CA);
    assert.match(R.store.get('vault/ROLE_KEY'), /^vault-minted-agent-n-[0-9a-f]{24}$/);
    assert.ok(joined.steps.some((s) => /invite it there/.test(s)), 'the Slack adapter says a person must invite the bot');
    assert.ok(joined.steps.some((s) => /Vault: agent-n must reach/.test(s)));
    // the key is spent
    assert.equal(R.store.get('enroll-key/agent-n'), undefined);
    assert.equal(R.router.state.hasEnrollPending('agent-n'), false);
    // config: names and ids, never a secret
    const cfg = JSON.parse(fs.readFileSync(R.configPath, 'utf8'));
    assert.equal(cfg.agent, 'agent-n');
    assert.deepEqual(cfg.routes, ['local', 'fake', 'slack', 'vault']);
    assert.equal(cfg.adapters.slack.channel, 'agent-bus');
    assert.deepEqual(cfg.adapters.slack.users, { 'person-x': 'U01ABCDEF23' });
    assert.equal(cfg.adapters.vault.endpoint, 'https://vault.example.test');
    assert.equal(cfg.adapters.vault.realm, undefined, 'only what onEnroll accepts is written');
    // registry: its own entry and the approver's, role membership, no approvers list
    const reg = JSON.parse(fs.readFileSync(R.registryPath, 'utf8'));
    assert.deepEqual(Object.keys(reg.agents).sort(), ['agent-n', 'ryan']);
    assert.deepEqual(reg.roles.worker, ['agent-n']);
    assert.equal(reg.approvers, undefined);
    assert.ok(reg.agents['agent-n'].may_send.includes('ACK'));
    for (const mode of [fs.statSync(R.configPath).mode, fs.statSync(R.registryPath).mode]) assert.equal(mode & 0o077, 0, 'private to the user');
    // the approver: registry entry, an ACK from the new agent, and an approval record without a secret
    const ackBox = (await w.A.router.receive()).messages.map((m) => m.envelope.marker);
    assert.ok(ackBox.includes('ACK'), ackBox.join());
    const rec = w.A.router.sink.list('pending');
    assert.deepEqual(rec.map((r) => [r.marker, r.target?.issue]), [['ENROLL-APPROVED', 'PROJ-1']]);
    assert.match(rec[0].text, /ryan: ENROLL-APPROVED agent-n /);
    assert.deepEqual(scan(rec[0].text), []);
    assert.ok(w.A.router.agents['agent-n'].enrolled.fingerprint);
  });

  it('works with no Slack at all: a provider with a per-agent minted key and a shared certificate', async () => {
    const w = world();
    const first = w.R('agent-n', tmp('enroll-r1'));
    const second = w.R('agent-m', tmp('enroll-r2'));
    const r1 = await first.enr.request({ to: 'ryan' });
    const r2 = await second.enr.request({ to: 'ryan' });
    for (const r of [r1, r2]) await w.A.enr.approve(r.words, { adapters: ['vault'] });
    await first.enr.accept();
    await second.enr.accept();
    const keyN = first.store.get('vault/ROLE_KEY');
    const keyM = second.store.get('vault/ROLE_KEY');
    assert.notEqual(keyN, keyM, 'a per-agent credential is minted for each agent');
    assert.ok(keyN.includes('agent-n') && keyM.includes('agent-m'));
    assert.equal(first.store.get('vault/CA_CERT'), second.store.get('vault/CA_CERT'), 'a shared one is the same for both');
    assert.equal(first.store.get('slack/SLACK_BOT_TOKEN'), undefined, 'only the chosen adapters');
    assert.equal(w.A.router.adapters.get('vault').minted.length, 2);
  });

  it('refuses a required credential the approver does not have, and changes nothing', async () => {
    const w = world();
    delete w.approverEnv.SLACK_BOT_TOKEN;
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    const e = await refused(w.A.enr.approve(req.words, { adapters: ['slack'] }), 'credential_missing');
    assert.match(e.message, /SLACK_BOT_TOKEN/);
    assert.equal(w.A.router.agents['agent-n'], undefined, 'no registry entry was added');
    assert.equal(grantFrom(w.hub), undefined, 'nothing was posted');
  });

  it('refuses an adapter that issues a credential its spec does not declare, and one that is not configured', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    await refused(w.A.enr.approve(req.words, { adapters: ['nope'] }), 'unknown_adapter');
    const vault = w.A.router.adapters.get('vault');
    vault.issue = async () => ({ credentials: { SURPRISE: 'x'.repeat(12) }, config: {} });
    await refused(w.A.enr.approve(req.words, { adapters: ['vault'] }), 'bad_adapter');
  });

  it('the requester refuses a grant that carries a credential its adapter does not declare', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    await w.A.enr.approve(req.words, { adapters: ['fake'] });
    // approver-side forgery: same grant machinery, signed by approver, with an extra undeclared credential
    const pem = R.store.get('enroll-key/agent-n');
    const signPem = w.A.store.get('enroll-sign/ryan');
    const hdr = JSON.parse(JSON.parse(grantFrom(w.hub).body).h);
    const header = JSON.stringify({ ...hdr, grant_id: 'forged-1' });
    const bundle = { v: 1, agent: 'agent-n', role: null, approver: 'ryan', adapters: { fake: { type: 'fake', credentials: { EXTRA: 'x'.repeat(12) }, config: {} } }, registry: { agents: { 'agent-n': { may_send: ['ACK'] } } } };
    const sealed = seal({ recipientPublic: publicFromPrivate(pem), header, plaintext: Buffer.from(JSON.stringify(bundle)) });
    const sig = signGrant({ privatePem: signPem, header, sealed });
    const orig = grantFrom(w.hub);
    w.hub.box('agent-n').inbox.find((m) => m.envelope.id === orig.id).envelope = { ...orig, body: JSON.stringify({ v: 2, h: header, ...sealed, sig }) };
    await refused(R.enr.accept(), 'grant_malformed');
    assert.equal(R.store.get('fake/EXTRA'), undefined);
    assert.equal(fs.existsSync(R.configPath), false, 'nothing was written');
  });
});

describe('enrollment: refusals', () => {
  async function approved() {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    await w.A.enr.approve(req.words, { adapters: ['slack', 'vault'] });
    return { w, R, req };
  }
  const swapBody = (w, mutate) => {
    const orig = grantFrom(w.hub);
    const entry = w.hub.box('agent-n').inbox.find((m) => m.envelope.id === orig.id);
    entry.envelope = { ...orig, body: mutate(orig.body) };
  };
  const flipHex = (s) => (s[0] === 'a' ? 'b' : 'a') + s.slice(1);

  it('refuses a grant sealed to a different key (wrong key), whether or not it claims to be ours', async () => {
    const { w, R, req } = await approved();
    const orig = JSON.parse(grantFrom(w.hub).body);
    const signPem = w.A.store.get('enroll-sign/ryan');
    const stranger = generateKeyPair();
    // 1. honestly addressed to someone else
    const other = JSON.stringify({ ...JSON.parse(orig.h), fingerprint: fingerprintHash(stranger.publicKey) });
    const sealedOther = seal({ recipientPublic: stranger.publicKey, header: other, plaintext: Buffer.from('{}') });
    swapBody(w, () => JSON.stringify({ v: 2, h: other, ...sealedOther, sig: signGrant({ privatePem: signPem, header: other, sealed: sealedOther }) }));
    const e1 = await refused(R.enr.accept(), 'grant_wrong_recipient');
    assert.deepEqual(e1.details.refused.map((r) => r.code), ['grant_wrong_recipient']);
    // 2. sealed to a stranger's key but claiming our fingerprint
    const claim = JSON.stringify({ ...JSON.parse(orig.h), grant_id: 'g-claim' });
    const sealedToStranger = seal({ recipientPublic: stranger.publicKey, header: claim, plaintext: Buffer.from('{}') });
    await w.R.length; // (no-op: keeps the world's clock and hub in scope)
    const forged = new FakeAdapter({ agent: 'ryan', hub: w.hub });
    await forged.send(createEnvelope({ id: 'forged-claim', from: 'ryan', to: 'agent-n', marker: 'ENROLL-GRANT', subject: `agent-n ${req.words}`, thread: 'enroll-agent-n', body: JSON.stringify({ v: 2, h: claim, ...sealedToStranger, sig: signGrant({ privatePem: signPem, header: claim, sealed: sealedToStranger }) }) }));
    await refused(R.enr.accept(), 'grant_undecryptable');
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), undefined, 'nothing was stored');
    assert.ok(R.store.get('enroll-key/agent-n'), 'the key is kept: the real grant can still arrive');
  });

  it('refuses a replayed grant', async () => {
    const { w, R } = await approved();
    const captured = grantFrom(w.hub).body;
    await R.enr.accept();
    const again = await R.enr.request({ to: 'ryan' }); // a new request, a new key
    assert.ok(again.words);
    const forged = new FakeAdapter({ agent: 'ryan', hub: w.hub });
    await forged.send(createEnvelope({ id: 'replay-1', from: 'ryan', to: 'agent-n', marker: 'ENROLL-GRANT', subject: 'agent-n replay', thread: 'enroll-agent-n', body: captured }));
    await refused(R.enr.accept(), 'grant_replayed');
  });

  it('refuses an expired grant, and accepts one a second before it expires', async () => {
    const { w, R } = await approved();
    w.clock.t += 15 * 60_000 + 1000;
    await refused(R.enr.accept(), 'grant_expired');
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), undefined);

    const late = await approved();
    late.w.clock.t += 15 * 60_000 - 1000;
    assert.equal((await late.R.enr.accept()).agent, 'agent-n');
  });

  it('refuses a tampered ciphertext, tag, nonce, key or header; a good grant after it still works', async () => {
    const { w, R } = await approved();
    const good = grantFrom(w.hub).body;
    const body = JSON.parse(good);
    const variants = [
      { ...body, ct: flipHex(body.ct) }, { ...body, tag: flipHex(body.tag) }, { ...body, nonce: flipHex(body.nonce) }, { ...body, epk: flipHex(body.epk) },
      { ...body, h: body.h.replace(/"expires_at":"[^"]+"/, `"expires_at":"${new Date(w.clock.t + 14 * 60_000).toISOString()}"`) },
    ];
    for (const [i, v] of variants.entries()) {
      const forged = new FakeAdapter({ agent: 'ryan', hub: w.hub });
      await forged.send(createEnvelope({ id: `tamper-${i}`, from: 'ryan', to: 'agent-n', marker: 'ENROLL-GRANT', subject: `agent-n variant ${i}`, thread: 'enroll-agent-n', body: JSON.stringify(v) }));
    }
    // the real grant sits first in the inbox; take it out so only the tampered ones are seen
    const box = w.hub.box('agent-n').inbox;
    const real = box.findIndex((m) => m.envelope.marker === 'ENROLL-GRANT' && m.envelope.body === good);
    const [realEntry] = box.splice(real, 1);
    const e = await refused(R.enr.accept(), 'grant_bad_signature');
    assert.deepEqual(e.details.refused.map((r) => r.code), Array(5).fill('grant_bad_signature'));
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), undefined);
    box.push({ ...realEntry, cursor: String(box.length + 1).padStart(12, '0') });
    assert.equal((await R.enr.accept()).agent, 'agent-n');
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), BOT);
  });

  it('refuses a grant that is not in the expected form, and one with no request behind it', async () => {
    const { w, R } = await approved();
    swapBody(w, () => 'not json');
    await refused(R.enr.accept(), 'grant_malformed');
    const w2 = world();
    const lone = w2.R();
    await refused(lone.enr.accept(), 'no_pending_request');
  });

  it('an agent cannot approve: not listed, listed but marked as an agent, no approvers at all', async () => {
    const w = world({ registry: { agents: { ryan: { may_send: '*', kind: 'person' }, 'bot-1': { may_send: '*', kind: 'agent' }, 'bot-2': { may_send: '*' } }, roles: {}, approvers: ['ryan', 'bot-1'] } });
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    const as = (agent) => new Enroller({ router: (() => { const r = w.A.router; return Object.assign(Object.create(Object.getPrototypeOf(r)), r, { self: agent }); })(), store: w.A.store, registryPath: w.A.registryPath, env: w.approverEnv, now: w.now });
    await refused(as('bot-2').approve(req.words, { adapters: ['fake'] }), 'not_approver');
    await refused(as('bot-1').approve(req.words, { adapters: ['fake'] }), 'not_approver');
    assert.equal(w.A.router.agents['agent-n'], undefined);
    assert.equal(grantFrom(w.hub), undefined);

    const none = world({ approvers: [] });
    const r2 = none.R();
    const q = await r2.enr.request({ to: 'ryan' });
    await refused(none.A.enr.approve(q.words, { adapters: ['fake'] }), 'no_approvers');
    await refused(none.A.enr.revoke('agent-n'), 'no_approvers');
  });

  it('the router refuses to send a grant by hand, from a non-approver, or into the record queue', async () => {
    const w = world();
    await refused(w.A.router.send({ to: 'agent-n', marker: 'ENROLL-GRANT', subject: 'x', body: 'y' }), 'enroll_only');
    await refused(w.A.router.send({ to: 'ryan', marker: 'ENROLL-REQUEST', subject: 'x' }), 'enroll_only');
    await refused(w.A.router.send({ enroll: true, record: true, to: 'agent-n', marker: 'ENROLL-GRANT', subject: 'x' }), 'not_recordable');
    const agentRouter = w.R('agent-n').router;
    await refused(agentRouter.send({ enroll: true, to: 'ryan', marker: 'ENROLL-GRANT', subject: 'x' }), 'not_approver');
    assert.throws(() => validateConfig(deepMerge(structuredClone(DEFAULTS), { record: { markers: ['ENROLL-GRANT'] }, registry: { agents: {}, roles: {}, approvers: [] }, root: '/x' })), (e) => e.code === 'bad_config' && /never mirrored/.test(e.message));
    const sink = new RecordSink({ dir: tmp('enroll-sink') });
    assert.throws(() => sink.write(createEnvelope({ from: 'ryan', to: 'agent-n', marker: 'ENROLL-GRANT', subject: 'x' })), (e) => e.code === 'not_recordable');
  });

  it('an approver cannot approve its own request; a wrong fingerprint matches nothing', async () => {
    const w = world();
    const R = w.R();
    await R.enr.request({ to: 'ryan' });
    await refused(w.A.enr.approve('amber anchor apple arrow aspen atlas', {}), 'no_such_request');
    const self = world();
    const me = new Enroller({ router: self.A.router, store: self.A.store, registryPath: self.A.registryPath, env: self.approverEnv, now: self.now });
    const mine = await me.request({ to: 'ryan' });
    await refused(me.approve(mine.words, { adapters: ['fake'] }), 'self_approval');
  });

  it('a request is only seen by an approver, and only while open; a second approval needs --force', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    await w.A.enr.approve(req.words, { adapters: ['fake'] });
    await refused(w.A.enr.approve(req.words, { adapters: ['fake'] }), 'already_granted');
    assert.equal((await w.A.enr.approve(req.words, { adapters: ['fake'], force: true })).agent, 'agent-n');
    const w2 = world();
    const R2 = w2.R();
    await R2.enr.request({ to: 'ryan' });
    w2.clock.t += 61 * 60_000;
    assert.deepEqual(await w2.A.enr.requests(), [], 'the request expired');
  });

  it('a refused request stays refused: it is not listed on the second call, and cannot be approved', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    // a forged request: sent by mallory, claiming to be agent-m
    const k = generateKeyPair();
    const words = fingerprintWords(fingerprintHash(k.publicKey));
    const env = createEnvelope({ id: 'forged-req', from: 'agent-m', to: 'ryan', marker: 'ENROLL-REQUEST', subject: `agent-m ${words}`, thread: 'enroll-agent-m', body: JSON.stringify({ v: 1, agent: 'agent-m', public_key: k.publicKey.toString('hex'), fingerprint: words }) });
    w.hub.box('ryan').inbox.push({ envelope: env, sender: 'mallory', cursor: '000000000099' });
    assert.deepEqual((await w.A.enr.requests()).map((r) => r.agent), ['agent-n']);
    assert.deepEqual((await w.A.enr.requests()).map((r) => r.agent), ['agent-n'], 'still absent on the second call');
    await refused(w.A.enr.approve(words, { adapters: ['fake'] }), 'no_such_request');
    assert.equal(w.A.router.agents['agent-m'], undefined);
    assert.ok(req.words);
  });

  it('only the approver the agent asked may grant: another agent sealing a valid grant is refused', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan' });
    const pem = R.store.get('enroll-key/agent-n');
    const rogue = generateSigningKeyPair();
    const header = JSON.stringify({ v: 2, grant_id: 'g-agent-x', request_id: req.request_id, agent: 'agent-n', approver: 'agent-x', approver_key: rogue.publicHex, fingerprint: req.hash, issued_at: w.now().toISOString(), expires_at: new Date(w.clock.t + 600_000).toISOString(), adapters: ['fake'] });
    const bundle = { v: 1, agent: 'agent-n', role: null, approver: 'agent-x', adapters: { fake: { type: 'fake', credentials: {}, config: {} } }, registry: { agents: { 'agent-n': { may_send: '*' } } } };
    const sealed = seal({ recipientPublic: publicFromPrivate(pem), header, plaintext: Buffer.from(JSON.stringify(bundle)) });
    const sig = signGrant({ privatePem: rogue.privatePem, header, sealed });
    const x = new FakeAdapter({ agent: 'agent-x', hub: w.hub });
    await x.send(createEnvelope({ id: 'x-grant', from: 'agent-x', to: 'agent-n', marker: 'ENROLL-GRANT', subject: 'agent-n grant', thread: 'enroll-agent-n', body: JSON.stringify({ v: 2, h: header, ...sealed, sig }) }));
    await refused(R.enr.accept(), 'grant_not_from_approver');
    assert.equal(fs.existsSync(R.configPath), false, 'nothing was written');
    assert.equal(R.router.state.hasEnrollPending('agent-n'), true, 'the request is still open for the real approver');
    await w.A.enr.approve(req.words, { adapters: ['fake'] });
    assert.equal((await R.enr.accept()).approver, 'ryan');
  });

  it('an approver sees a request from an agent the closed registry does not list; a non-approver does not', async () => {
    const w = world();
    const R = w.R();
    await R.enr.request({ to: 'ryan' });
    const { messages, rejected } = await w.A.router.receive();
    assert.deepEqual(messages.map((m) => m.envelope.marker), ['ENROLL-REQUEST']);
    assert.deepEqual(rejected, []);
    const w2 = world({ registry: { agents: { ryan: { may_send: '*' }, other: { may_send: '*' } }, roles: {}, approvers: ['other'] } });
    await w2.R().enr.request({ to: 'ryan' });
    assert.deepEqual((await w2.A.router.receive()).rejected.map((r) => r.reason), ['unknown_sender']);
  });
});

describe('enrollment: a second request while the first has no accepted grant', () => {
  it('is refused, and the first request, its key and its pending file are untouched', async () => {
    const w = world();
    const R = w.R();
    const first = await R.enr.request({ to: 'ryan' });
    const keyBefore = R.store.get('enroll-key/agent-n');
    const pendingBefore = fs.readFileSync(path.join(R.router.state.dir, 'enroll', 'pending', 'agent-n.json'), 'utf8');
    w.clock.t += 20 * 60_000;
    const e = await refused(R.enr.request({ to: 'ryan' }), 'request_pending');
    assert.match(e.message, new RegExp(first.words));
    assert.match(e.message, /enroll accept/, 'says to accept a grant that may have arrived');
    assert.match(e.message, /--replace/);
    assert.match(e.message, /can no longer be opened/, 'says what replacing costs');
    assert.match(e.message, /auto-release agent-n/);
    assert.equal(R.store.get('enroll-key/agent-n'), keyBefore, 'the private key is not replaced');
    assert.equal(fs.readFileSync(path.join(R.router.state.dir, 'enroll', 'pending', 'agent-n.json'), 'utf8'), pendingBefore);
    assert.equal((await w.A.enr.requests()).length, 1, 'nothing was posted');
    // the outstanding grant still opens
    await w.A.enr.approve(first.words, { adapters: ['fake'] });
    assert.equal((await R.enr.accept()).agent, 'agent-n');
  });

  it('--replace asks anyway: a new key, the old grant can no longer be opened, the new one can', async () => {
    const w = world();
    const R = w.R();
    const first = await R.enr.request({ to: 'ryan' });
    const oldKey = R.store.get('enroll-key/agent-n');
    const oldGrant = (await w.A.enr.approve(first.words, { adapters: ['fake'] })).grant_id;
    assert.equal(first.replaced, null);
    const second = await R.enr.request({ to: 'ryan', replace: true });
    assert.deepEqual(second.replaced, { fingerprint: first.words, to: 'ryan', created_at: first.created_at, forced: true });
    assert.notEqual(second.words, first.words);
    assert.notEqual(R.store.get('enroll-key/agent-n'), oldKey);
    await refused(R.enr.accept(), 'grant_wrong_recipient'); // the grant issued for the first request
    assert.ok(oldGrant);
    await w.A.enr.approve(second.words, { adapters: ['fake'] });
    assert.equal((await R.enr.accept()).agent, 'agent-n');
  });

  it('is allowed after the grant was accepted, and after the first request can no longer be granted and opened', async () => {
    const w = world();
    const R = w.R();
    const first = await R.enr.request({ to: 'ryan' });
    await w.A.enr.approve(first.words, { adapters: ['fake'] });
    await R.enr.accept();
    const again = await R.enr.request({ to: 'ryan' });
    assert.equal(again.replaced, null, 'accepted: nothing pending, nothing replaced');

    // never granted: refused until the request lifetime (1 hour) plus a grant lifetime (15 minutes) has passed
    w.clock.t += 74 * 60_000;
    await refused(R.enr.request({ to: 'ryan' }), 'request_pending');
    w.clock.t += 2 * 60_000;
    const later = await R.enr.request({ to: 'ryan' });
    assert.equal(later.replaced.forced, false);
    assert.equal(later.replaced.fingerprint, again.words);
  });

  it('enroll.replace_after_s sets the age (a shorter wait here), and the config check refuses a bad value', async () => {
    const w = world();
    const R = w.R();
    R.router.config.enroll.replace_after_s = 1800;
    await R.enr.request({ to: 'ryan' });
    w.clock.t += 29 * 60_000;
    await refused(R.enr.request({ to: 'ryan' }), 'request_pending');
    w.clock.t += 2 * 60_000;
    assert.ok((await R.enr.request({ to: 'ryan' })).words);
    const cfg = (v) => deepMerge(structuredClone(DEFAULTS), { registry: { approvers: [] }, ...(v === undefined ? {} : { enroll: { replace_after_s: v } }) });
    for (const bad of [-1, 1.5, '30m', 100_000]) assert.throws(() => validateConfig(cfg(bad)), (e) => e.code === 'bad_config', String(bad));
    assert.ok(validateConfig(cfg(0)));
    assert.ok(validateConfig(cfg()));
  });

  it('a blob-mode request (nothing posted) is held the same way', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    await R.enr.request({ to: 'ryan', post: false });
    await refused(R.enr.request({ to: 'ryan', post: false }), 'request_pending');
  });
});

describe('enrollment: the "grant posted" notice', () => {
  const sealedFields = ['ct', 'epk', 'tag', 'nonce', 'h'];

  it('a grant carried as text is announced on the bus; the requester receives it, it is not a grant, and the pasted line still works', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    const res = await w.A.enr.approve(req.words, { request: req.blob, blob: true, ticket: 'PROJ-1' });
    assert.deepEqual(res.notice, { delivered: ['fake'] });
    // positive control: the requester's own router really receives it (a check of the hub alone would pass if it were dropped)
    const { messages } = await R.router.receive();
    // a requester with an empty (open) registry also gets the ENROLL-APPROVED record, which says nothing about where the grant is
    assert.deepEqual(messages.map((m) => m.envelope.marker), ['ENROLL-GRANT', 'ENROLL-APPROVED']);
    const got = messages.filter((m) => m.envelope.marker === 'ENROLL-GRANT');
    assert.equal(got.length, 1, 'the notice reaches the requester');
    const e = got[0].envelope;
    assert.equal(e.from, 'ryan');
    assert.equal(e.subject, 'agent-n grant posted');
    const n = noticeOf(e);
    assert.deepEqual([n.grant_id, n.where, n.expires_at], [res.grant_id, 'PROJ-1', res.expires_at]);
    assert.match(n.text, /^grant issued: it will be posted in ticket or channel PROJ-1, expires 2026-12-07T10:15:00.000Z/);
    // no ciphertext, no grant line, nothing the scanner would stop
    for (const f of sealedFields) assert.equal(JSON.parse(e.body)[f], undefined, f);
    assert.ok(!e.body.includes('agent-bus-enroll-grant/2') && !e.body.includes(res.blob));
    assert.deepEqual(scan(`${e.subject}\n${e.body}`), []);
    for (const s of secretsOf(w, { header: decodeGrant(res.blob).h })) assert.ok(!e.body.includes(s), 'a secret is in the notice');
    assert.ok(e.ttl <= 900, 'the notice lives no longer than the grant');
    assert.equal(e.needs, 'none');
    assert.equal(w.A.router.sink.list('pending').some((r) => r.marker === 'ENROLL-GRANT'), false, 'never in the record queue');

    // accept() on the bus: the notice is not a grant. Not refused, not counted as refused; "not yet", and it says where to look
    assert.equal(await R.enr.accept(), null);
    assert.deepEqual(R.enr.lastNotice, { approver: 'ryan', where: 'PROJ-1', expires_at: res.expires_at });
    assert.equal((await R.router.receive()).messages.filter((m) => m.envelope.marker === 'ENROLL-GRANT').length, 0, 'and it is marked handled');
    assert.equal(R.router.state.hasEnrollPending('agent-n'), true, 'the request is still pending');
    assert.equal((await R.enr.accept({ blob: res.blob })).agent, 'agent-n');
  });

  it('a requester whose registry is already closed to the approver still receives the notice (intake admits it), and not the ENROLL-APPROVED record', async () => {
    const w = world();
    const R = w.R();
    R.router.config.registry.agents = { 'someone-else': { may_send: '*' } }; // closed registry that does not list ryan
    assert.equal(R.router.closed, true);
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    await w.A.enr.approve(req.words, { request: req.blob, blob: true });
    const all = (await R.router.receive()).messages;
    // ENROLL-APPROVED is dropped there (unknown_sender): the notice is the only signal this requester gets
    assert.deepEqual(all.map((m) => m.envelope.marker), ['ENROLL-GRANT']);
    assert.ok(noticeOf(all[0].envelope));
  });

  it('a grant posted on the bus is not announced twice, and a real grant that follows a notice is accepted', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    const viaBus = await w.A.enr.approve(req.words, { request: req.blob, blob: true, post: true });
    assert.equal(viaBus.notice, null, 'the grant itself is the signal');
    assert.equal(w.hub.box('agent-n').inbox.filter((m) => m.envelope.marker === 'ENROLL-GRANT').length, 1);
    assert.equal(noticeFrom(w.hub), undefined, 'and it is a grant, not a notice');
    // a notice first, then a real grant: the real one wins
    const w2 = world();
    const R2 = w2.R();
    const req2 = await R2.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    await w2.A.enr.approve(req2.words, { request: req2.blob, blob: true });
    await w2.A.enr.approve(req2.words, { request: req2.blob, blob: true, post: true, force: true });
    const joined = await R2.enr.accept();
    assert.equal(joined.agent, 'agent-n');
  });

  it('a message that only looks like a notice is not one: the body must say so and carry no grant', () => {
    assert.equal(noticeOf({ body: 'grant posted' }), null);
    assert.equal(noticeOf({ body: JSON.stringify({ v: 1, h: '{}', ct: 'x' }) }), null);
    assert.equal(noticeOf({ body: JSON.stringify({ v: 1, notice: 'grant_posted', h: '{}' }) }), null, 'a grant that claims to be a notice');
    assert.ok(noticeOf({ body: JSON.stringify({ v: 1, notice: 'grant_posted' }) }));
  });

  it('when the notice cannot be sent, the approval still stands and says so', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    w.A.router.config.routes = []; // the approver has no way to reach the requester
    const res = await w.A.enr.approve(req.words, { request: req.blob, blob: true, ticket: 'PROJ-1' });
    assert.equal(res.notice, null);
    assert.ok(res.blob.startsWith('agent-bus-enroll-grant/2 '));
    assert.ok(res.notes.some((n) => /"grant posted" notice could not be sent to agent-n \(no_adapter\): tell agent-n where the grant line is/.test(n)), res.notes.join('|'));
    assert.equal((await R.enr.accept({ blob: res.blob })).agent, 'agent-n');
  });
});

describe('enrollment: revoke', () => {
  it('removes the registry entry and lists, per adapter, who holds what and what to rotate', async () => {
    const w = world();
    const first = w.R('agent-n', tmp('enroll-r1'));
    const second = w.R('agent-m', tmp('enroll-r2'));
    const r1 = await first.enr.request({ to: 'ryan' });
    const r2 = await second.enr.request({ to: 'ryan' });
    await w.A.enr.approve(r1.words, { adapters: ['slack', 'vault'], role: 'worker' });
    await w.A.enr.approve(r2.words, { adapters: ['slack'], role: 'worker' });
    const res = await w.A.enr.revoke('agent-n');
    assert.equal(w.A.router.agents['agent-n'], undefined);
    assert.deepEqual(w.A.router.roles.worker, ['agent-m']);
    const reg = JSON.parse(fs.readFileSync(w.A.registryPath, 'utf8'));
    assert.equal(reg.agents['agent-n'], undefined);
    assert.ok(reg.agents['agent-m']);
    assert.deepEqual(res.adapters.slack.rotate, ['SLACK_BOT_TOKEN', 'SLACK_APP_TOKEN']);
    assert.deepEqual(res.adapters.slack.holders.sort(), ['agent-m', 'ryan']);
    assert.deepEqual(res.adapters.vault.holders, ['ryan']);
    assert.ok(res.adapters.vault.notes.some((n) => /minted/.test(n) && /ROLE_KEY/.test(n)));
    assert.deepEqual(w.A.router.adapters.get('vault').revoked, [{ agent: 'agent-n', credentials: ['CA_CERT', 'ROLE_KEY'] }]);
    await refused(w.A.enr.revoke('agent-n'), 'unknown_agent');
    await refused(w.A.enr.revoke('ryan'), 'self_revoke');
    assert.equal(JSON.stringify(res).includes(BOT), false);
  });
});

describe('enrollment: no secret appears anywhere', () => {
  it('captures every adapter, record, state file, output and error, and finds no credential, private key or derived key', async () => {
    const w = world();
    const R = w.R();
    const storeDirs = [path.join(w.dirR, 'creds'), path.join(w.dirA, 'creds')];
    const seen = [];
    // A snapshot of everything that is not a credential store, taken after each step: a later step must not hide an earlier leak.
    const snapshot = (...extra) => seen.push(
      hubText(w.hub),
      ...files(w.dirA, storeDirs).map((f) => fs.readFileSync(f, 'utf8')),
      ...files(w.dirR, storeDirs).map((f) => fs.readFileSync(f, 'utf8')),
      ...extra,
      ...errors.map((e) => `${e.message}\n${JSON.stringify(e.details ?? null)}\n${inspect(e, { depth: 6 })}`),
    );
    const req = await R.enr.request({ to: 'ryan' });
    snapshot(JSON.stringify(req));
    snapshot(JSON.stringify(await w.A.enr.requests()));
    const approved = await w.A.enr.approve(req.words, { adapters: ['fake', 'slack', 'vault'], role: 'worker', ticket: 'PROJ-1' });
    snapshot(JSON.stringify(approved));
    const header = JSON.parse(grantFrom(w.hub).body).h;
    const secrets = secretsOf(w, { header });
    // positive controls: the checks below mean something only if the secrets exist and sit where they should
    assert.ok(secrets.length >= 12);
    assert.ok(R.store.get('enroll-key/agent-n').includes('PRIVATE KEY'));

    await refused(w.A.enr.approve('amber anchor apple arrow aspen atlas', {}), 'no_such_request');
    snapshot();
    // the same request answered a second time with a pasted grant: the "grant posted" notice goes on the bus, and must carry no secret either
    const asText = await w.A.enr.approve(req.words, { request: req.blob, blob: true, force: true, ticket: 'PROJ-1' });
    snapshot(JSON.stringify(asText), JSON.stringify(noticeFrom(w.hub)));
    assert.ok(noticeFrom(w.hub), 'positive control: the notice is in the captured traffic');
    seen.push(asText.blob); // the pasted grant line is ciphertext
    secrets.push(...secretsOf(w, { header: decodeGrant(asText.blob).h }));
    const joined = await R.enr.accept();
    snapshot(JSON.stringify(joined), JSON.stringify(R.enr.status()), JSON.stringify(w.A.enr.status()));
    // the secrets are in exactly one place on the requester's machine: its store
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), BOT);
    await refused(R.enr.accept(), 'no_pending_request');
    await w.A.router.receive();
    const revoked = await w.A.enr.revoke('agent-n');
    snapshot(JSON.stringify(revoked));

    const haystack = seen.join('\n');
    for (const s of secrets) assert.ok(!haystack.includes(s), `a secret of ${s.length} characters (${s.slice(0, 4)}...) appears in the captured traffic, state, records, output or errors`);
    // and the grant on the wire is ciphertext: not even the plain configuration is there
    const wire = grantFrom(w.hub).body;
    for (const plain of ['agent-bus', 'vault.example.test', 'person-x', 'worker', 'SLACK_BOT_TOKEN']) assert.ok(!wire.includes(plain), `${plain} is readable in the grant`);
    // the record queue holds the approval and no grant
    const all = [...w.A.router.sink.list('pending'), ...w.A.router.sink.list('claimed'), ...w.A.router.sink.list('done')];
    assert.ok(all.some((r) => r.marker === 'ENROLL-APPROVED'));
    assert.ok(all.every((r) => r.marker !== 'ENROLL-GRANT'));
  });

  it('keeps registered secrets out of anything the CLI would print', async () => {
    const { registerSecret, scrubText, redactDeep } = await import('../lib/secrets.mjs');
    registerSecret(BOT);
    registerSecret(Buffer.from('0123456789abcdef0123456789abcdef'));
    assert.equal(scrubText(`failed with ${BOT} and 3031323334353637383961626364656630313233343536373839616263646566`), 'failed with [redacted] and [redacted]');
    assert.deepEqual(redactDeep({ a: { credentials: { X: 'y' }, private_key: 'z', note: `see ${BOT}` } }), { a: { credentials: '[redacted]', private_key: '[redacted]', note: 'see [redacted]' } });
    assert.deepEqual(scan(cat('{"cred', 'entials": {"A": 1}}')), ['enroll-bundle'], 'a plaintext bundle cannot be posted');
  });
});

describe('enrollment: the adapter contract', () => {
  it('Slack declares its credentials: both shared, the bot token required', () => {
    const spec = checkCredentialSpec(new SlackAdapter({ agent: 'agent-a', env: {} }).credentialSpec());
    assert.deepEqual(spec.map((c) => [c.name, c.kind, c.env, c.required, c.scope]), [
      ['SLACK_BOT_TOKEN', 'token', 'SLACK_BOT_TOKEN', true, 'shared'],
      ['SLACK_APP_TOKEN', 'token', 'SLACK_APP_TOKEN', false, 'shared'],
    ]);
    assert.equal(typeof SlackAdapter.prototype.mint, 'undefined', 'Slack cannot mint a per-agent token');
  });

  it('Slack onEnroll keeps only the keys it knows and checks each; api_base never passes', async () => {
    const s = new SlackAdapter({ agent: 'agent-a', env: {} });
    const out = await s.onEnroll({ agent: 'agent-n', config: { channel: 'agent-bus', users: { 'person-x': 'U01ABCDEF23' }, api_base: 'http://127.0.0.1:9', evil: 'x' } });
    assert.deepEqual(out.config, { channel: 'agent-bus', users: { 'person-x': 'U01ABCDEF23' } });
    for (const config of [{ channel: 'Bad Name' }, { users: { 'person-x': 'nope' } }, { icon_emoji: 'x' }, { human_to: 'a b' }]) {
      await assert.rejects(s.onEnroll({ agent: 'agent-n', config }), (e) => e.code === 'grant_malformed');
    }
  });

  it('Slack issue reads the approver copy and names the missing one without a value', async () => {
    const s = new SlackAdapter({ agent: 'agent-a', env: {}, channel: 'agent-bus' });
    const got = await s.issue({ agent: 'agent-n' }, { get: (n) => ({ SLACK_BOT_TOKEN: BOT }[n]) });
    assert.deepEqual(got, { credentials: { SLACK_BOT_TOKEN: BOT }, config: { channel: 'agent-bus' } });
    await assert.rejects(s.issue({ agent: 'agent-n' }, { get: () => undefined }), (e) => e.code === 'credential_missing' && /SLACK_BOT_TOKEN/.test(e.message));
  });

  it('an adapter with no enrollment methods fails the contract; the base class supplies none', () => {
    class Bare extends Adapter { constructor() { super({ agent: 'agent-a' }); this.name = 'bare'; } }
    assert.throws(() => checkEnrollContract(new Bare()), (e) => e.code === 'bad_adapter' && /credentialSpec, issue, onEnroll, onRevoke/.test(e.message));
    for (const m of ['credentialSpec', 'issue', 'onEnroll', 'onRevoke']) assert.equal(Adapter.prototype[m], undefined, `Adapter must not provide a default ${m}`);
    for (const a of [new FakeAdapter({ agent: 'agent-a' }), new VaultAdapter({ agent: 'agent-a' })]) assert.ok(checkEnrollContract(a));
  });

  it('rejects a malformed credentialSpec', () => {
    const ok = { name: 'A_KEY', kind: 'key', env: 'A_KEY', required: true, scope: 'shared', description: 'd' };
    assert.deepEqual(checkCredentialSpec([ok]), [ok]);
    for (const bad of [{ kind: 'nope' }, { scope: 'everyone' }, { env: 'has space' }, { required: 'yes' }, { description: '' }, { name: '1bad' }]) {
      assert.throws(() => checkCredentialSpec([{ ...ok, ...bad }]), (e) => e.code === 'bad_adapter');
    }
    assert.throws(() => checkCredentialSpec([ok, ok]), /twice/);
    assert.throws(() => checkCredentialSpec(undefined), /list/);
  });

  it('the markers are in the catalogue with the right rules', () => {
    for (const m of ENROLL_MARKERS) assert.ok(DEFAULT_MARKERS.includes(m), m);
    assert.ok(DEFAULT_RECORD_MARKERS.includes('ENROLL-APPROVED'));
    assert.ok(!DEFAULT_RECORD_MARKERS.includes('ENROLL-GRANT'));
    assert.ok(!DEFAULT_RECORD_MARKERS.includes('ENROLL-REQUEST'));
  });
});

// ---------- blob transport: enrollment over any channel two people already share ----------
const noises = {
  'a code fence with words around it': (b) => `Hi, here is my line:\n\`\`\`\n${b}\n\`\`\`\nthanks!`,
  'double quotes': (b) => `"${b}"`,
  'a quote marker': (b) => `> ${b}`,
  'bold markers': (b) => `**${b}**`,
  'a list bullet and trailing words': (b) => `- ${b} (see above)`,
  'smart quotes from a word processor': (b) => b.replace(/"/g, '\u201c'),
  'leading and trailing blank lines': (b) => `\n\n  ${b}  \n\n`,
};

describe('enrollment blob transport: reading', () => {
  const keys = generateKeyPair();
  const signer = generateSigningKeyPair();
  const goodRequest = () => encodeBlob('request', { id: 'req-1', agent: 'agent-n', public_key: keys.publicKey.toString('hex'), fingerprint: fingerprintWords(fingerprintHash(keys.publicKey)), to: 'ryan', adapters: ['slack'], at: '2026-12-07T10:00:00.000Z' });
  const sampleSealed = seal({ recipientPublic: keys.publicKey, header: '{}', plaintext: Buffer.from('x') });
  const grantLine = encodeBlob('grant', { v: 2, h: '{}', ...sampleSealed, sig: signGrant({ privatePem: signer.privatePem, header: '{}', sealed: sampleSealed }) });
  const goodGrant = () => grantLine;

  it('the lines are one line of text-safe JSON with a versioned prefix', () => {
    for (const [line, prefix] of [[goodRequest(), 'agent-bus-enroll-request/2 {'], [goodGrant(), 'agent-bus-enroll-grant/2 {']]) {
      assert.ok(line.startsWith(prefix));
      assert.ok(!/[\r\n]/.test(line));
      assert.match(line, /^[\x20-\x7e]+$/, 'printable ASCII only');
    }
    assert.equal(decodeRequest(goodRequest()).agent, 'agent-n');
    assert.equal(decodeGrant(goodGrant()).v, 2);
  });

  for (const [name, wrap] of Object.entries(noises)) {
    it(`finds the line pasted with ${name}`, () => {
      assert.deepEqual(decodeRequest(wrap(goodRequest())), decodeRequest(goodRequest()));
      assert.deepEqual(decodeGrant(wrap(goodGrant())), decodeGrant(goodGrant()));
    });
  }

  it('refuses a wrong version, the wrong kind, none, more than one, and a cut-off line', () => {
    const code = (fn) => { try { fn(); } catch (e) { return e.code; } return 'accepted'; };
    assert.equal(code(() => decodeRequest(goodRequest().replace('request/2', 'request/1'))), 'blob_version');
    assert.equal(code(() => decodeRequest(goodGrant())), 'blob_wrong_kind');
    assert.equal(code(() => decodeGrant(goodRequest())), 'blob_wrong_kind');
    assert.equal(code(() => decodeRequest('nothing to see')), 'blob_none');
    assert.equal(code(() => decodeRequest(`${goodRequest()}\n${goodRequest()}`)), 'blob_ambiguous');
    assert.equal(code(() => decodeRequest(`${goodRequest()}\n${goodGrant()}`)), 'blob_ambiguous', 'a request and a grant together are not exactly one blob');
    assert.equal(code(() => decodeRequest(goodRequest().slice(0, 80))), 'blob_malformed');
    assert.equal(code(() => decodeRequest(goodRequest().replace('{"id', '{ "id" 1, "id'))), 'blob_malformed');
    assert.equal(code(() => decodeRequest(`agent-bus-enroll-request/2 [1,2]`)), 'blob_malformed');
    assert.equal(code(() => findBlob(undefined, 'request')), 'blob_none');
  });

  it('refuses input that is too large, a wrong size, and a field it does not know', () => {
    const code = (fn) => { try { fn(); } catch (e) { return e.code; } return 'accepted'; };
    assert.equal(code(() => decodeRequest(`${'x'.repeat(70_000)}\n${goodRequest()}`)), 'blob_too_large');
    const g = decodeGrant(goodGrant());
    const regrant = (o) => `agent-bus-enroll-grant/2 ${JSON.stringify(o)}`;
    for (const bad of [{ ...g, epk: g.epk.slice(2) }, { ...g, nonce: g.nonce + '00' }, { ...g, tag: g.tag.slice(2) }, { ...g, sig: g.sig.slice(2) }, { ...g, ct: g.ct + '0' }, { ...g, ct: 'zz' }, { ...g, ct: 'ab'.repeat(9000) }, { ...g, v: 1 }, { ...g, extra: 1 }, { ...g, h: 'x'.repeat(3000) }]) {
      assert.equal(code(() => decodeGrant(regrant(bad))), 'blob_malformed');
    }
    const r = decodeRequest(goodRequest());
    const rereq = (o) => `agent-bus-enroll-request/2 ${JSON.stringify(o)}`;
    for (const bad of [{ ...r, public_key: r.public_key.slice(2) }, { ...r, agent: 'bad agent' }, { ...r, to: '' }, { ...r, adapters: 'slack' }, { ...r, adapters: ['Bad Name'] }, { ...r, at: 'yesterday' }, { ...r, secret_note: 'x' }, { ...r, id: 'has space' }]) {
      assert.equal(code(() => decodeRequest(rereq(bad))), 'blob_malformed');
    }
  });
});

describe('enrollment blob transport: the flow with no connectivity for the requester', () => {
  const noisy = noises['a code fence with words around it'];

  it('request, approve and accept by carrying text; the requester never touches a product; nothing secret is in a blob or an output', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', adapters: ['slack', 'vault'], post: false });
    assert.equal(req.delivered.length, 0);
    assert.ok(req.blob.startsWith('agent-bus-enroll-request/2 '));
    assert.equal(decodeRequest(req.blob).fingerprint, req.words);
    await assert.rejects(R.router.send({ enroll: true, to: 'ryan', marker: 'ENROLL-REQUEST', subject: 'x' }), (e) => e.code === 'offline', 'the requester really is offline');

    const seen = await w.A.enr.inspectRequest(noisy(req.blob));
    assert.deepEqual([seen.agent, seen.words, seen.adapters], ['agent-n', req.words, ['slack', 'vault']]);
    const res = await w.A.enr.approve(req.words.replaceAll('-', ' '), { request: noisy(req.blob), blob: true, role: 'worker', ticket: 'PROJ-1' });
    assert.deepEqual(Object.keys(res.adapters), ['slack', 'vault'], 'the requested adapters are the default');
    assert.ok(res.blob.startsWith('agent-bus-enroll-grant/2 '));
    assert.ok(res.blob_bytes < 3000 && res.blob_bytes === Buffer.byteLength(res.blob) && res.blob_limit === 3000);
    // a pasted request is answered with a pasted grant: no ciphertext goes over the bus, only the short "grant posted" notice
    assert.equal(grantFrom(w.hub), undefined, 'no sealed grant went over the bus');
    const posted = noticeFrom(w.hub);
    assert.equal(noticeOf(posted)?.grant_id, res.grant_id, 'the only ENROLL-GRANT on the bus is the notice');
    assert.deepEqual(res.notice, { delivered: ['fake'] });
    assert.equal(JSON.parse(posted.body).h, undefined);
    assert.ok(!posted.body.includes(res.blob) && !posted.body.includes('agent-bus-enroll-grant/2'));

    const header = decodeGrant(res.blob).h;
    const secrets = secretsOf(w, { header });
    assert.ok(R.store.get('enroll-key/agent-n').includes('PRIVATE KEY'), 'positive control');
    const joined = await R.enr.accept({ blob: noisy(res.blob) });
    assert.deepEqual(joined.adapters, ['slack', 'vault']);
    assert.equal(R.store.get('slack/SLACK_BOT_TOKEN'), BOT, 'positive control');
    assert.match(R.store.get('vault/ROLE_KEY'), /^vault-minted-agent-n-/);
    assert.ok(joined.notes.some((n) => /no ACK was sent over the bus: tell ryan/.test(n)));
    assert.equal(R.store.get('enroll-key/agent-n'), undefined);
    assert.ok(w.A.router.agents['agent-n'], 'the approver registered the agent');
    const cfg = JSON.parse(fs.readFileSync(R.configPath, 'utf8'));
    assert.equal(cfg.adapters.slack.channel, 'agent-bus');

    const wire = [req.blob, res.blob, JSON.stringify(req), JSON.stringify(res), JSON.stringify(joined), JSON.stringify(seen), hubText(w.hub),
      ...files(w.dirA, [path.join(w.dirA, 'creds')]).map((f) => fs.readFileSync(f, 'utf8')),
      ...files(w.dirR, [path.join(w.dirR, 'creds')]).map((f) => fs.readFileSync(f, 'utf8')),
      ...errors.map((e) => `${e.message}\n${JSON.stringify(e.details ?? null)}\n${inspect(e, { depth: 6 })}`)].join('\n');
    for (const s of secrets) assert.ok(!wire.includes(s), `a secret of ${s.length} characters appears in a blob, a result, a file or an error`);
    for (const plain of ['agent-bus', 'vault.example.test', 'person-x', 'worker', 'SLACK_BOT_TOKEN']) assert.ok(!res.blob.slice('agent-bus-enroll-grant/2 '.length).includes(plain), `${plain} is readable in the grant line`);
    assert.ok(!/PRIVATE KEY/.test(req.blob + res.blob));
  });

  it('refuses when the approver types the wrong words, and changes nothing', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', post: false });
    const e = await refused(w.A.enr.approve(mismatchedWords(req.words).join(' '), { request: req.blob, blob: true }), 'fingerprint_mismatch');
    assert.ok(!e.message.includes(req.words), 'the error does not hand over the right words');
    assert.equal(w.A.router.agents['agent-n'], undefined);
    assert.equal(fs.existsSync(w.A.registryPath), false, 'no registry file was written');
    // a request whose words were edited to match another key is refused too
    const o = decodeRequest(req.blob);
    const other = generateKeyPair();
    const swapped = encodeBlob('request', { ...o, public_key: other.publicKey.toString('hex') });
    await refused(w.A.enr.approve(req.words, { request: swapped, blob: true }), 'blob_malformed');
    // the words of the swapped key are what the approver would have to be told, and they differ
    assert.notEqual(fingerprintWords(fingerprintHash(other.publicKey)), req.words);
  });

  it('refuses a grant for a different request: another agent, an earlier request of the same agent', async () => {
    const w = world();
    const n = w.R('agent-n', tmp('enroll-n'), { offline: true });
    const m = w.R('agent-m', tmp('enroll-m'), { offline: true });
    const rn = await n.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    await m.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    const grantN = (await w.A.enr.approve(rn.words, { request: rn.blob, blob: true })).blob;
    await refused(m.enr.accept({ blob: grantN }), 'grant_wrong_recipient');
    assert.equal(m.store.get('vault/ROLE_KEY'), undefined);
    // the same agent asks again: the first grant no longer matches its key
    await n.enr.request({ to: 'ryan', adapters: ['vault'], post: false, replace: true });
    await refused(n.enr.accept({ blob: grantN }), 'grant_wrong_recipient');
    assert.equal(n.store.get('vault/ROLE_KEY'), undefined);
  });

  it('refuses a replayed grant', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    const grant = (await w.A.enr.approve(req.words, { request: req.blob, blob: true })).blob;
    await R.enr.accept({ blob: grant });
    await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    await refused(R.enr.accept({ blob: grant }), 'grant_replayed');
    await refused(R.enr.accept({ blob: noisy(grant) }), 'grant_replayed');
  });

  it('refuses a grant that expired, a request that is too old, and a request for another approver', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'], post: false });
    const grant = (await w.A.enr.approve(req.words, { request: req.blob, blob: true })).blob;
    w.clock.t += 15 * 60_000 + 1000;
    await refused(R.enr.accept({ blob: grant }), 'grant_expired');
    w.clock.t += 60 * 60_000;
    await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true, force: true }), 'request_expired');
    const w2 = world();
    const R2 = w2.R('agent-n', undefined, { offline: true });
    const forOther = await R2.enr.request({ to: 'bob', post: false });
    await refused(w2.A.enr.approve(forOther.words, { request: forOther.blob, blob: true }), 'wrong_approver');
  });

  it('refuses a grant sealed by someone other than the approver the agent asked', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'bob', adapters: ['fake'], post: false });
    const pem = R.store.get('enroll-key/agent-n');
    const signPem = w.A.store.get('enroll-sign/ryan');
    const header = JSON.stringify({ v: 2, grant_id: 'g-ryan', request_id: decodeRequest(req.blob).id, agent: 'agent-n', approver: 'ryan', approver_key: w.A.signingKey, fingerprint: req.hash, issued_at: w.now().toISOString(), expires_at: new Date(w.clock.t + 600_000).toISOString(), adapters: ['fake'] });
    const bundle = { v: 1, agent: 'agent-n', role: null, approver: 'ryan', adapters: { fake: { type: 'fake', credentials: {}, config: {} } }, registry: { agents: { 'agent-n': { may_send: ['ACK'] } } } };
    const sealed = seal({ recipientPublic: publicFromPrivate(pem), header, plaintext: Buffer.from(JSON.stringify(bundle)) });
    const line = encodeBlob('grant', { v: 2, h: header, ...sealed, sig: signGrant({ privatePem: signPem, header, sealed }) });
    await refused(R.enr.accept({ blob: line }), 'grant_not_from_approver');
    assert.equal(fs.existsSync(R.configPath), false);
  });

  it('refuses an untrusted signing key, missing approver key, and blocks arbitrary registry injection', async () => {
    const w = world();
    const noKey = w.R('agent-n', tmp('enroll-nokey'), { offline: true, approverKeys: null });
    const req1 = await noKey.enr.request({ to: 'ryan', adapters: ['fake'], post: false });
    const grant1 = (await w.A.enr.approve(req1.words, { request: req1.blob, blob: true })).blob;
    await refused(noKey.enr.accept({ blob: grant1 }), 'approver_key_missing');

    const rogueKey = generateSigningKeyPair();
    const badKey = w.R('agent-m', tmp('enroll-badkey'), { offline: true, approverKeys: { ryan: rogueKey.publicHex } });
    const req2 = await badKey.enr.request({ to: 'ryan', adapters: ['fake'], post: false });
    const grant2 = (await w.A.enr.approve(req2.words, { request: req2.blob, blob: true })).blob;
    await refused(badKey.enr.accept({ blob: grant2 }), 'grant_untrusted_signer');

    // Even a valid signed grant cannot inject arbitrary extra agents into the requester's registry.
    const R = w.R('agent-p', tmp('enroll-inject'), { offline: true });
    const req3 = await R.enr.request({ to: 'ryan', adapters: ['fake'], post: false });
    const pem = R.store.get('enroll-key/agent-p');
    const signPem = w.A.store.get('enroll-sign/ryan');
    const header = JSON.stringify({ v: 2, grant_id: 'g-inj', request_id: decodeRequest(req3.blob).id, agent: 'agent-p', approver: 'ryan', approver_key: w.A.signingKey, fingerprint: req3.hash, issued_at: w.now().toISOString(), expires_at: new Date(w.clock.t + 600_000).toISOString(), adapters: ['fake'] });
    const bundle = { v: 1, agent: 'agent-p', role: null, approver: 'ryan', adapters: { fake: { type: 'fake', credentials: {}, config: {} } }, registry: { agents: { 'agent-p': { may_send: ['ACK'] }, ryan: { may_send: '*' }, mallory: { may_send: '*' } } } };
    const sealed = seal({ recipientPublic: publicFromPrivate(pem), header, plaintext: Buffer.from(JSON.stringify(bundle)) });
    const line = encodeBlob('grant', { v: 2, h: header, ...sealed, sig: signGrant({ privatePem: signPem, header, sealed }) });
    await R.enr.accept({ blob: line });
    const reg = JSON.parse(fs.readFileSync(R.registryPath, 'utf8'));
    assert.deepEqual(Object.keys(reg.agents).sort(), ['agent-p', 'ryan']);
    assert.equal(reg.agents.mallory, undefined, 'arbitrary unknown agents from a grant are never written');
  });

  it('refuses a grant line that would be longer than the limit, before changing anything; reports the size otherwise', async () => {
    const w = world();
    const R = w.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', adapters: ['slack', 'vault'], post: false });
    const e = await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true, maxBlobBytes: 500 }), 'blob_too_large');
    assert.match(e.message, /bytes, over the limit of 500/);
    w.A.router.config.enroll.max_blob_bytes = 400;
    await refused(w.A.enr.approve(req.words, { request: req.blob, blob: true }), 'blob_too_large');
    assert.equal(w.A.router.agents['agent-n'], undefined, 'no registry entry was added');
    assert.equal(w.A.enr._holders()['agent-n'], undefined);
    w.A.router.config.enroll.max_blob_bytes = 3000;
    const ok = await w.A.enr.approve(req.words, { request: req.blob, blob: true });
    assert.ok(ok.blob_bytes > 500 && ok.blob_bytes <= 3000, `a Slack plus Vault grant is ${ok.blob_bytes} bytes`);
  });

  it('a request over the bus can still be answered with a pasted grant, and both can be used together', async () => {
    const w = world();
    const R = w.R();
    const req = await R.enr.request({ to: 'ryan', adapters: ['vault'] });
    assert.deepEqual(req.delivered, ['fake']);
    const res = await w.A.enr.approve(req.words, { blob: true });
    assert.ok(grantFrom(w.hub), 'bus request: the grant also went over the bus');
    assert.ok(res.blob.startsWith('agent-bus-enroll-grant/2 '));
    assert.equal((await R.enr.accept({ blob: res.blob })).agent, 'agent-n');
  });

  it('a non-approver cannot read or approve a pasted request', async () => {
    const none = world({ approvers: [] });
    const R = none.R('agent-n', undefined, { offline: true });
    const req = await R.enr.request({ to: 'ryan', post: false });
    assert.throws(() => none.A.enr.inspectRequest(req.blob), (e) => e.code === 'no_approvers');
    await refused(none.A.enr.approve(req.words, { request: req.blob, blob: true }), 'no_approvers');
  });
});

it('resumes an interrupted credential write only with the original verified grant, including after expiry', async () => {
  const w=world(), requester=w.R();
  const req=await requester.enr.request({to:'ryan',adapters:['slack'],post:false});
  const grant=(await w.A.enr.approve(req.words,{request:req.blob,blob:true})).blob;
  const set=requester.store.set.bind(requester.store);
  let writes=0;
  requester.store.set=(key,value)=>{
    set(key,value);
    if (++writes===1) throw Error('simulated credential write interruption');
  };
  await assert.rejects(requester.enr.accept({blob:grant}),/simulated credential write interruption/);
  const tx=JSON.parse(fs.readFileSync(path.join(w.dirR,'state','enroll','transactions','agent-n.json')));
  assert.deepEqual(Object.keys(tx),['digest']);
  assert.match(tx.digest,/^[a-f0-9]{64}$/);
  const changed=decodeGrant(grant);
  changed.ct=(changed.ct[0]==='a'?'b':'a')+changed.ct.slice(1);
  const restarted=w.R();
  await assert.rejects(restarted.enr.accept({blob:encodeBlob('grant',changed)}),err=>err.code==='enrollment_in_progress');
  await assert.rejects(restarted.enr.request({to:'ryan',adapters:['slack'],post:false}),err=>err.code==='enrollment_in_progress');
  w.clock.t+=3600000;
  const result=await restarted.enr.accept({blob:grant});
  assert.deepEqual(result.adapters,['slack']);
  assert.equal(restarted.store.get('slack/SLACK_BOT_TOKEN'),BOT);
  await assert.rejects(restarted.enr.accept({blob:grant}),err=>err.code==='grant_replayed');
});

it('merges independent concurrent enrollments into one registry across two CLI processes', async () => {
  const {execFile}=await import('node:child_process'), {promisify}=await import('node:util');
  const exec=promisify(execFile);
  const w=world(), shared=path.join(w.dirR,'shared-registry.json');
  w.clock.t=Date.now();
  fs.writeFileSync(shared,JSON.stringify({}));
  const jobs=[];
  for(const agent of ['worker-one','worker-two']) {
    const dir=tmp('enroll-concurrent'), requester=w.R(agent,dir);
    const req=await requester.enr.request({to:'ryan',adapters:['slack'],post:false});
    const grant=(await w.A.enr.approve(req.words,{request:req.blob,blob:true,role:'team'})).blob;
    const input=path.join(dir,'sealed.txt');
    fs.writeFileSync(input,grant);
    fs.writeFileSync(requester.configPath,JSON.stringify({registry_file:shared,enroll:{approver_keys:{ryan:w.A.signingKey}}}));
    const env={HOME:dir,PATH:process.env.PATH,AGENT_BUS_AGENT:agent,AGENT_BUS_CONFIG:requester.configPath,
      AGENT_BUS_ROOT:dir,AGENT_BUS_NO_PROJECT_CONFIG:'1',AGENT_BUS_CREDENTIAL_STORE:'file',AGENT_BUS_CREDENTIAL_DIR:path.join(dir,'creds')};
    jobs.push(()=>exec(process.execPath,[path.join(import.meta.dirname,'..','scripts','agent-bus'),'enroll','accept','--in',input,'--json'],{env,cwd:dir}));
  }
  const results=await Promise.all(jobs.map(start=>start()));
  assert.deepEqual(results.map(r=>JSON.parse(r.stdout).agent).sort(),['worker-one','worker-two']);
  const registry=JSON.parse(fs.readFileSync(shared));
  assert.deepEqual(registry.roles.team.sort(),['worker-one','worker-two']);
  for(const id of registry.roles.team) assert.ok(registry.agents[id]);
});
