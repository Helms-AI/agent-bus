import assert from 'node:assert/strict';
import crypto from 'node:crypto';
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, describe, it } from 'node:test';
import { B64_MARKER, EnvStore, FileStore, KeychainStore, credentialDir, decodeLegacyHex, insideRepo, keychainAvailable, needsMarker, openStore } from '../lib/enroll-store.mjs';

const SENTINEL = ['store-', 'sentinel-', '0004'].join('');
const dirs = [];
const tmp = () => { const d = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-store-'))); dirs.push(d); return d; };
afterEach(() => { while (dirs.length) fs.rmSync(dirs.pop(), { recursive: true, force: true }); });

describe('credential stores', () => {
  it('the file store keeps one private file per key, 0600 in a 0700 directory, and deletes', () => {
    const dir = path.join(tmp(), 'creds');
    const s = new FileStore({ dir });
    s.set('teams/TEAMS_SECRET', SENTINEL);
    assert.equal(s.get('teams/TEAMS_SECRET'), SENTINEL);
    assert.equal(fs.statSync(path.join(dir, 'teams', 'TEAMS_SECRET')).mode & 0o777, 0o600);
    assert.equal(fs.statSync(dir).mode & 0o077, 0);
    assert.equal(fs.statSync(path.join(dir, 'teams')).mode & 0o077, 0);
    s.set('teams/TEAMS_SECRET', 'second');
    assert.equal(s.get('teams/TEAMS_SECRET'), 'second', 'a second set replaces');
    s.delete('teams/TEAMS_SECRET');
    assert.equal(s.get('teams/TEAMS_SECRET'), undefined);
    assert.equal(s.get('teams/NEVER_SET'), undefined);
    assert.deepEqual(fs.readdirSync(path.join(dir, 'teams')), [], 'no scratch file is left behind');
  });

  it('refuses keys that could leave the directory', () => {
    const s = new FileStore({ dir: path.join(tmp(), 'creds') });
    for (const bad of ['../x/y', 'a/../b', '/abs/key', 'nokey', 'a/b/c/d', 'a b/c', 'a/']) assert.throws(() => s.set(bad, 'v'), (e) => e.code === 'bad_key', bad);
  });

  it('refuses a directory inside a git work tree, but not the home directory itself', () => {
    const repo = tmp();
    fs.mkdirSync(path.join(repo, '.git'));
    assert.throws(() => new FileStore({ dir: path.join(repo, 'sub', 'creds') }), (e) => e.code === 'store_in_repo');
    assert.equal(insideRepo(path.join(repo, 'sub'), os.tmpdir()), true);
    // a home directory that is itself a repository (dotfiles) does not count
    assert.equal(insideRepo(path.join(repo, 'state', 'agent-bus'), repo), false);
    assert.ok(new FileStore({ dir: path.join(repo, 'state', 'creds'), home: repo }));
  });

  it('derives the directory from the environment only', () => {
    assert.equal(credentialDir({ HOME: '/h' }), path.join('/h', '.local', 'state', 'agent-bus', 'credentials'));
    assert.equal(credentialDir({ HOME: '/h', XDG_STATE_HOME: '/x' }), path.join('/x', 'agent-bus', 'credentials'));
    assert.equal(credentialDir({ AGENT_BUS_CREDENTIAL_DIR: '/c' }), '/c');
  });

  it('the keychain store passes the value on stdin, never in a command line, and never reaches a real keychain here', () => {
    const calls = [];
    const items = new Map();
    const run = (args, input) => {
      calls.push({ args, input });
      if (args[0] === '-i') { const m = /-s (\S+) -X ([0-9a-f]+)/.exec(input); items.set(m[1], Buffer.from(m[2], 'hex').toString()); return { status: 0, stdout: '' }; }
      const svc = args[args.indexOf('-s') + 1];
      if (args[0] === 'find-generic-password') return items.has(svc) ? { status: 0, stdout: `${items.get(svc)}\n` } : { status: 44, stdout: '' };
      if (args[0] === 'delete-generic-password') { items.delete(svc); return { status: 0, stdout: '' }; }
      return { status: 1, stdout: '' };
    };
    const s = new KeychainStore({ run, account: 'tester' });
    s.set('slack/SLACK_BOT_TOKEN', SENTINEL);
    assert.equal(s.get('slack/SLACK_BOT_TOKEN'), SENTINEL);
    assert.equal(s.get('slack/NOT_THERE'), undefined);
    s.delete('slack/SLACK_BOT_TOKEN');
    assert.equal(s.get('slack/SLACK_BOT_TOKEN'), undefined);
    for (const c of calls) assert.ok(!c.args.join(' ').includes(SENTINEL) && !c.args.join(' ').includes(Buffer.from(SENTINEL).toString('hex')), `the value is in a command line: ${c.args}`);
    assert.ok(calls.some((c) => c.args[0] === '-i' && c.input.includes('-s agent-bus/slack/SLACK_BOT_TOKEN')), 'the service is prefixed so it cannot collide with other items');
    assert.ok(calls.every((c) => !c.args.includes('agent-bus-slack-bot')));
    for (const account of ['employee@example.test','display name','一@example.test']) {
      const enterprise=new KeychainStore({run,account});
      assert.match(enterprise.account,/^encoded:[a-f0-9]{64}$/);
      enterprise.set('app/CREDENTIAL',SENTINEL);
      assert.equal(enterprise.get('app/CREDENTIAL'),SENTINEL);
      enterprise.delete('app/CREDENTIAL');
      assert.equal(enterprise.get('app/CREDENTIAL'),undefined);
    }
    assert.equal(s.account,'tester');
    assert.throws(() => new KeychainStore({ run: () => ({ status: 1, stdout: '' }), account: 't' }).set('a/B', SENTINEL), (e) => e.code === 'store_failed' && !e.message.includes(SENTINEL));
  });

  it('the environment store is a read-only passthrough', () => {
    const s = new EnvStore({ A_VAR: 'v' }, { 'x/A': 'A_VAR', 'x/B': 'B_VAR' });
    assert.equal(s.get('x/A'), 'v');
    assert.equal(s.get('x/B'), undefined);
    assert.throws(() => s.set('x/A', 'y'), (e) => e.code === 'store_readonly');
  });

  it('openStore picks the file store off macOS or without `security`, and honours an override', () => {
    const home = tmp();
    const env = { HOME: home, AGENT_BUS_CREDENTIAL_DIR: path.join(home, 'c') };
    assert.ok(openStore({ env, platform: 'linux', home }) instanceof FileStore);
    assert.ok(openStore({ env, platform: 'darwin', run: () => ({ status: null, stdout: '', error: new Error('ENOENT') }), home }) instanceof FileStore);
    assert.ok(openStore({ env, platform: 'darwin', run: () => ({ status: 0, stdout: '' }), home }) instanceof KeychainStore);
    assert.ok(openStore({ env: { ...env, AGENT_BUS_CREDENTIAL_STORE: 'file' }, platform: 'darwin', run: () => assert.fail('must not look for security'), home }) instanceof FileStore);
    assert.throws(() => openStore({ env: { ...env, AGENT_BUS_CREDENTIAL_STORE: 'cloud' }, home }), (e) => e.code === 'bad_config');
  });
});

/**
 * A stand-in for `security` that behaves as macOS does: `-w` prints a value as it is when every byte is printable
 * ASCII, and as a lower-case hex string when any byte is not (a newline, a tab, an accent). `items` holds raw bytes.
 */
function macLikeSecurity() {
  const items = new Map();
  const calls = [];
  const run = (args, input) => {
    calls.push({ args, input });
    if (args[0] === '-i') { const m = /-s (\S+) -X ([0-9a-f]+)/.exec(input); items.set(m[1], Buffer.from(m[2], 'hex')); return { status: 0, stdout: '' }; }
    const svc = args[args.indexOf('-s') + 1];
    if (args[0] === 'find-generic-password') {
      if (!items.has(svc)) return { status: 44, stdout: '' };
      const b = items.get(svc);
      return { status: 0, stdout: `${b.every((c) => c >= 0x20 && c <= 0x7e) ? b.toString('latin1') : b.toString('hex')}\n` };
    }
    if (args[0] === 'delete-generic-password') { items.delete(svc); return { status: 0, stdout: '' }; }
    return { status: 1, stdout: '' };
  };
  return { items, calls, run };
}

const newPem = () => crypto.generateKeyPairSync('ed25519').privateKey.export({ type: 'pkcs8', format: 'pem' });

// Invalid UTF-8 even though the bytes contain a newline.
const plainHex32 = 'ff0a'.repeat(16);

describe('keychain store: values that macOS prints as hex', () => {
  it('a multi-line value (a PEM private key) comes back exactly, and is stored in the b64 form', () => {
    const mac = macLikeSecurity();
    const s = new KeychainStore({ run: mac.run, account: 'tester' });
    const pem = newPem();
    assert.ok(pem.includes('\n'), 'positive control: the key has newlines');
    s.set('enroll-key/agent-n', pem);
    const stored = mac.items.get('agent-bus/enroll-key/agent-n').toString('utf8');
    assert.ok(stored.startsWith(B64_MARKER) && /^b64:[A-Za-z0-9+/]+=*$/.test(stored), 'one printable line, so macOS prints it as it is');
    assert.equal(s.get('enroll-key/agent-n'), pem);
    assert.equal(crypto.createPrivateKey(s.get('enroll-key/agent-n')).asymmetricKeyType, 'ed25519', 'and it still parses');
  });

  it('what the stub does to the old store: it really prints a raw multi-line value as hex (so the test means something)', () => {
    const mac = macLikeSecurity();
    const pem = newPem();
    mac.items.set('agent-bus/enroll-key/agent-n', Buffer.from(pem)); // written by the version before the marker
    const printed = mac.run(['find-generic-password', '-a', 't', '-s', 'agent-bus/enroll-key/agent-n', '-w']).stdout.trim();
    assert.notEqual(printed, pem);
    assert.equal(printed, Buffer.from(pem).toString('hex'));
    // the fix: a key stored the old way, as raw bytes, is read back from its hex print
    assert.equal(new KeychainStore({ run: mac.run, account: 'tester' }).get('enroll-key/agent-n'), pem);
  });

  it('a value with a tab, an accent, a carriage return or a trailing newline round-trips', () => {
    const mac = macLikeSecurity();
    const s = new KeychainStore({ run: mac.run, account: 'tester' });
    for (const v of ['a\tb', 'caf\u00e9', 'a\rb', 'abc\n', '\nlead', 'tail \n\n', 'two\nlines', 'smile \u{1F600}']) {
      s.set('x/Value', v);
      assert.equal(s.get('x/Value'), v, JSON.stringify(v));
    }
  });

  it('a single-line value that merely looks like hex is not decoded', () => {
    const mac = macLikeSecurity();
    const s = new KeychainStore({ run: mac.run, account: 'tester' });
    const looksHex = [
      plainHex32,
      'AB'.repeat(16),
      '00'.repeat(20),
      '2d0956', // A tab between '-' and 'V' does not make this legacy multiline text.
    ];
    for (const v of looksHex) {
      assert.equal(needsMarker(v), false, v);
      s.set('x/Token', v);
      assert.equal(mac.items.get('agent-bus/x/Token').toString(), v, 'stored as it is: other tools read it with `security -w`');
      assert.equal(s.get('x/Token'), v);
      // and a store written before the fix (the same bytes) reads the same
      assert.equal(new KeychainStore({ run: mac.run, account: 'tester' }).get('x/Token'), v);
    }
    // hex that is text but has no newline, or is not text at all, is left alone
    assert.equal(decodeLegacyHex(Buffer.from('plain words').toString('hex')), undefined);
    assert.equal(decodeLegacyHex('ff'.repeat(16)), undefined);
    assert.equal(decodeLegacyHex(Buffer.from('a\u0001b\nc').toString('hex')), undefined, 'a control character other than CR, LF and tab');
    assert.equal(decodeLegacyHex('abc'), undefined, 'odd length');
    assert.equal(decodeLegacyHex(Buffer.from('two\nlines').toString('hex')), 'two\nlines');
    assert.equal(decodeLegacyHex(Buffer.from('two\nlines').toString('hex').toUpperCase()), 'two\nlines');
  });

  it('a plain value that would be mistaken for old-style hex, or starts with the marker, is stored in the b64 form and comes back', () => {
    const mac = macLikeSecurity();
    const s = new KeychainStore({ run: mac.run, account: 'tester' });
    const trap = Buffer.from('two\nlines').toString('hex'); // printable, but decodes to text with a newline
    const shortTrap = '2d0a56';
    assert.equal(decodeLegacyHex(shortTrap), '-\nV');
    for (const v of [shortTrap, trap, `${B64_MARKER}Zm9v`, B64_MARKER]) {
      assert.equal(needsMarker(v), true, v);
      s.set('x/Trap', v);
      assert.equal(mac.items.get('agent-bus/x/Trap').toString(), B64_MARKER + Buffer.from(v).toString('base64'));
      assert.equal(s.get('x/Trap'), v, v);
    }
    assert.equal(needsMarker(['xo', 'xb-plain-', 'token'].join('')), false);
  });

  it('a b64: print that is not base64 is returned as it is', () => {
    const run = () => ({ status: 0, stdout: `${B64_MARKER}not base64!\n` });
    assert.equal(new KeychainStore({ run, account: 'tester' }).get('x/Y'), `${B64_MARKER}not base64!`);
  });

  it('the value is still never in a command line', () => {
    const mac = macLikeSecurity();
    const s = new KeychainStore({ run: mac.run, account: 'tester' });
    const pem = newPem();
    s.set('enroll-key/agent-n', pem);
    s.get('enroll-key/agent-n');
    for (const c of mac.calls) {
      const line = c.args.join(' ');
      assert.ok(!line.includes(pem.split('\n')[1]) && !line.includes(Buffer.from(pem).toString('hex')) && !line.includes(Buffer.from(pem).toString('base64')));
    }
  });
});

describe('keychain store: the real macOS keychain (throwaway items only)', () => {
  const real = process.platform === 'darwin' && keychainAvailable();
  it('round-trips a real PEM private key, an old-form PEM and a hex-looking value through `security`, then deletes every item', { skip: real ? false : 'needs macOS and the `security` tool' }, () => {
    const id = crypto.randomBytes(6).toString('hex');
    const account = 'bp118-selftest'; // not the user's account: nothing real can share the item
    const store = new KeychainStore({ account });
    const keys = ['new', 'old', 'hex', 'tab'].map((n) => `bp118-selftest/${id}-${n}`);
    try {
      const pem = newPem();
      store.set(keys[0], pem);
      assert.equal(store.get(keys[0]), pem, 'a new PEM, through the real tool');
      // what the printed value looks like when the value is stored raw (the version before the marker): macOS prints hex, and the fix reads it
      const rawHex = Buffer.from(pem, 'utf8').toString('hex');
      const w = spawnSync('security', ['-i'], { input: `add-generic-password -U -a ${account} -s agent-bus/${keys[1]} -X ${rawHex}\n`, encoding: 'utf8' });
      assert.equal(w.status, 0);
      const printed = spawnSync('security', ['find-generic-password', '-a', account, '-s', `agent-bus/${keys[1]}`, '-w'], { encoding: 'utf8' }).stdout.trim();
      assert.equal(printed, rawHex, 'positive control: the real tool prints a multi-line value as hex');
      assert.equal(store.get(keys[1]), pem, 'an old-form PEM, through the real tool');
      assert.equal(crypto.createPrivateKey(store.get(keys[1])).asymmetricKeyType, 'ed25519');
      store.set(keys[2], plainHex32);
      assert.equal(store.get(keys[2]), plainHex32, 'a hex-looking single-line value is not decoded');
      store.set(keys[3], 'a\tb caf\u00e9');
      assert.equal(store.get(keys[3]), 'a\tb caf\u00e9');
    } finally {
      for (const k of keys) store.delete(k);
    }
    for (const k of keys) assert.equal(store.get(k), undefined, `${k} is deleted`);
  });
});
