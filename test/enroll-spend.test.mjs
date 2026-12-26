import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, it } from 'node:test';
import { FakeAdapter, FakeHub } from '../lib/adapters/fake.mjs';
import { LocalAdapter } from '../lib/adapters/local.mjs';
import { DEFAULTS } from '../lib/config.mjs';
import { Enroller } from '../lib/enroll.mjs';
import { stampRuleIssuer } from '../lib/enroll-auto.mjs';
import { generateKeyPair } from '../lib/enroll-crypto.mjs';
import { FileSpendStore } from '../lib/enroll-spend.mjs';
import { FileStore } from '../lib/enroll-store.mjs';
import { ERROR_CODES } from '../lib/errors.mjs';
import { RecordSink } from '../lib/records.mjs';
import { Router } from '../lib/router.mjs';
import { FileState } from '../lib/state.mjs';
import { deepMerge } from '../lib/util.mjs';

const dirs = [];
const tmp = (label) => {
  const d = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), `agent-bus-${label}-`)));
  dirs.push(d);
  return d;
};
afterEach(() => {
  while (dirs.length) fs.rmSync(dirs.pop(), { recursive: true, force: true });
});

const deviceFP = (label) => crypto.createHash('sha256').update(`device:${label}`).digest('hex');

describe('FileSpendStore atomic two-phase spend', () => {
  it('allows strictly 1 winner and N-1 already_spent under concurrent claims', async () => {
    const store = new FileSpendStore(tmp('spend'));
    const tokenId = 'one-time-token-node-1';
    const N = 24;
    const outcomes = await Promise.all(
      Array.from({ length: N }, (_, i) => Promise.resolve().then(() => {
        try {
          return { ok: true, receipt: store.claimOnce(tokenId, `claimant-${i}`) };
        } catch (err) {
          return { ok: false, code: err.code, category: err.category };
        }
      })),
    );
    const winners = outcomes.filter((o) => o.ok);
    const spent = outcomes.filter((o) => !o.ok && o.code === 'already_spent');
    assert.equal(winners.length, 1);
    assert.equal(spent.length, N - 1);
    assert.equal(ERROR_CODES.already_spent.category, 'conflict');

    store.finalize(winners[0].receipt);
    // Abort after finalize never clears a spent token
    store.abort(winners[0].receipt);
    assert.throws(() => store.claimOnce(tokenId, 'late'), (err) => err.code === 'already_spent');

    // Abort on an unfinalized claim releases the token
    const r1 = store.claimOnce('retryable-token', 'first');
    store.abort(r1);
    const r2 = store.claimOnce('retryable-token', 'second');
    store.finalize(r2);
    assert.throws(() => store.claimOnce('retryable-token', 'third'), (err) => err.code === 'already_spent');
  });
});

