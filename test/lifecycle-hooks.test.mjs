import assert from 'node:assert/strict';
import { execFileSync, spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const helper = fileURLToPath(new URL('../scripts/check-lifecycle.mts', import.meta.url));

/**
 * @typedef {object} LifecycleResult
 * @property {number | null} status
 * @property {string} stderr
 *
 * @typedef {object} LifecycleRepository
 * @property {(path: string, value: object) => void} json
 * @property {(path: string, value: Buffer | string) => void} write
 * @property {(...args: string[]) => string} git
 * @property {() => string} commit
 * @property {(args?: string[], input?: string) => LifecycleResult} check
 */

/** @param {import('node:test').TestContext} t @returns {LifecycleRepository} */
function fixture(t) {
  const cwd = mkdtempSync(join(tmpdir(), 'plugin-lifecycle-'));
  t.after(() => rmSync(cwd, { recursive: true, force: true }));
  const env = {
    PATH: process.env.PATH,
    HOME: cwd,
    GIT_CONFIG_NOSYSTEM: '1',
    GIT_CONFIG_GLOBAL: join(cwd, 'no-global-config'),
  };

  /** @param {string[]} args @returns {string} */
  function git(...args) {
    return execFileSync('git', args, { cwd, env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] }).trim();
  }

  /** @param {string} path @param {Buffer | string} bytes @returns {void} */
  function write(path, bytes) {
    const target = join(cwd, path);
    mkdirSync(dirname(target), { recursive: true });
    writeFileSync(target, bytes);
  }

  git('init', '-q');
  git('config', 'user.name', 'Fixture');
  git('config', 'user.email', 'fixture@example.invalid');
  git('config', 'core.hooksPath', join(cwd, 'no-hooks'));

  return {
    git,
    write,
    json(path, value) {
      write(path, JSON.stringify(value));
    },
    commit() {
      git('add', '--all');
      git('commit', '-qm', 'fixture metadata');
      return git('rev-parse', 'HEAD');
    },
    check(args = [], input = '') {
      const result = spawnSync(process.execPath, [helper, ...args], { cwd, env, input, encoding: 'utf8' });
      if (result.error) throw result.error;
      return { status: result.status, stderr: result.stderr };
    },
  };
}

/** @param {LifecycleRepository} repo @returns {void} */
function seedAdoption(repo) {
  repo.json('.claude-plugin/plugin.json', { name: 'relay', version: '1.2.3' });
  repo.json('package.json', { name: 'relay', version: '1.2.3' });
  repo.json('site/package-lock.json', {
    version: '1.2.3', lockfileVersion: 3, packages: { '': { version: '1.2.3' } },
  });
  repo.json('.forge/manifest.json', {
    schemaVersion: 1, plugin: 'relay', version: '1.2.3', forgeVersion: '1.0.0', templateRevision: null,
    capabilities: {
      site: true, docs: true, ci: true, deploy: false, vendor: true,
      rulebook: false, hooks: true, spi: true, harnesses: ['claude'],
    },
  });
  repo.json('.forge/baseline.json', {
    schemaVersion: 1, files: [{ path: '.claude-plugin/plugin.json', owner: 'plugin', sha256: 'a'.repeat(64) }],
  });
  repo.json('.forge/policy.json', {
    schemaVersion: 1, owners: { 'package.json': 'plugin' }, excluded: [], unknown: 'preserve',
  });
  repo.json('.forge/migrations.json', { schemaVersion: 1, applied: ['manifest.v1'] });
  repo.json('vendor.json', { enabled: true, output: ['.claude-plugin', 'package.json'] });
}

/** @param {LifecycleResult} result @param {RegExp} reason @returns {void} */
function rejects(result, reason) {
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stderr, reason);
}

/** @param {string} oid @returns {string} */
function pushRow(oid) {
  return `refs/heads/release ${oid} refs/heads/release ${'0'.repeat(oid.length)}\n`;
}

