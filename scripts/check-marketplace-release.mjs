#!/usr/bin/env node
// @ts-check
// Offline check of GitHub's releases/latest response and the three metadata
// files downloaded from that tag. Never run downloaded code or load user config.
import { createHash } from 'node:crypto';
import { lstatSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import {
  DEFAULT_RELEASE_PUBLIC_KEY_PEM,
  DEFAULT_RELEASE_REPO,
  parseChecksums,
  verifyDetachedEd25519,
} from '../plugins/agent-bus/scripts/bootstrap.mjs';
import {
  EXPECTED_WIRE_VERSION,
  MIN_BINARY_VERSION,
  compareSemver,
} from '../plugins/agent-bus/scripts/locate-binary.mjs';

/** @typedef {{directory: string, publicKey?: string}} ReleaseCheckOptions */
/** @typedef {{code: 0 | 1 | 2, message: string}} ReleaseCheckResult */
/** @typedef {{version: string, wireVersion: string, minPluginVersion: string}} SignedRelease */

const pluginManifest = new URL('../plugins/agent-bus/.claude-plugin/plugin.json', import.meta.url);

/** @param {string} directory @param {string} name @returns {Buffer} */
function readAsset(directory, name) {
  const file = join(directory, name);
  const stat = lstatSync(file, { throwIfNoEntry: false });
  if (!stat?.isFile() || stat.size === 0 || stat.size > 4 * 1024 * 1024) {
    throw new Error(`Missing or invalid release metadata file ${name}`);
  }
  return readFileSync(file);
}

/** @param {Buffer} bytes @returns {string} */
function sha256(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

/** @param {Buffer} bytes @param {string} name @returns {unknown} */
function parseJson(bytes, name) {
  try {
    return JSON.parse(bytes.toString('utf8'));
  } catch {
    throw new Error(`Invalid JSON in ${name}`);
  }
}

/** @param {unknown} value @param {string} key @returns {unknown} */
function field(value, key) {
  return value && typeof value === 'object' && Object.hasOwn(value, key) ? Reflect.get(value, key) : undefined;
}

/** @param {unknown} value @param {string} label @returns {string} */
function stableVersion(value, label) {
  if (typeof value !== 'string' || !/^(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}$/.test(value)
      || !value.split('.').every(part => Number.isSafeInteger(Number(part)))) {
    throw new Error(`Invalid ${label}, expected a stable X.Y.Z version`);
  }
  return value;
}

/** @param {Buffer} bytes @returns {SignedRelease} */
function signedRelease(bytes) {
  const doc = parseJson(bytes, 'release-manifest.json');
  const version = stableVersion(field(doc, 'version'), 'release version');
  if (field(doc, 'channel') !== 'stable' || field(doc, 'tag') !== `v${version}`) {
    throw new Error('Signed manifest must identify a matching stable release tag');
  }
  return {
    version,
    wireVersion: stableVersion(field(doc, 'wire_version'), 'wire_version'),
    minPluginVersion: stableVersion(field(doc, 'min_plugin_version'), 'min_plugin_version'),
  };
}

/**
 * Check the actual uploaded asset list, since a signed checksum alone does
 * not establish that the archive was successfully published.
 * @param {unknown} release
 * @param {string} version
 * @param {ReadonlyMap<string, string>} expected
 * @returns {void}
 */
function verifyUploads(release, version, expected) {
  const tag = `v${version}`;
  const assets = field(release, 'assets');
  if (field(release, 'tag_name') !== tag || field(release, 'draft') !== false
      || field(release, 'prerelease') !== false || !Array.isArray(assets)) {
    throw new Error(`GitHub latest release does not match the signed stable tag ${tag}`);
  }
  for (const [name, digest] of expected) {
    const matches = assets.filter(asset => field(asset, 'name') === name);
    const size = field(matches[0], 'size');
    const url = `https://github.com/${DEFAULT_RELEASE_REPO}/releases/download/${tag}/${name}`;
    if (matches.length !== 1 || field(matches[0], 'state') !== 'uploaded'
        || typeof size !== 'number' || !Number.isSafeInteger(size) || size <= 0
        || field(matches[0], 'browser_download_url') !== url) {
      throw new Error(`Missing, duplicate or incomplete GitHub release asset ${name}`);
    }
    if (field(matches[0], 'digest') !== `sha256:${digest}`) {
      throw new Error(`GitHub digest mismatch for ${name}`);
    }
  }
}

/** @param {ReleaseCheckOptions} options @returns {SignedRelease} */
function verifyArtifacts({ directory, publicKey = DEFAULT_RELEASE_PUBLIC_KEY_PEM }) {
  const checksums = readAsset(directory, 'checksums.txt');
  const signature = readAsset(directory, 'checksums.txt.sig');
  verifyDetachedEd25519(checksums, signature, publicKey);
  const text = checksums.toString('utf8');
  const sums = parseChecksums(text);
  if (sums.size !== text.split(/\r?\n/).filter(line => line.trim()).length) {
    throw new Error('Malformed or duplicate entries in signed checksums.txt');
  }

  const manifest = readAsset(directory, 'release-manifest.json');
  const digest = sha256(manifest);
  if (sums.get('release-manifest.json') !== digest) {
    throw new Error('Signed checksum mismatch for release-manifest.json');
  }
  const signed = signedRelease(manifest);
  const expected = new Map([
    ['checksums.txt', sha256(checksums)],
    ['checksums.txt.sig', sha256(signature)],
    ['release-manifest.json', digest],
  ]);
  for (const os of ['darwin', 'linux', 'windows']) {
    for (const arch of ['amd64', 'arm64']) {
      const ext = os === 'windows' ? 'zip' : 'tar.gz';
      const name = `agent-bus_${signed.version}_${os}_${arch}.${ext}`;
      const checksum = sums.get(name);
      if (!checksum) throw new Error(`Missing signed archive checksum for ${name}`);
      expected.set(name, checksum);
    }
  }
  const release = parseJson(readAsset(directory, 'release.json'), 'release.json');
  verifyUploads(release, signed.version, expected);
  return signed;
}

/**
 * Only a fully verified, otherwise compatible older release can defer a
 * marketplace update. The CLI always uses the launcher's embedded key.
 * @param {ReleaseCheckOptions} options
 * @returns {ReleaseCheckResult}
 */
export function checkMarketplaceRelease(options) {
  try {
    const { version, wireVersion, minPluginVersion } = verifyArtifacts(options);
    const plugin = parseJson(readFileSync(pluginManifest), 'plugin.json');
    const pluginVersion = stableVersion(field(plugin, 'version'), 'marketplace plugin version');
    const minimum = stableVersion(MIN_BINARY_VERSION, 'launcher binary minimum');
    if (wireVersion !== EXPECTED_WIRE_VERSION) {
      throw new Error(`Binary wire version ${wireVersion} differs from launcher requirement ${EXPECTED_WIRE_VERSION}`);
    }
    const pluginComparison = compareSemver(pluginVersion, minPluginVersion);
    if (pluginComparison === null || pluginComparison < 0) {
      throw new Error(`Binary v${version} requires plugin v${minPluginVersion} or newer, found v${pluginVersion}`);
    }
    const binaryComparison = compareSemver(version, minimum);
    if (binaryComparison === null) throw new Error('Invalid release version comparison');
    if (binaryComparison < 0) {
      return { code: 2, message: `Latest signed binary v${version} is below the launcher minimum v${minimum}. Wait for a compatible release.` };
    }
    return { code: 0, message: `Verified signed metadata and six uploaded archive digests for binary v${version} and plugin v${pluginVersion}.` };
  } catch (error) {
    return { code: 1, message: error instanceof Error ? error.message : 'Unable to verify marketplace release' };
  }
}

if (fileURLToPath(import.meta.url) === process.argv[1]) {
  const directory = process.argv[2];
  if (!directory || process.argv.length !== 3) {
    console.error('Usage: node scripts/check-marketplace-release.mjs <release-directory>');
    process.exitCode = 1;
  } else {
    const result = checkMarketplaceRelease({ directory });
    const stream = result.code === 0 ? process.stdout : process.stderr;
    stream.write(`${result.message}\n`);
    process.exitCode = result.code;
  }
}