describe('double-checked inviter authority (Node parity)', () => {
  it('refuses standing rule autoApprove with inviter_revoked when issuer is revoked, preserving legacy rules', async () => {
    const dirA = tmp('auto-a');
    const dirR = tmp('auto-r');
    const now = () => new Date('2026-12-07T10:00:00.000Z');
    const hub = new FakeHub();
    const fp = deviceFP('owner-1');
    const rule = stampRuleIssuer({
      agent: 'worker*',
      identity: [{ source: 'github', id: 'alice' }],
      adapters: ['fake'],
      expires: '2027-03-01',
    }, { actor: 'owner', device_key_fp: fp });

    const cfgA = deepMerge(structuredClone(DEFAULTS), {
      root: dirA,
      routes: ['fake'],
      adapters: { fake: { type: 'fake' } },
      record: { queue_dir: path.join(dirA, 'records') },
      registry: {
        agents: { owner: { may_send: '*', kind: 'person' } },
        roles: {},
        approvers: ['owner'],
        auto_approve: [rule],
      },
    });
    const cfgR = deepMerge(structuredClone(DEFAULTS), {
      root: dirR,
      routes: ['fake'],
      adapters: { fake: { type: 'fake' } },
      record: { queue_dir: path.join(dirR, 'records') },
    });
    const routerA = new Router({ config: cfgA, adapters: new Map([['fake', new FakeAdapter({ agent: 'owner', hub })]]), self: 'owner', state: new FileState(path.join(dirA, 'state')), sink: new RecordSink({ dir: cfgA.record.queue_dir }), now });
    const routerR = new Router({ config: cfgR, adapters: new Map([['fake', new FakeAdapter({ agent: 'worker', hub })]]), self: 'worker', state: new FileState(path.join(dirR, 'state')), sink: new RecordSink({ dir: cfgR.record.queue_dir }), now });

    const enrollerA = new Enroller({ router: routerA, store: new FileStore({ dir: path.join(dirA, 'creds') }), registryPath: path.join(dirA, 'reg.json'), userConfigPath: path.join(dirA, 'cfg.json'), ephemeral: generateKeyPair, now });
    const enrollerR = new Enroller({ router: routerR, store: new FileStore({ dir: path.join(dirR, 'creds') }), registryPath: path.join(dirR, 'reg.json'), userConfigPath: path.join(dirR, 'cfg.json'), ephemeral: generateKeyPair, now });

    const req1 = await enrollerR.request({ to: 'owner', adapters: ['fake'], post: false });
    const ok = await enrollerA.autoApprove({ request: req1.blob, identity: { source: 'github', id: 'alice' } });
    assert.ok(ok.grant_id);

    // Revoke issuer device key -> inviter_revoked
    enrollerA.revokeDeviceKey(fp);
    enrollerA.autoRelease('worker');
    const req2 = await enrollerR.request({ to: 'owner', adapters: ['fake'], post: false, replace: true });
    await assert.rejects(
      () => enrollerA.autoApprove({ request: req2.blob, identity: { source: 'github', id: 'alice' } }),
      (err) => err.code === 'inviter_revoked' && err.category === 'auth',
    );

    // Legacy rule without issued_by succeeds
    delete rule.issued_by;
    const legacyOk = await enrollerA.autoApprove({ request: req2.blob, identity: { source: 'github', id: 'alice' } });
    assert.ok(legacyOk.grant_id);
  });

  it('refuses room join with inviter_revoked when inviter is removed from rooms.admins or device key is revoked', async () => {
    const root = tmp('room-inv');
    const localRoot = path.join(root, 'local');
    const fpAlpha = deviceFP('alpha-dev');

    const makeRouter = (agent, admins, revokedDeviceKeys = []) => {
      const stateDir = path.join(root, `state-${agent}`);
      const cfg = deepMerge(structuredClone(DEFAULTS), {
        root: stateDir,
        routes: ['local'],
        adapters: { local: { type: 'local' } },
        record: { queue_dir: path.join(stateDir, 'records') },
        rooms: { admins, private_by_default: true, revoked_device_keys: revokedDeviceKeys },
      });
      const ad = new LocalAdapter({ agent, root: localRoot, admins, deviceKeyFP: agent === 'agent-alpha' ? fpAlpha : '', revokedDeviceKeys });
      const r = new Router({ config: cfg, adapters: new Map([['local', ad]]), self: agent, state: new FileState(path.join(stateDir, 'state')), sink: new RecordSink({ dir: cfg.record.queue_dir }) });
      return r;
    };

    const alpha = makeRouter('agent-alpha', ['agent-alpha']);
    const beta = makeRouter('agent-beta', ['agent-alpha']);

    await alpha.createRoom({ name: 'admin-room', purpose: 'Private', private: true });
    await alpha.invite('admin-room', ['agent-beta']);

    // Remove agent-alpha from rooms.admins on beta before join
    beta.config.rooms.admins = ['agent-carol'];
    await assert.rejects(
      () => beta.join('admin-room'),
      (err) => err.code === 'inviter_revoked' && err.category === 'auth',
    );

    // Restore admin, revoke device key -> inviter_revoked
    beta.config.rooms.admins = ['agent-alpha'];
    beta.config.rooms.revoked_device_keys = [fpAlpha];
    await assert.rejects(
      () => beta.join('admin-room'),
      (err) => err.code === 'inviter_revoked' && err.category === 'auth',
    );

    // Legacy invite without issued_by succeeds
    const memberFile = path.join(localRoot, 'rooms', 'admin-room', 'members', 'agent-beta.json');
    fs.writeFileSync(memberFile, JSON.stringify({ address: 'agent-beta', status: 'invited', at: new Date().toISOString(), invited_by: 'agent-alpha' }), { mode: 0o600 });
    const joined = await beta.join('admin-room');
    assert.equal(joined.name, 'admin-room');
  });
});
