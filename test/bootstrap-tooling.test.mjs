import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { crc32, deflateRawSync, gzipSync } from 'node:zlib';
import {
  decodeSignatureBytes, ensureReady, extractBinaryFromTarGz, extractBinaryFromZip, installSignedBinary, parseChecksums,
  verifyDetachedEd25519, withSetupLock,
} from '../plugins/agent-bus/scripts/bootstrap.mjs';

const script = fileURLToPath(new URL('../plugins/agent-bus/scripts/bootstrap.mjs', import.meta.url));

/** @param {import('node:test').TestContext} t */
function workspace(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-bootstrap-tools-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

test('setup lock recovers obsolete owners, refuses contention, and is released after failure', async (t) => {
  const root = workspace(t);
  const lock = join(root, 'setup.lock');
  mkdirSync(lock);
  writeFileSync(join(lock, 'owner.json'), JSON.stringify({ pid: process.pid, startedAt: 1 }));
  assert.equal(await withSetupLock(root, ({ waited }) => waited, { staleMs: 20 }), false);
  assert.equal(existsSync(lock), false);

  const messages = [];
  await withSetupLock(root, async () => {
    await assert.rejects(withSetupLock(root, () => assert.fail('contender ran while the lock was held'), {
      timeoutMs: -1, log: message => messages.push(message),
    }), /timed out waiting/);
    await assert.rejects(withSetupLock(root, () => assert.fail('default logger contender ran'), {
      timeoutMs: -1,
    }), /timed out waiting/);
    assert.equal(existsSync(lock), true);
  });
  assert.equal(messages.length, 1);
  await assert.rejects(withSetupLock(root, () => { throw Error('fixture failure'); }), /fixture failure/);
  assert.equal(existsSync(lock), false);
  assert.equal(await withSetupLock(root, () => 'recovered'), 'recovered');
});

test('signed checksum parser accepts raw, hexadecimal, and base64 signatures over exact bytes', () => {
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const payload = Buffer.from('release fixture\n');
  const signature = sign(null, payload, privateKey);
  const pem = publicKey.export({ format: 'pem', type: 'spki' });
  for (const variant of [signature, Buffer.from(signature.toString('hex')), Buffer.from(signature.toString('base64') + '\n')]) {
    assert.deepEqual(decodeSignatureBytes(variant), signature);
    assert.doesNotThrow(() => verifyDetachedEd25519(payload, variant, pem));
  }
  assert.throws(() => decodeSignatureBytes(Buffer.from('incomplete')), /malformed/);
  const digest = createHash('sha256').update(payload).digest('hex');
  const records = parseChecksums(`ignored\r\n\r\n${digest.toUpperCase()}  *fixture.bin\r\n`);
  assert.deepEqual([...records], [['fixture.bin', digest]]);
});

/** @param {string} entry @param {Buffer} payload @param {boolean} deflated */
function zip(entry, payload, deflated) {
  const name = Buffer.from(entry);
  const body = deflated ? deflateRawSync(payload) : payload;
  const checksum = crc32(payload);
  const method = deflated ? 8 : 0;
  const local = Buffer.alloc(30);
  local.writeUInt32LE(0x04034b50, 0);
  local.writeUInt16LE(20, 4);
  local.writeUInt16LE(method, 8);
  local.writeUInt32LE(checksum, 14);
  local.writeUInt32LE(body.length, 18);
  local.writeUInt32LE(payload.length, 22);
  local.writeUInt16LE(name.length, 26);
  const central = Buffer.alloc(46);
  central.writeUInt32LE(0x02014b50, 0);
  central.writeUInt16LE(20, 4);
  central.writeUInt16LE(20, 6);
  central.writeUInt16LE(method, 10);
  central.writeUInt32LE(checksum, 16);
  central.writeUInt32LE(body.length, 20);
  central.writeUInt32LE(payload.length, 24);
  central.writeUInt16LE(name.length, 28);
  const end = Buffer.alloc(22);
  end.writeUInt32LE(0x06054b50, 0);
  end.writeUInt16LE(1, 8);
  end.writeUInt16LE(1, 10);
  end.writeUInt32LE(central.length + name.length, 12);
  end.writeUInt32LE(local.length + name.length + body.length, 16);
  return Buffer.concat([local, name, body, central, name, end]);
}

test('ZIP extraction accepts stored and deflated fixture bytes and rejects missing entries', () => {
  const payload = Buffer.from('inert release fixture');
  for (const compressed of [false, true]) {
    const archive = zip('distribution/agent-bus.exe', payload, compressed);
    assert.deepEqual(extractBinaryFromZip(archive, 'agent-bus.exe'), payload);
    assert.throws(() => extractBinaryFromZip(archive, 'another.exe'), /did not contain expected binary/);
  }
  assert.throws(() => extractBinaryFromZip(Buffer.alloc(22), 'agent-bus.exe'), /EOCD not found/);
  assert.throws(() => extractBinaryFromTarGz(gzipSync(Buffer.alloc(512)), 'agent-bus'), /did not contain expected binary/);
});

test('bootstrap CLI reports disabled setup locally and validates both option forms', (t) => {
  const root = workspace(t);
  const env = {
    HOME: root, USERPROFILE: root, PATH: dirname(process.execPath),
    AGENT_BUS_NO_AUTO_SETUP: '1', XDG_CONFIG_HOME: join(root, 'config'), XDG_STATE_HOME: join(root, 'state'),
  };
  const options = ['--mode', 'external', '--external-nats', 'nats://example.test',
    '--profile', 'fixture', '--ca-file', 'fixture-ca', '--token-env', 'FIXTURE_TOKEN',
    '--user-env', 'FIXTURE_USER', '--password-env', 'FIXTURE_PASSWORD', '--creds-file', 'fixture-creds'];
  const equals = options.flatMap((flag, index) => (index % 2 === 0 ? [`${flag}=${options[index + 1]}`] : []));
  const machine = spawnSync(process.execPath, [script, '--json', ...options], { cwd: root, env, encoding: 'utf8' });
  assert.equal(machine.status, 0, machine.stderr);
  assert.equal(JSON.parse(machine.stdout).skipped, true);
  const human = spawnSync(process.execPath, [script, ...equals], { cwd: root, env, encoding: 'utf8' });
  assert.equal(human.status, 1);
  assert.match(human.stderr, /automatic setup is disabled/);
  const rejected = spawnSync(process.execPath, [script, '--json', '--password=fixture'], { cwd: root, env, encoding: 'utf8' });
  assert.equal(rejected.status, 1);
  assert.deepEqual(JSON.parse(rejected.stdout), {
    ok: false,
    error: 'refusing literal secret flag --password; use --token-env, --user-env/--password-env, or --creds-file instead',
  });
});

test('signed release installer refuses incomplete file-based release metadata before staging', async (t) => {
  const root = workspace(t);
  const home = join(root, 'home');
  const cwd = join(root, 'workspace');
  const release = join(root, 'release');
  const latest = join(release, 'repos', 'example', 'fixture', 'releases', 'latest');
  mkdirSync(dirname(latest), { recursive: true });
  mkdirSync(cwd);
  writeFileSync(latest, '{"assets":[]}');
  const installDir = join(home, 'bin');
  const stateRoot = join(root, 'state');
  const env = {
    HOME: home,
    USERPROFILE: home,
    AGENT_BUS_RELEASE_REPO: 'example/fixture',
    AGENT_BUS_RELEASE_API_URL: pathToFileURL(release).href,
  };
  await assert.rejects(installSignedBinary({ cwd, env, installDir, stateRoot }), /missing required signed artifacts/);
  assert.equal(existsSync(join(installDir, 'agent-bus')), false);
  assert.equal(existsSync(join(stateRoot, 'staging')), false);
});

/** @param {string} name @param {Buffer} content */
function tar(name, content) {
  const head = Buffer.alloc(512);
  head.write(name, 0, 'utf8');
  head.write('0000755\0', 100, 'ascii');
  head.write(content.length.toString(8).padStart(11, '0') + '\0', 124, 'ascii');
  head[156] = 48;
  head.write('ustar\0', 257, 'ascii');
  head.fill(32, 148, 156);
  const sum = head.reduce((total, field) => total + field, 0);
  head.write(sum.toString(8).padStart(6, '0') + '\0 ', 148, 'ascii');
  const padding = Buffer.alloc((512 - content.length % 512) % 512);
  return gzipSync(Buffer.concat([head, content, padding, Buffer.alloc(1024)]));
}

test('sandboxed bootstrap verifies the complete signed artifact chain before exposing a binary', async (t) => {
  const root = workspace(t);
  const home = join(root, 'home');
  const cwd = join(root, 'workspace');
  const release = join(root, 'release');
  const latest = join(release, 'repos', 'example', 'fixture', 'releases', 'latest');
  mkdirSync(dirname(latest), { recursive: true });
  mkdirSync(cwd);
  const installDir = join(home, 'bin');
  const stateRoot = join(root, 'state');
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  const env = {
    HOME: home,
    USERPROFILE: home,
    AGENT_BUS_RELEASE_REPO: 'example/fixture',
    AGENT_BUS_RELEASE_API_URL: pathToFileURL(release).href,
    AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: publicKey.export({ format: 'pem', type: 'spki' }).toString(),
  };
  const archiveName = 'agent-bus_3.0.0_linux_amd64.tar.gz';
  const manifestFile = join(release, 'release-manifest.json');
  const archiveFile = join(release, archiveName);
  const checksumName = 'checksums.txt';
  const assets = ['release-manifest.json', checksumName, `${checksumName}.sig`, archiveName].map(name => ({
    name, browser_download_url: pathToFileURL(join(release, name)).href,
  }));
  writeFileSync(latest, JSON.stringify({ assets }));
  const checksum = (bytes) => createHash('sha256').update(bytes).digest('hex');
  const archive = tar('distribution/agent-bus', Buffer.from('#!/bin/sh\nexit 7\n'));
  assert.equal(extractBinaryFromTarGz(archive, 'agent-bus').toString(), '#!/bin/sh\nexit 7\n');
  writeFileSync(archiveFile, archive);

  const publish = ({ wire = '1.4.0', version = '3.0.0', includeArchive = true } = {}) => {
    const manifest = JSON.stringify({ version, wire_version: wire });
    writeFileSync(manifestFile, manifest);
    const entries = [`${checksum(manifest)}  release-manifest.json`];
    if (includeArchive) entries.push(`${checksum(archive)}  ${archiveName}`);
    const bytes = Buffer.from(entries.join('\n') + '\n');
    writeFileSync(join(release, checksumName), bytes);
    writeFileSync(join(release, `${checksumName}.sig`), sign(null, bytes, privateKey));
  };
  const install = () => installSignedBinary({ env, cwd, installDir, stateRoot, goos: 'linux', goarch: 'amd64' });
  publish({ wire: '0.0.0' });
  await assert.rejects(install(), /wire_version.*required/);
  publish({ version: '1.0.0' });
  await assert.rejects(install(), /required minimum/);
  publish();
  writeFileSync(latest, JSON.stringify({ assets: assets.filter(asset => asset.name !== archiveName) }));
  await assert.rejects(install(), /does not provide asset/);
  writeFileSync(latest, JSON.stringify({ assets }));
  publish({ includeArchive: false });
  await assert.rejects(install(), /missing SHA-256 entry/);
  publish();
  writeFileSync(manifestFile, '{}');
  await assert.rejects(install(), /release-manifest\.json SHA-256 verification failed/);
  publish();
  writeFileSync(archiveFile, 'changed fixture archive');
  await assert.rejects(install(), /SHA-256 mismatch/);
  writeFileSync(archiveFile, archive);
  await assert.rejects(install(), /staged binary preflight failed/);
  assert.equal(existsSync(join(installDir, 'agent-bus')), false);
  assert.deepEqual(readdirSync(join(stateRoot, 'staging')), []);
});

test('bootstrap curl stage uses only the configured transport and reports local download failures', {
  skip: process.platform === 'win32',
}, (t) => {
  const root = workspace(t);
  const home = join(root, 'home');
  const cwd = join(root, 'workspace');
  const bin = join(root, 'fixture-tools');
  const trace = join(root, 'request-trace');
  mkdirSync(bin);
  mkdirSync(cwd);
  const curl = join(bin, 'curl');
  writeFileSync(curl, `#!${process.execPath}
const { writeFileSync } = require('node:fs');
const args = process.argv.slice(2);
writeFileSync(process.env.FIXTURE_TRACE, JSON.stringify({
  verifiedHeaders: args.includes('Accept: application/vnd.github+json') &&
    args.includes('Authorization: Bearer fixture only'),
  target: args.at(-1),
}));
if (process.env.FIXTURE_FAIL) {
  console.error('fixture metadata unavailable');
  process.exitCode = 9;
} else {
  console.log('{"assets":[]}');
}
`, { mode: 0o700 });
  const runner = `import { installSignedBinary } from ${JSON.stringify(pathToFileURL(script).href)};
try {
  await installSignedBinary(JSON.parse(process.argv[1]));
} catch (error) {
  console.error(error.message);
  process.exitCode = 1;
}`;
  /** @param {string} url @param {boolean} failure */
  const run = (url, failure) => spawnSync(process.execPath, [
    '--input-type=module', '-e', runner,
    JSON.stringify({
      cwd, installDir: join(home, 'bin'), stateRoot: join(root, 'state'),
      env: { HOME: home, AGENT_BUS_RELEASE_API_URL: url, AGENT_BUS_RELEASE_REPO: 'example/fixture', GITHUB_TOKEN: 'fixture only' },
    }),
  ], {
    cwd, encoding: 'utf8',
    env: { HOME: home, PATH: bin, FIXTURE_TRACE: trace, ...(failure ? { FIXTURE_FAIL: '1' } : {}) },
  });
  const refused = run('http://example.test', false);
  assert.equal(refused.status, 1);
  assert.match(refused.stderr, /refusing non-HTTPS release download URL/);
  assert.equal(existsSync(trace), false);

  const loopback = run('http://127.0.0.1:41328', false);
  assert.equal(loopback.status, 1);
  assert.match(loopback.stderr, /missing required signed artifacts/);
  assert.deepEqual(JSON.parse(readFileSync(trace, 'utf8')), {
    verifiedHeaders: true,
    target: 'http://127.0.0.1:41328/repos/example/fixture/releases/latest',
  });

  const failed = run('https://example.test', true);
  assert.equal(failed.status, 1);
  assert.match(failed.stderr, /failed to fetch.*fixture metadata unavailable/);
  assert.doesNotMatch(failed.stderr, /fixture only/);
});

test('bootstrap composes a local setup through the fixture binary and emits progress in both entry points', async (t) => {
  const root = workspace(t);
  const home = join(root, 'home');
  const cwd = join(root, 'fixture-project');
  const bin = join(home, '.local', 'bin', 'agent-bus');
  mkdirSync(dirname(bin), { recursive: true });
  mkdirSync(cwd);
  writeFileSync(bin, `#!${process.execPath}
const args = process.argv.slice(2);
if (args[0] === '--version' && args[1] === '--json') {
  console.log(JSON.stringify({ version: '2.14.0', wire_version: '1.4.0' }));
} else if (args[0] === 'setup' && args.includes('local') && args.includes('--non-interactive')) {
  console.log(JSON.stringify({
    mode: 'local', wire_version: '1.4.0', routes: ['local'], identity: 'fixture',
    steps: ['configured the local fixture'],
  }));
} else process.exitCode = 2;
`, { mode: 0o700 });
  const env = {
    HOME: home, USERPROFILE: home, PATH: dirname(process.execPath), AGENT_BUS_BIN: bin,
    XDG_CONFIG_HOME: join(home, 'config'), XDG_STATE_HOME: join(home, 'state'),
    HARNESS_SPI_HOME: join(home, 'spi'), AGENT_BUS_NO_PROJECT_CONFIG: '1',
  };
  const ready = await ensureReady({ env, cwd, mode: 'local', force: true });
  assert.equal(ready.ok, true);
  assert.equal(ready.mode, 'local');
  assert.match(ready.steps.join('\n'), /configured the local fixture/);

  const cli = spawnSync(process.execPath, [script, '--force', '--mode', 'local'], { cwd, env, encoding: 'utf8' });
  assert.equal(cli.status, 0, cli.stderr);
  assert.match(cli.stderr, /configured the local fixture/);
  assert.match(cli.stdout, /ready and connected/);
});

test('bootstrap verifies and installs a disposable ZIP using its configured signed source', {
  skip: process.platform === 'win32',
}, async (t) => {
  const root = workspace(t);
  const home = join(root, 'home');
  const cwd = join(root, 'project');
  const release = join(root, 'release');
  const config = join(home, 'config');
  const stateRoot = join(root, 'state');
  const installDir = join(home, 'bin');
  const latest = join(release, 'repos', 'example', 'fixture', 'releases', 'latest');
  mkdirSync(dirname(latest), { recursive: true });
  mkdirSync(config, { recursive: true });
  mkdirSync(cwd);
  const { publicKey, privateKey } = generateKeyPairSync('ed25519');
  writeFileSync(join(config, 'release-source.json'), JSON.stringify({
    repo: 'example/fixture', api_url: pathToFileURL(release).href,
    public_key_pem: publicKey.export({ format: 'pem', type: 'spki' }).toString(),
  }));
  const archiveName = 'agent-bus_3.0.0_windows_amd64.zip';
  const binary = Buffer.from('#!/bin/sh\nprintf \'%s\\n\' \'{"version":"3.0.0","wire_version":"1.4.0"}\'\n');
  const manifest = Buffer.from('{"version":"3.0.0","wire_version":"1.4.0"}');
  const artifacts = new Map([
    ['release-manifest.json', manifest],
    [archiveName, zip('release/agent-bus.exe', binary, true)],
  ]);
  const lines = [...artifacts].map(([name, bytes]) => `${createHash('sha256').update(bytes).digest('hex')}  ${name}`);
  const checksums = Buffer.from(lines.join('\n') + '\n');
  artifacts.set('checksums.txt', checksums);
  artifacts.set('checksums.txt.sig', sign(null, checksums, privateKey));
  const assets = [];
  for (const [name, bytes] of artifacts) {
    const file = join(release, name);
    writeFileSync(file, bytes);
    assets.push({ name, browser_download_url: pathToFileURL(file).href });
  }
  writeFileSync(latest, JSON.stringify({ assets }));
  const env = { HOME: home, USERPROFILE: home, AGENT_BUS_CONFIG: join(config, 'config.json') };
  const result = await installSignedBinary({ env, cwd, stateRoot, installDir, goos: 'windows', goarch: 'amd64' });
  assert.equal(result.ok, true);
  assert.equal(result.archiveName, archiveName);
  assert.equal(result.version, '3.0.0');
  assert.equal(result.binPath, join(installDir, 'agent-bus.exe'));
  assert.deepEqual(readFileSync(result.binPath), binary);
  assert.deepEqual(readdirSync(join(stateRoot, 'staging')), []);
});
