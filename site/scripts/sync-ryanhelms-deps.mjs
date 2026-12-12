#!/usr/bin/env node
// @ts-check
// Local self-contained @helms-ai/* org dependency synchronizer built directly into the site template.
// Updates @helms-ai/* packages (tokens, ui, okf, mcp-kit, etc.) to their latest GitHub Packages versions.
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

/**
 * @typedef {{dirs: string[] | null, scope: string, registry: string, dryRun: boolean, githubOutput: string | null}} Options
 * @typedef {{dir: string, section: string, pkg: string, from: string, to: string}} Change
 * @typedef {{dir: string, file: string}} NpmConfig
 */

/** @param {string[]} argv @returns {Options} */
function parseArgs(argv) {
  /** @type {Options} */
  const out = {
    dirs: null,
    scope: '@helms-ai',
    registry: 'https://npm.pkg.github.com',
    dryRun: false,
    githubOutput: null,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === '--dry-run') out.dryRun = true;
    else {
      const value = argv[++i]?.trim();
      if (!value || value.startsWith('--')) throw new Error('Expected an option value.');
      if (a === '--dirs') out.dirs = value.split(',').map((s) => s.trim()).filter(Boolean);
      else if (a === '--scope') out.scope = value;
      else if (a === '--registry') out.registry = value;
      else if (a === '--github-output') out.githubOutput = value;
      else throw new Error('Unknown sync option.');
    }
  }
  return out;
}

/** @param {string} a @param {string} b @returns {number} */
function compareSemver(a, b) {
  const pa = a.split(/[.+-]/, 3).map(Number);
  const pb = b.split(/[.+-]/, 3).map(Number);
  for (let i = 0; i < 3; i += 1) {
    const diff = (pa[i] || 0) - (pb[i] || 0);
    if (diff !== 0) return diff;
  }
  return 0;
}

// Only deserialized JSON crosses this boundary. Check each field before using it.
/** @param {unknown} value @returns {value is {[key: string]: unknown}} */
function isObject(value) {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** @returns {string[]} */
function readDeployDirs() {
  for (const candidate of ['deploy.config.json', 'site/deploy.config.json']) {
    if (!fs.existsSync(candidate)) continue;
    /** @type {unknown} */
    const cfg = JSON.parse(fs.readFileSync(candidate, 'utf8'));
    if (!isObject(cfg)) throw new Error(`Invalid ${candidate}.`);
    if (!isObject(cfg.orgDeps) || cfg.orgDeps.dirs === undefined) continue;
    const dirs = cfg.orgDeps.dirs;
    if (!Array.isArray(dirs) || !dirs.every((dir) => typeof dir === 'string' && dir.trim())) {
      throw new Error(`Invalid orgDeps.dirs in ${candidate}.`);
    }
    // npm --prefix site run sync:deps starts inside site. Configured paths are repo-relative.
    if (candidate === 'deploy.config.json' && cfg.sitePath === 'site') {
      return dirs.map((dir) => path.join('..', dir));
    }
    return dirs;
  }
  return ['.', 'site'].filter((dir) => fs.existsSync(path.join(dir, 'package.json')));
}

/** @param {string} scope @param {string} registry @returns {NpmConfig} */
function createTempNpmrc(scope, registry) {
  const host = registry.replace(/^https?:\/\//, '').replace(/\/+$/, '');
  const lines = [`${scope}:registry=${registry}`];
  if (process.env.NODE_AUTH_TOKEN || process.env.GITHUB_TOKEN) {
    lines.push(`//${host}/:_authToken=\${NODE_AUTH_TOKEN}`);
  }
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'sync-ryanhelms-deps-'));
  const file = path.join(dir, '.npmrc');
  fs.writeFileSync(file, `${lines.join('\n')}\n`, { mode: 0o600 });
  return { dir, file };
}