test('lifecycle pre-commit checks staged metadata and checks both lockfile versions', (t) => {
  const repo = fixture(t);
  seedAdoption(repo);
  assert.equal(repo.check().status, 0);
  repo.git('add', '--all');
  assert.equal(repo.check().status, 0);
  repo.json('site/package-lock.json', { version: '1.2.3', lockfileVersion: 3, packages: { '': { version: '1.2.4' } } });
  assert.equal(repo.check().status, 0, 'an unstaged edit must be ignored');
  repo.git('add', 'site/package-lock.json');
  rejects(repo.check(), /Version mismatch.*site\/package-lock\.json root package/);

  repo.json('site/package-lock.json', { version: '1.2.3', lockfileVersion: 3, packages: {} });
  repo.git('add', 'site/package-lock.json');
  rejects(repo.check(), /Invalid root package/);
});

test('lifecycle pre-commit rejects invalid and incomplete adoption metadata', (t) => {
  const repo = fixture(t);
  seedAdoption(repo);
  repo.json('.forge/baseline.json', { schemaVersion: 1, files: [] });
  repo.git('add', '--all');
  rejects(repo.check(), /Incomplete adoption baseline/);
  seedAdoption(repo);
  repo.json('.forge/policy.json', {
    schemaVersion: 1, owners: { 'package.json': 'plugin' }, excluded: ['package.json'], unknown: 'preserve',
  });
  repo.git('add', '--all');
  rejects(repo.check(), /Invalid \.forge\/policy\.json/);
  seedAdoption(repo);
  repo.json('.forge/migrations.json', { schemaVersion: 1, applied: ['manifest.v1', 'manifest.v1'] });
  repo.git('add', '--all');
  rejects(repo.check(), /Invalid \.forge\/migrations\.json/);
});

test('lifecycle hook reports malformed JSON, invalid UTF-8, and non-object metadata', (t) => {
  const repo = fixture(t);
  for (const [value, reason] of [
    ['{', /Invalid JSON in package\.json/],
    ['[]', /Expected a JSON object in package\.json/],
    [Buffer.from([255]), /Expected UTF-8 in package\.json/],
    ['{"version":"next"}', /Invalid or missing version in package\.json/],
  ]) {
    repo.write('package.json', value);
    repo.git('add', 'package.json');
    rejects(repo.check(), reason);
  }
});

test('lifecycle pre-push checks committed objects and validates marketplace output', (t) => {
  const repo = fixture(t);
  seedAdoption(repo);
  const good = repo.commit();
  repo.json('.claude-plugin/plugin.json', { name: 'different-plugin', version: '1.2.3' });
  assert.equal(repo.check(['--pre-push'], pushRow(good) + pushRow(good) + pushRow('0'.repeat(good.length))).status, 0);
  const wrongIdentity = repo.commit();
  rejects(repo.check(['--pre-push'], pushRow(wrongIdentity)), /Inconsistent plugin identity/);

  seedAdoption(repo);
  repo.json('vendor.json', { output: ['.claude-plugin', 'missing.mjs'] });
  rejects(repo.check(['--pre-push'], pushRow(repo.commit())), /Missing or linked vendor\.json output/);
  repo.json('vendor.json', { output: ['.claude-plugin', '.claude-plugin'] });
  rejects(repo.check(['--pre-push'], pushRow(repo.commit())), /Invalid vendor\.json output list/);
  repo.json('vendor.json', { enabled: false });
  assert.equal(repo.check(['--pre-push'], pushRow(repo.commit())).status, 0);
  rejects(repo.check(['--pre-push'], 'broken row\n'), /Unexpected Git pre-push input/);
  rejects(repo.check(['--other']), /Expected no arguments or --pre-push/);
});

test('lifecycle hook refuses linked metadata in both staged and committed trees', (t) => {
  const repo = fixture(t);
  repo.json('safe.json', { version: '1.2.3' });
  const cwd = repo.git('rev-parse', '--show-toplevel');
  symlinkSync('safe.json', join(cwd, 'package.json'));
  repo.git('add', '--all');
  rejects(repo.check(), /Resolve linked or conflicted metadata at package\.json/);
  rejects(repo.check(['--pre-push'], pushRow(repo.commit())), /Resolve linked or conflicted metadata at package\.json/);
});
