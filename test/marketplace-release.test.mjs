// @ts-check
import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash, generateKeyPairSync, sign } from 'node:crypto';
import { appendFileSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { DEFAULT_RELEASE_REPO } from '../plugins/agent-bus/scripts/bootstrap.mjs';
import { EXPECTED_WIRE_VERSION, MIN_BINARY_VERSION } from '../plugins/agent-bus/scripts/locate-binary.mjs';
import { checkMarketplaceRelease } from '../scripts/check-marketplace-release.mjs';

/** @typedef {{name: string, state: string, digest: string, size: number, browser_download_url: string}} Asset */
/** @typedef {{tag_name: string, draft: boolean, prerelease: boolean, assets: Asset[]}} Release */
/** @typedef {{version?: string, channel?: string, wire?: string, minPlugin?: string, omitArchive?: boolean, duplicateChecksum?: boolean, edit?: (release: Release) => void}} FixtureOptions */
/** @typedef {{directory: string, publicKey: string}} SignedFixture */

const keys = generateKeyPairSync('ed25519');
const publicKey = keys.publicKey.export({ format: 'pem', type: 'spki' }).toString();

/** @param {string} contents @returns {string} */
function hash(contents) {
  return createHash('sha256').update(contents).digest('hex');
}

/**
 * Model the API response and the three downloaded files independently of the
 * gate. Test archives exist only as entries and digests in those documents.
 * @param {import('node:test').TestContext} t
 * @param {FixtureOptions} options
 * @returns {SignedFixture}
 */
function fixture(t, options = {}) {
  const directory = mkdtempSync(join(tmpdir(), 'bus-marketplace-'));
  t.after(() => rmSync(directory, { recursive: true, force: true }));
  const version = options.version ?? MIN_BINARY_VERSION;
  const tag = `v${version}`;
  const manifest = JSON.stringify({
    version, tag,
    channel: options.channel ?? 'stable',
    wire_version: options.wire ?? EXPECTED_WIRE_VERSION,
    min_plugin_version: options.minPlugin ?? '2.0.0',
  });
  const contents = new Map([['release-manifest.json', manifest]]);
  for (const suffix of [
    'darwin_amd64.tar.gz', 'darwin_arm64.tar.gz', 'linux_amd64.tar.gz',
    'linux_arm64.tar.gz', 'windows_amd64.zip', 'windows_arm64.zip',
  ]) {
    if (options.omitArchive && suffix === 'windows_arm64.zip') continue;
    contents.set(`agent-bus_${version}_${suffix}`, suffix);
  }
  const checksums = [...contents].map(([name, bytes]) => `${hash(bytes)}  ${name}\n`).join('')
    + (options.duplicateChecksum ? `${hash(manifest)}  release-manifest.json\n` : '');
  contents.set('checksums.txt', checksums);
  contents.set('checksums.txt.sig', sign(null, Buffer.from(checksums), keys.privateKey).toString('base64') + '\n');

  const assets = [];
  for (const [name, value] of contents) {
    if (!name.startsWith('agent-bus_')) writeFileSync(join(directory, name), value);
    assets.push({
      name, state: 'uploaded', size: value.length, digest: `sha256:${hash(value)}`,
      browser_download_url: `https://github.com/${DEFAULT_RELEASE_REPO}/releases/download/${tag}/${name}`,
    });
  }
  const release = { tag_name: tag, draft: false, prerelease: false, assets };
  options.edit?.(release);
  writeFileSync(join(directory, 'release.json'), JSON.stringify(release));
  return { directory, publicKey };
}

test('accepts all signed launcher targets at and above the minimum and defers an older signed release', t => {
  assert.equal(checkMarketplaceRelease(fixture(t)).code, 0);
  assert.equal(checkMarketplaceRelease(fixture(t, { version: '100.0.0' })).code, 0);
  const old = checkMarketplaceRelease(fixture(t, { version: '2.8.2' }));
  assert.equal(old.code, 2);
  assert.match(old.message, /below the launcher minimum/);
  assert.ok(old.message.includes(MIN_BINARY_VERSION));
});

test('the CLI pins the launcher key even when the environment requests the signer of the fixture', t => {
  const { directory } = fixture(t);
  const script = fileURLToPath(new URL('../scripts/check-marketplace-release.mjs', import.meta.url));
  const result = spawnSync(process.execPath, [script, directory], {
    encoding: 'utf8',
    env: { ...process.env, AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: publicKey },
  });
  assert.equal(result.status, 1);
  assert.match(result.stderr, /signature verification failed/);
});

test('invalid signatures and unsigned manifest changes take precedence over a stale version', t => {
  const changedSums = fixture(t, { version: '2.8.2' });
  appendFileSync(join(changedSums.directory, 'checksums.txt'), '\n');
  const result = checkMarketplaceRelease(changedSums);
  assert.equal(result.code, 1);
  assert.match(result.message, /signature verification failed/);
  const changedManifest = fixture(t, { version: '2.8.2' });
  appendFileSync(join(changedManifest.directory, 'release-manifest.json'), '\n');
  assert.match(checkMarketplaceRelease(changedManifest).message, /checksum mismatch/);
});

/** @type {Array<[FixtureOptions, RegExp]>} */
const failures = [
  [{ version: MIN_BINARY_VERSION + '-rc.1' }, /Invalid release version/],
  [{ channel: 'preview' }, /stable release tag/],
  [{ wire: '0.0.1' }, /wire version/],
  [{ minPlugin: '100.0.0' }, /requires plugin/],
  [{ duplicateChecksum: true }, /duplicate entries/],
  [{ omitArchive: true }, /Missing signed archive checksum.*windows_arm64/],
  [{ edit: r => { r.tag_name = 'v0.1.0'; } }, /stable tag/],
  [{ edit: r => { r.prerelease = true; } }, /stable tag/],
  [{ edit: r => { r.draft = true; } }, /stable tag/],
  [{ edit: r => { r.assets = r.assets.filter(a => !a.name.endsWith('linux_arm64.tar.gz')); } }, /incomplete.*linux_arm64/],
  [{ edit: r => { r.assets.push(...r.assets); } }, /duplicate/],
  [{ edit: r => { for (const a of r.assets) a.state = 'uploading'; } }, /incomplete/],
  [{ edit: r => { for (const a of r.assets) a.browser_download_url = ''; } }, /incomplete/],
  [{ version: '2.8.2', edit: r => {
    for (const a of r.assets) if (a.name.endsWith('darwin_arm64.tar.gz')) a.digest = 'sha256:' + hash('wrong');
  } }, /digest mismatch.*darwin_arm64/],
];

test('rejects incompatible releases and incomplete uploads instead of deferring them', t => {
  for (const [options, expected] of failures) {
    const result = checkMarketplaceRelease(fixture(t, options));
    assert.equal(result.code, 1, String(expected));
    assert.match(result.message, expected);
  }
});

test('GitHub release, updater and container ownership agree after the transfer', () => {
  const config = readFileSync(new URL('../.goreleaser.yml', import.meta.url), 'utf8');
  const release = readFileSync(new URL('../.github/workflows/release.yml', import.meta.url), 'utf8');
  const ui = readFileSync(new URL('../.github/workflows/publish-ui.yml', import.meta.url), 'utf8');
  assert.equal(DEFAULT_RELEASE_REPO, 'Helms-AI/agent-bus');
  assert.match(config, /github:\s+owner: Helms-AI\s+name: agent-bus/);
  const images = config.match(/ghcr\.io\/[^:]+:/g) ?? [];
  assert.ok(images.length > 0);
  assert.deepEqual([...new Set(images)], ['ghcr.io/helms-ai/agent-bus:']);
  assert.equal(config.split('org.opencontainers.image.source=https://github.com/' + DEFAULT_RELEASE_REPO).length, 3);
  assert.ok(release.includes('ui_image=ghcr.io/${GITHUB_REPOSITORY_OWNER,,}/agent-bus-ui'));
  assert.equal(release.split('${{ steps.bus-digest.outputs.ui_image }}:').length, 3);
  assert.ok(ui.includes('OWNER="${GITHUB_REPOSITORY_OWNER,,}"'));
  assert.ok(ui.includes('ghcr.io/${OWNER}/agent-bus-ui:latest'));
});