/** @param {string} pkg @param {string} registry @param {string} userconfig @returns {string} */
function fetchLatestVersion(pkg, registry, userconfig) {
  try {
    const raw = execFileSync(
      'npm',
      ['view', pkg, 'version', '--registry', registry, '--userconfig', userconfig],
      {
        encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'],
        env: { ...process.env, NODE_AUTH_TOKEN: process.env.NODE_AUTH_TOKEN || process.env.GITHUB_TOKEN },
      },
    ).trim();
    if (/^\d+\.\d+\.\d+(?:-[\w.-]+)?(?:\+[\w.-]+)?$/.test(raw)) return raw;
  } catch {
    // Never relay registry responses or npm errors, which can contain credentials.
  }
  throw new Error(`Could not resolve ${pkg}. Check the registry and package read access.`);
}

/** @returns {void} */
function main() {
  const opts = parseArgs(process.argv.slice(2));
  const dirs = opts.dirs || readDeployDirs();
  const scopePrefix = opts.scope.endsWith('/') ? opts.scope : `${opts.scope}/`;
  if (!dirs.length) throw new Error('No dependency directories found.');
  const tmpNpmrc = createTempNpmrc(opts.scope, opts.registry);

  /** @type {Map<string, string>} */
  const versionCache = new Map();
  /** @type {Change[]} */
  const changes = [];
  /** @type {Map<string, string>} */
  const pending = new Map();

  try {
    for (const relDir of new Set(dirs)) {
      const pkgPath = path.resolve(relDir, 'package.json');
      if (!fs.existsSync(pkgPath)) throw new Error(`Missing ${relDir}/package.json.`);
      /** @type {unknown} */
      const pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
      if (!isObject(pkg)) throw new Error(`Invalid ${relDir}/package.json.`);
      let dirty = false;

      for (const section of ['dependencies', 'devDependencies', 'optionalDependencies']) {
        const deps = pkg[section];
        if (!isObject(deps)) continue;
        for (const [name, currentSpec] of Object.entries(deps)) {
          if (!name.startsWith(scopePrefix) || typeof currentSpec !== 'string') continue;
          if (/^(workspace:|file:|link:|git\+|https?:)/.test(currentSpec)) continue;
          const m = currentSpec.match(/^([\^~]?)(\d+\.\d+\.\d+(?:[-+].+)?)$/);
          if (!m?.[2]) continue;
          const [, prefix, currentVer] = m;

          const latest = versionCache.get(name) ?? fetchLatestVersion(name, opts.registry, tmpNpmrc.file);
          versionCache.set(name, latest);
          if (compareSemver(latest, currentVer) <= 0) continue;

          const nextSpec = `${prefix}${latest}`;
          deps[name] = nextSpec;
          dirty = true;
          changes.push({ dir: relDir, section, pkg: name, from: currentSpec, to: nextSpec });
        }
      }

      if (dirty) pending.set(relDir, `${JSON.stringify(pkg, null, 2)}\n`);
    }
  } finally {
    fs.rmSync(tmpNpmrc.dir, { recursive: true, force: true });
  }

  // Resolve every package before changing the first file, even across multiple sites.
  if (!opts.dryRun) {
    for (const [dir, contents] of pending) fs.writeFileSync(path.join(dir, 'package.json'), contents, 'utf8');
  }
  const touchedDirs = [...pending.keys()];
  const updated = changes.length > 0;
  const summary = updated
    ? changes.map((c) => `${c.pkg} ${c.from} -> ${c.to} (${c.dir})`).join('; ')
    : 'All @helms-ai dependencies are up to date.';

  console.log(JSON.stringify({ updated, dryRun: opts.dryRun, touchedDirs, changes, summary }, null, 2));

  if (opts.githubOutput) {
    fs.appendFileSync(
      opts.githubOutput,
      `updated=${updated ? 'true' : 'false'}\ndirs=${touchedDirs.join(',')}\nsummary=${summary.replace(/\r?\n/g, ' ')}\n`,
      'utf8',
    );
  }
}

try {
  main();
} catch (error) {
  console.error('[sync-ryanhelms-deps]', error instanceof Error ? error.message : 'Sync failed.');
  process.exitCode = 1;
}
