import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';
import { mismatchedWords } from './helpers/fingerprint.mjs';

const BIN = path.join(import.meta.dirname, '..', 'scripts', 'agent-bus');
const cat = (...p) => p.join('');
const BOT = cat('xo', 'xb-', 'TEST-SENTINEL-bot-0101');
const APP = cat('xa', 'pp-', 'TEST-SENTINEL-app-0102');

let dir;
beforeEach(() => { dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-enroll-cli-'))); });
afterEach(() => fs.rmSync(dir, { recursive: true, force: true }));

/** Two machines that share one local-adapter directory; each has its own config, state root and credential store (always the file store: never a real keychain). */
function machines({ isolated = false } = {}) {
  const shared = path.join(dir, 'shared');
  const mk = (name, config) => {
    const home = path.join(dir, name);
    fs.mkdirSync(home, { recursive: true });
    fs.writeFileSync(path.join(home, 'config.json'), JSON.stringify({ root: path.join(home, 'root'), routes: ['local'], ...config, adapters: { local: { type: 'local', root: isolated ? path.join(home, 'local') : shared }, ...config.adapters } }));
    const env = { PATH: process.env.PATH, HOME: home, AGENT_BUS_CONFIG: path.join(home, 'config.json'), AGENT_BUS_NO_PROJECT_CONFIG: '1', AGENT_BUS_CREDENTIAL_STORE: 'file', AGENT_BUS_CREDENTIAL_DIR: path.join(home, 'creds') };
    const log = [];
    const run = (agent, args, extra = {}, input) => {
      const r = spawnSync(process.execPath, [BIN, ...args], { env: { ...env, AGENT_BUS_AGENT: agent, ...extra }, cwd: home, encoding: 'utf8', input });
      log.push(r.stdout, r.stderr);
      return { code: r.status, out: r.stdout, err: r.stderr };
    };
    return { home, run, log, config: path.join(home, 'config.json') };
  };
  const A = mk('approver', { adapters: { slack: { type: 'slack', channel: 'agent-bus' } }, registry: { agents: { ryan: { may_send: '*', kind: 'person' }, 'bot-x': { may_send: '*', kind: 'agent' } }, roles: {}, approvers: ['ryan'] } });
  const keyRes = A.run('ryan', ['enroll', 'key', '--json']);
  assert.equal(keyRes.code, 0, keyRes.err);
  const approverKey = JSON.parse(keyRes.out).public_key;
  const R = mk('requester', { enroll: { approver_keys: { ryan: approverKey } } });
  return { A, R, shared, secretEnv: { SLACK_BOT_TOKEN: BOT, SLACK_APP_TOKEN: APP }, approverKey };
}

const walk = (d, skip) => (fs.existsSync(d) ? fs.readdirSync(d, { withFileTypes: true }).flatMap((e) => { const p = path.join(d, e.name); return skip.includes(p) ? [] : e.isDirectory() ? walk(p, skip) : [p]; }) : []);

describe('cli: enroll', () => {
  it('request, pending, approve, accept, exec, status, revoke: the whole flow, and nothing secret in any output or file', () => {
    const { A, R, shared, secretEnv } = machines();
    const req = R.run('agent-n', ['enroll', 'request', '--to', 'ryan']);
    assert.equal(req.code, 0, req.err);
    const words = /^fingerprint: (\S+)$/m.exec(req.out)[1];
    assert.equal(words.split('-').length, 8);

    const pend = A.run('ryan', ['enroll', 'pending'], secretEnv);
    assert.match(pend.out, new RegExp(`${words}  agent-n`));

    const ok = A.run('ryan', ['enroll', 'approve', ...words.split('-'), '--role', 'worker', '--thread', 'PROJ-1', '--adapters', 'slack,local'], secretEnv);
    assert.equal(ok.code, 0, ok.err);
    assert.match(ok.out, /slack: SLACK_BOT_TOKEN \(shared\), SLACK_APP_TOKEN \(shared\)/);
    assert.match(ok.out, /local: no credentials/);

    const acc = R.run('agent-n', ['enroll', 'accept']);
    assert.equal(acc.code, 0, acc.err);
    assert.match(acc.out, /stored slack\/SLACK_BOT_TOKEN in file under .*\(read from SLACK_BOT_TOKEN\)/);
    assert.match(acc.out, /to do: Slack: the bot posts for agent-n/);
    // the requester's config and registry were written; its credentials are in its store, mode 0600
    const cfg = JSON.parse(fs.readFileSync(R.config, 'utf8'));
    assert.equal(cfg.agent, 'agent-n');
    assert.equal(cfg.adapters.slack.channel, 'agent-bus');
    assert.deepEqual(Object.keys(JSON.parse(fs.readFileSync(path.join(R.home, 'registry.json'), 'utf8')).agents).sort(), ['agent-n', 'ryan']);
    const botFile = path.join(R.home, 'creds', 'slack', 'SLACK_BOT_TOKEN');
    assert.equal(fs.readFileSync(botFile, 'utf8'), BOT);
    assert.equal(fs.statSync(botFile).mode & 0o777, 0o600);
    assert.equal(fs.existsSync(path.join(R.home, 'creds', 'enroll-key', 'agent-n')), false, 'the private key is gone once the grant is used');

    // the stored credentials reach a child process, which is not echoed back
    const child = R.run('agent-n', ['enroll', 'exec', '--', process.execPath, '-e', 'process.stdout.write(process.env.SLACK_BOT_TOKEN === process.argv[1] ? "match" : "differs")', BOT]);
    assert.equal(child.out, 'match');

    for (const m of [A, R]) {
      const st = m.run(m === A ? 'ryan' : 'agent-n', ['status', '--json'], secretEnv);
      assert.equal(st.code, 0, st.err);
      assert.ok(JSON.parse(st.out).enroll);
    }
    const rev = A.run('ryan', ['enroll', 'revoke', 'agent-n'], secretEnv);
    assert.equal(rev.code, 0, rev.err);
    assert.match(rev.out, /slack: rotate SLACK_BOT_TOKEN, SLACK_APP_TOKEN; holders to update: ryan/);

    // nothing secret in any output, in any file except the credential stores
    const text = [...A.log, ...R.log].join('\n');
    const files = [...walk(A.home, [path.join(A.home, 'creds')]), ...walk(R.home, [path.join(R.home, 'creds')]), ...walk(shared, [])].map((f) => fs.readFileSync(f, 'utf8')).join('\n');
    for (const s of [BOT, APP]) { assert.ok(!text.includes(s), 'a credential is in the output'); assert.ok(!files.includes(s), 'a credential is in a file outside the store'); }
    assert.ok(!/PRIVATE KEY/.test(text + files), 'a private key is in the output or a file outside the store');
  });

  it('refuses an agent that is not an approver, a hand-sent grant, and a malformed command', () => {
    const { A, R, secretEnv } = machines();
    const req = R.run('agent-n', ['enroll', 'request', '--to', 'ryan']);
    const words = /^fingerprint: (\S+)$/m.exec(req.out)[1];
    const bot = A.run('bot-x', ['enroll', 'approve', words], secretEnv);
    assert.equal(bot.code, 1);
    assert.match(bot.err, /not_approver/);
    const hand = A.run('ryan', ['send', 'agent-n', 'ENROLL-GRANT', 'x', 'y']);
    assert.equal(hand.code, 1);
    assert.match(hand.err, /enroll_only/);
    assert.equal(A.run('ryan', ['enroll', 'approve']).code, 2);
    assert.equal(A.run('ryan', ['enroll', 'nope']).code, 2);
    assert.equal(R.run('agent-n', ['enroll', 'request']).code, 1, 'no approver address');
    assert.equal(R.run('agent-n', ['enroll', 'accept']).code, 3, 'nothing arrived yet');
    const none = R.run('agent-q', ['enroll', 'accept']);
    assert.equal(none.code, 1);
    assert.match(none.err, /no_pending_request/);
  });
});

describe('cli: the grant notice and the polling pattern', () => {
  it('a grant carried as text is announced on the bus: accept on the bus says where to look, and accept --in then enrols', () => {
    const { A, R, secretEnv } = machines(); // one shared local bus
    const req = R.run('agent-n', ['enroll', 'request', '--to', 'ryan', '--adapters', 'slack', '--out', '-']); // not posted: the line is carried by hand
    assert.equal(req.code, 0, req.err);
    const words = /^fingerprint: (\S+)$/m.exec(req.err)[1];
    const ok = A.run('ryan', ['enroll', 'approve', ...words.split('-'), '--in', '-', '--thread', 'PROJ-1'], secretEnv, req.out);
    assert.equal(ok.code, 0, ok.err);
    assert.match(ok.err, /notice: told agent-n the grant was posted \(no ciphertext in it\), via local/);
    const grant = ok.out.trim();
    assert.match(grant, /^agent-bus-enroll-grant\/2 /);

    // the waiting agent's watcher wakes on one line, and the line is not a grant
    const watch = R.run('agent-n', ['inbox']);
    assert.match(watch.out, /ENROLL-GRANT agent-n grant posted/);
    assert.ok(!watch.out.includes('agent-bus-enroll-grant/2'), 'no grant line on the bus');
    // accept --timeout is the documented way to wait on the bus: the notice must end the wait at once, with the hint, not be lost on the next poll
    const t0 = Date.now();
    const poll = R.run('agent-n', ['enroll', 'accept', '--timeout', '20']);
    assert.ok(Date.now() - t0 < 10_000, 'it did not wait out the timeout');
    assert.equal(poll.code, 3, 'not on the bus');
    assert.match(poll.err, /the grant is not on the bus/);
    assert.match(poll.err, /ryan says the grant was issued and will be posted in PROJ-1, and expires/);
    assert.match(poll.err, /enroll accept --in/);
    const again = R.run('agent-n', ['enroll', 'accept']);
    assert.equal(again.code, 3, 'the notice was handled: a later poll just says no grant yet');
    const done = R.run('agent-n', ['enroll', 'accept', '--in', '-'], {}, `Posted by the approver:\n${grant}\n`);
    assert.equal(done.code, 0, done.err);
    assert.match(done.out, /enrolled agent-n/);
    for (const text of [...A.log, ...R.log].join('\n').split('\n')) assert.ok(!text.includes(BOT), 'a credential is in the output');
  });
});

describe('cli: a second enroll request', () => {
  it('is refused with the cost while the first has no accepted grant, and --replace says what it threw away', () => {
    const { R } = machines();
    const first = R.run('agent-n', ['enroll', 'request', '--to', 'ryan']);
    assert.equal(first.code, 0, first.err);
    const words = /^fingerprint: (\S+)$/m.exec(first.out)[1];
    const key = fs.readFileSync(path.join(R.home, 'creds', 'enroll-key', 'agent-n'), 'utf8');
    const again = R.run('agent-n', ['enroll', 'request', '--to', 'ryan']);
    assert.equal(again.code, 1);
    assert.match(again.err, /request_pending/);
    assert.match(again.err, new RegExp(words));
    assert.match(again.err, /--replace/);
    assert.equal(fs.readFileSync(path.join(R.home, 'creds', 'enroll-key', 'agent-n'), 'utf8'), key, 'the key is unchanged');
    const forced = R.run('agent-n', ['enroll', 'request', '--to', 'ryan', '--replace']);
    assert.equal(forced.code, 0, forced.err);
    assert.match(forced.out, new RegExp(`replaced the earlier request \\(fingerprint ${words}`));
    assert.match(forced.out, /can no longer be opened/);
    assert.notEqual(fs.readFileSync(path.join(R.home, 'creds', 'enroll-key', 'agent-n'), 'utf8'), key);
  });
});

describe('cli: enroll over pasted text (two machines, no shared bus at all)', () => {
  it('request --out, approve --in, accept --in: lines carried by hand, noisy pasting, refusals, and no secret in any output', () => {
    const { A, R, shared, secretEnv } = machines({ isolated: true });
    const fence = (line) => `Here you go:\n\`\`\`\n${line}\n\`\`\`\nCheers`;

    // 1. the new agent: the line on standard output, the human text on standard error
    const req = R.run('agent-n', ['enroll', 'request', '--to', 'ryan', '--adapters', 'slack', '--out', '-']);
    assert.equal(req.code, 0, req.err);
    assert.equal(req.out.trim().split('\n').length, 1, 'standard output is exactly the one line');
    assert.match(req.out, /^agent-bus-enroll-request\/2 \{/);
    const words = /^fingerprint: (\S+)$/m.exec(req.err)[1];
    assert.equal(words.split('-').length, 8);
    assert.match(req.err, /nothing was sent over the bus/);
    assert.match(req.err, /ANOTHER route/);
    assert.equal(fs.existsSync(path.join(A.home, 'local')), false, 'the approver never saw a bus message');

    // 2. the approver, given only the pasted line, is shown the words and must type the ones it was told
    const shown = A.run('ryan', ['enroll', 'approve', '--in', '-'], secretEnv, fence(req.out));
    assert.equal(shown.code, 1);
    assert.match(shown.err, /confirm_fingerprint/);
    assert.match(shown.err, /Do not trust that line/);
    const wrong = A.run('ryan', ['enroll', 'approve', ...mismatchedWords(words), '--in', '-'], secretEnv, fence(req.out));
    assert.equal(wrong.code, 1);
    assert.match(wrong.err, /fingerprint_mismatch/);
    assert.equal(fs.existsSync(path.join(A.home, 'registry.json')), false, 'nothing was changed by a refusal');

    // 3. approved: the grant is the only thing on standard output, one line, ciphertext
    const ok = A.run('ryan', ['enroll', 'approve', ...words.split('-'), '--in', '-', '--role', 'worker', '--thread', 'PROJ-1'], secretEnv, fence(req.out));
    assert.equal(ok.code, 0, ok.err);
    assert.equal(ok.out.trim().split('\n').length, 1);
    assert.match(ok.out, /^agent-bus-enroll-grant\/2 \{/);
    assert.match(ok.err, /grant line: printed on standard output, \d+ of 3000 bytes/);
    assert.match(ok.err, /slack: SLACK_BOT_TOKEN \(shared\), SLACK_APP_TOKEN \(shared\)/);
    assert.ok(Buffer.byteLength(ok.out.trim()) < 3000);
    assert.ok(!ok.out.includes('SLACK_BOT_TOKEN') && !ok.out.includes('agent-bus"'), 'the line carries no readable configuration');

    // 4. the new agent accepts the pasted line
    const acc = R.run('agent-n', ['enroll', 'accept', '--in', '-'], {}, fence(ok.out));
    assert.equal(acc.code, 0, acc.err);
    assert.match(acc.out, /stored slack\/SLACK_BOT_TOKEN/);
    assert.match(acc.out, /no ACK was sent over the bus: tell ryan/);
    const botFile = path.join(R.home, 'creds', 'slack', 'SLACK_BOT_TOKEN');
    assert.equal(fs.readFileSync(botFile, 'utf8'), BOT, 'positive control');
    assert.equal(JSON.parse(fs.readFileSync(R.config, 'utf8')).adapters.slack.channel, 'agent-bus');
    assert.equal(R.run('agent-n', ['enroll', 'exec', '--', process.execPath, '-e', 'process.stdout.write(process.env.SLACK_APP_TOKEN === process.argv[1] ? "match" : "differs")', APP]).out, 'match');

    // 5. replay: the same line again, after a fresh request
    assert.equal(R.run('agent-n', ['enroll', 'request', '--to', 'ryan', '--out', '-']).code, 0);
    const replay = R.run('agent-n', ['enroll', 'accept', '--in', '-'], {}, ok.out);
    assert.equal(replay.code, 1);
    assert.match(replay.err, /grant_replayed/);

    // 6. a line that is too long is refused with a clear message; garbage and the wrong kind are refused
    const second = R.run('agent-q', ['enroll', 'request', '--to', 'ryan', '--adapters', 'slack', '--out', '-']);
    const secondWords = /^fingerprint: (\S+)$/m.exec(second.err)[1];
    const big = A.run('ryan', ['enroll', 'approve', secondWords, '--in', '-', '--max-bytes', '200'], secretEnv, second.out);
    assert.equal(big.code, 1);
    assert.match(big.err, /blob_too_large: the grant line is \d+ bytes, over the limit of 200/);
    assert.equal(R.run('agent-n', ['enroll', 'accept', '--in', 'just some words']).code, 1);
    assert.match(R.run('agent-n', ['enroll', 'accept', '--in', req.out]).err, /blob_wrong_kind/);
    assert.match(A.run('ryan', ['enroll', 'approve', secondWords, '--in', ok.out], secretEnv).err, /blob_wrong_kind/);

    // 7. a file works as a source and a destination
    const file = path.join(dir, 'request.txt');
    const third = R.run('agent-r', ['enroll', 'request', '--to', 'ryan', '--out', file]);
    assert.equal(third.code, 0, third.err);
    assert.equal(fs.statSync(file).mode & 0o077, 0);
    const thirdWords = /^fingerprint: (\S+)$/m.exec(third.out)[1];
    const grantFile = path.join(dir, 'grant.txt');
    const filed = A.run('ryan', ['enroll', 'approve', thirdWords, '--in', file, '--out', grantFile, '--adapters', 'local'], secretEnv);
    assert.equal(filed.code, 0, filed.err);
    assert.match(filed.out, /written to .*grant\.txt/);
    assert.equal(R.run('agent-r', ['enroll', 'accept', '--in', grantFile]).code, 0);

    // nothing secret in anything either side printed, or in any file outside the requester's store
    const printed = [...A.log, ...R.log, req.out, ok.out].join('\n');
    const files = [...walk(A.home, [path.join(A.home, 'creds')]), ...walk(R.home, [path.join(R.home, 'creds')]), ...walk(shared, [])].map((f) => fs.readFileSync(f, 'utf8')).join('\n') + fs.readFileSync(file, 'utf8') + fs.readFileSync(grantFile, 'utf8');
    for (const secret of [BOT, APP]) { assert.ok(!printed.includes(secret), 'a credential was printed'); assert.ok(!files.includes(secret), 'a credential is in a file outside the store'); }
    assert.ok(!/PRIVATE KEY/.test(printed + files), 'a private key was printed or written outside the store');
  });
});
