import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { generateKeyPairSync, verify } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

/**
 * @typedef {object} Invocation
 * @property {string} cwd
 * @property {string[]} args
 * @property {NodeJS.ProcessEnv} env
 */

/** @param {import('node:test').TestContext} t */
function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), 'agent-bus-release-tools-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  return cwd;
}

/** @param {string} name @param {Invocation} options */
function run(name, { cwd, args, env }) {
  const script = fileURLToPath(new URL(`../scripts/${name}`, import.meta.url));
  const result = spawnSync(process.execPath, [script, ...args], { cwd, env, encoding: 'utf8' });
  assert.ifError(result.error);
  return result;
}

test('release manifest normalizes explicit version and honors command flags over defaults', (t) => {
  const cwd = fixture(t);
  const env = {
    AGENT_BUS_CHANNEL: 'ignored',
    AGENT_BUS_WIRE_VERSION: '0.0.0',
    AGENT_BUS_MIN_PLUGIN_VERSION: '0.0.0',
  };
  const out = join(cwd, 'products', 'manifest.json');
  const result = run('build-release-manifest.mjs', {
    cwd, env,
    args: ['ignored', '--version', 'v3.1.2', '--channel', 'preview',
      '--wire-version', '1.7.0', '--min-plugin-version', '3.0.0', '--out', out],
  });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stdout.trim(), out);
  const { published_at: timestamp, ...manifest } = JSON.parse(readFileSync(out, 'utf8'));
  assert.equal(new Date(timestamp).toISOString(), timestamp);
  assert.deepEqual(manifest, {
    version: '3.1.2', channel: 'preview', wire_version: '1.7.0', min_plugin_version: '3.0.0', tag: 'v3.1.2',
  });
});

test('release manifest reads the Go version and uses its documented fallback when absent', (t) => {
  const cwd = fixture(t);
  mkdirSync(join(cwd, 'internal', 'version'), { recursive: true });
  const source = join(cwd, 'internal', 'version', 'version.go');
  writeFileSync(source, 'package version\nvar Version = "4.2.1"\n');
  const first = run('build-release-manifest.mjs', { cwd, env: { AGENT_BUS_CHANNEL: 'beta' }, args: [] });
  assert.equal(first.status, 0, first.stderr);
  const artifact = join(cwd, 'dist', 'release-manifest.json');
  const manifest = JSON.parse(readFileSync(artifact, 'utf8'));
  assert.equal(manifest.version, '4.2.1');
  assert.equal(manifest.channel, 'beta');
  writeFileSync(source, 'package version\n');
  const fallback = run('build-release-manifest.mjs', { cwd, env: {}, args: ['--version'] });
  assert.equal(fallback.status, 0, fallback.stderr);
  const defaultManifest = JSON.parse(readFileSync(artifact, 'utf8'));
  assert.equal(defaultManifest.version, '2.0.0');
  assert.equal(defaultManifest.tag, 'v2.0.0');
  assert.equal(defaultManifest.channel, 'stable');
});

test('checksum signer validates required inputs and never emits output without a key', (t) => {
  const cwd = fixture(t);
  const usage = run('sign-checksums.mjs', { cwd, env: {}, args: ['--out'] });
  assert.equal(usage.status, 2);
  assert.match(usage.stderr, /usage: sign-checksums/);
  const missing = run('sign-checksums.mjs', { cwd, env: {}, args: ['--in', 'checksums', '--out', 'checksums.sig'] });
  assert.equal(missing.status, 1);
  assert.match(missing.stderr, /missing Ed25519 private signing key/);
  assert.throws(() => readFileSync(join(cwd, 'checksums.sig')), { code: 'ENOENT' });
});

test('checksum signer signs exact bytes with either supported disposable key source', (t) => {
  const cwd = fixture(t);
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const key = privateKey.export({ format: 'pem', type: 'pkcs8' });
  const payload = Buffer.from('checksum fixture\r\n');
  writeFileSync(join(cwd, 'checksums'), payload);
  writeFileSync(join(cwd, 'fixture.pem'), key, { mode: 0o600 });
  const file = run('sign-checksums.mjs', {
    cwd, env: {}, args: ['--in', 'checksums', '--out', 'file.sig', '--key', 'fixture.pem'],
  });
  assert.equal(file.status, 0, file.stderr);
  const environment = run('sign-checksums.mjs', {
    cwd, env: { AGENT_BUS_RELEASE_SIGNING_KEY: key.toString() }, args: ['--in', 'checksums', '--out', 'env.sig'],
  });
  assert.equal(environment.status, 0, environment.stderr);
  const signature = readFileSync(join(cwd, 'env.sig'), 'utf8');
  assert.equal(signature, readFileSync(join(cwd, 'file.sig'), 'utf8'));
  const decoded = Buffer.from(signature.trim(), 'base64');
  assert.ok(verify(null, payload, publicKey, decoded));
  assert.equal(verify(null, Buffer.from('checksum fixture\n'), publicKey, decoded), false);
});
