#!/usr/bin/env node
/**
 * Pre-commit docs-sync, OKF 0.2 conformance, version parity, and rulebook drift check.
 *
 * Enforces:
 * 1. Rulebook projection freshness (.rules/sync.mjs --check) when rule files are staged.
 * 2. OKF 0.2 docs conformance & loose-doc hygiene (validate-deploy-config.mjs) when docs/md/config change.
 * 3. Staged code-to-docs parity: blocks commits touching public plugin surfaces without docs/ or plugin.site.json
 *    updates unless explicitly acknowledged with DOCS_SYNC_OK=1.
 * 4. Version parity between .claude-plugin/plugin.json and site/plugin.site.json when plugin.json is staged.
 */
import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const PUBLIC_SURFACE_PATTERNS = [
  /^(?:plugins\/[^/]+\/)?\.(?:claude|codex|antigravity)-plugin\/plugin\.json$/,
  /^(?:plugins\/[^/]+\/)?(?:capabilities|operations\.spec|plugin|\.mcp|mcp_config|hooks|harness-spi\.lock)\.json$/,
  /^(?:proto|types|ui\/(?:src|server|sdk)|plugins\/[^/]+\/scripts)\//,
  /^(?:scripts\/(?:agent-bus|mcp-launch\.cjs|harness-detection-sync\.mjs)|Dockerfile|ui\/Dockerfile)$/,
  /^(?:deploy\/(?:nats|onboarding)|testdata\/spi)\//,
  /^(?:plugins\/[^/]+\/)?vendor\.json$/,
  /^(?:plugins\/[^/]+\/)?(?:src|lib|cmd|internal|mcp|server|bin)\//,
  /^(?:plugins\/[^/]+\/)?(?:skills|commands|agents|hooks)\//,
  /^(?:plugins\/[^/]+\/)?(?:package\.json|go\.mod|pyproject\.toml|Cargo\.toml)$/,
];

const IGNORED_CODE_PATTERNS = [
  /(?:^|\/)(?:site|sites\/[^/]+)\//,
  /(?:^|\/)(?:tests?|__tests__|evals|fixtures)\//,
  /\.(?:test|spec)\.[cm]?[jt]sx?$/,
  /_test\.go$/,
  /(?:^|\/)(?:package-lock\.json|go\.sum|bun\.lockb?)$/,
];

const DOCS_UPDATE_PATTERNS = [
  /^(?:plugins\/[^/]+\/)?docs\//,
  /^(?:site\/|sites\/[^/]+\/)?plugin\.site\.json$/,
];

const DOCS_CHECK_TRIGGER_PATTERNS = [
  /^(?:plugins\/[^/]+\/)?docs\//,
  /\.md$/i,
  /(?:^|\/)(?:deploy\.config|plugin\.site|vendor)\.json$/,
];

const RULEBOOK_TRIGGER_PATTERNS = [
  /^\.rules\//,
  /^(?:CLAUDE|AGENTS|GEMINI)\.md$/,
  /^\.(?:claude|agents)\/rules\//,
];

function normalizeRel(filePath) {
  return String(filePath).replace(/\\/g, '/').replace(/^\.\//, '');
}

/**
 * Pure evaluator for staged paths so unit tests can verify every gate deterministically.
 */
export function evaluateStagedDocsParity(rawFiles, options = {}) {
  const files = rawFiles.map(normalizeRel).filter(Boolean);
  const docsSyncOk = Boolean(options.docsSyncOk);

  const publicCodeFiles = files.filter(
    (f) => PUBLIC_SURFACE_PATTERNS.some((re) => re.test(f)) && !IGNORED_CODE_PATTERNS.some((re) => re.test(f)),
  );
  const docsFiles = files.filter((f) => DOCS_UPDATE_PATTERNS.some((re) => re.test(f)));
  const needsDocsValidation = files.some((f) => DOCS_CHECK_TRIGGER_PATTERNS.some((re) => re.test(f)));
  const needsRulebookCheck = files.some((f) => RULEBOOK_TRIGGER_PATTERNS.some((re) => re.test(f)));

  const missingDocsParity = publicCodeFiles.length > 0 && docsFiles.length === 0 && !docsSyncOk;

  return {
    files,
    publicCodeFiles,
    docsFiles,
    needsDocsValidation,
    needsRulebookCheck,
    missingDocsParity,
    bypassed: publicCodeFiles.length > 0 && docsFiles.length === 0 && docsSyncOk,
  };
}

function readJsonSafe(absPath) {
  if (!fs.existsSync(absPath)) return null;
  try {
    return JSON.parse(fs.readFileSync(absPath, 'utf8'));
  } catch {
    return null;
  }
}

function discoverSiteDirs(repoRoot) {
  const dirs = [];
  const candidates = [
    repoRoot,
    path.join(repoRoot, 'site'),
  ];
  const sitesRoot = path.join(repoRoot, 'sites');
  if (fs.existsSync(sitesRoot) && fs.statSync(sitesRoot).isDirectory()) {
    for (const ent of fs.readdirSync(sitesRoot, { withFileTypes: true })) {
      if (ent.isDirectory()) candidates.push(path.join(sitesRoot, ent.name));
    }
  }
  for (const dir of candidates) {
    if (fs.existsSync(path.join(dir, 'deploy.config.json')) && fs.existsSync(path.join(dir, 'scripts', 'validate-deploy-config.mjs'))) {
      dirs.push(dir);
    }
  }
  return dirs;
}

export function checkVersionParity(repoRoot, stagedFiles) {
  const errors = [];
  const normalized = stagedFiles.map(normalizeRel);
  const siteDirs = discoverSiteDirs(repoRoot);

  for (const siteDir of siteDirs) {
    const deployCfg = readJsonSafe(path.join(siteDir, 'deploy.config.json'));
    if (!deployCfg || deployCfg.configured === false) continue;

    const pluginRel = deployCfg.pluginPath ? path.resolve(siteDir, deployCfg.pluginPath) : repoRoot;
    const pluginJsonPath = path.join(pluginRel, '.claude-plugin', 'plugin.json');
    const siteJsonPath = path.join(siteDir, 'plugin.site.json');
    if (!fs.existsSync(pluginJsonPath) || !fs.existsSync(siteJsonPath)) continue;

    const pluginRelFromRoot = normalizeRel(path.relative(repoRoot, pluginJsonPath));
    const siteRelFromRoot = normalizeRel(path.relative(repoRoot, siteJsonPath));
    if (!normalized.includes(pluginRelFromRoot) && !normalized.includes(siteRelFromRoot)) continue;

    const pluginJson = readJsonSafe(pluginJsonPath);
    const siteJson = readJsonSafe(siteJsonPath);
    if (pluginJson?.version && siteJson?.version && !String(siteJson.version).includes('__')) {
      if (pluginJson.version !== siteJson.version) {
        errors.push(
          `Version mismatch: ${pluginRelFromRoot} (${pluginJson.version}) !== ${siteRelFromRoot} (${siteJson.version}). Update plugin.site.json version in the same commit.`,
        );
      }
    }
  }
  return errors;
}

function getStagedFiles(repoRoot, cliArg) {
  if (cliArg !== null) {
    return cliArg.split(',').map((s) => s.trim()).filter(Boolean);
  }
  const out = execFileSync('git', ['diff', '--cached', '--name-only', '--diff-filter=ACMRD'], {
    cwd: repoRoot,
    encoding: 'utf8',
  });
  return out
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean);
}

function main() {
  const args = process.argv.slice(2);
  let stagedArg = null;
  for (let i = 0; i < args.length; i += 1) {
    if (args[i] === '--staged-files' && args[i + 1]) {
      stagedArg = args[i + 1];
      i += 1;
    }
  }

  let repoRoot = process.cwd();
  try {
    repoRoot = execFileSync('git', ['rev-parse', '--show-toplevel'], { encoding: 'utf8' }).trim();
  } catch {
    // Fallback to cwd if invoked outside git
  }

  const stagedFiles = getStagedFiles(repoRoot, stagedArg);
  if (stagedFiles.length === 0) {
    process.exit(0);
  }

  const result = evaluateStagedDocsParity(stagedFiles, {
    docsSyncOk: process.env.DOCS_SYNC_OK === '1',
  });

  // 1. Rulebook projection drift check
  if (result.needsRulebookCheck) {
    const syncScript = path.join(repoRoot, '.rules', 'sync.mjs');
    if (fs.existsSync(syncScript)) {
      console.log('[pre-commit] Checking canonical rulebook projections (.rules/sync.mjs --check)...');
      execFileSync(process.execPath, [syncScript, '--check'], { cwd: repoRoot, stdio: 'inherit' });
    }
  }

  // 2. OKF 0.2 docs & loose-doc hygiene check
  if (result.needsDocsValidation) {
    for (const siteDir of discoverSiteDirs(repoRoot)) {
      const deployCfg = readJsonSafe(path.join(siteDir, 'deploy.config.json'));
      const validateScript = path.join(siteDir, 'scripts', 'validate-deploy-config.mjs');
      const validateArgs = [validateScript, '--site-dir', siteDir];
      if (deployCfg?.configured === false) validateArgs.push('--allow-template');
      console.log(`[pre-commit] Validating OKF docs & deploy config (${path.relative(repoRoot, siteDir) || '.'})...`);
      execFileSync(process.execPath, validateArgs, { cwd: repoRoot, stdio: 'inherit' });
    }
  }

  // 3. Version parity check
  const versionErrors = checkVersionParity(repoRoot, stagedFiles);
  if (versionErrors.length > 0) {
    console.error('[pre-commit] Version parity check FAILED:');
    for (const err of versionErrors) console.error(`  - ${err}`);
    process.exit(1);
  }

  // 4. Staged code-to-docs parity gate
  if (result.missingDocsParity) {
    console.error('\n[pre-commit] Docs-sync check FAILED: public plugin files were staged without docs/ or plugin.site.json updates.');
    console.error('  Staged plugin surface files:');
    for (const f of result.publicCodeFiles.slice(0, 15)) console.error(`    - ${f}`);
    if (result.publicCodeFiles.length > 15) {
      console.error(`    ... and ${result.publicCodeFiles.length - 15} more`);
    }
    console.error('\n  Action required:');
    console.error('    1. Update matching OKF concepts under docs/ + prepend a dated entry in docs/log.md (and update site/plugin.site.json if capabilities/quickstart/version changed).');
    console.error('    2. Stage those doc updates and re-run git commit.');
    console.error('    3. If this commit is a pure internal refactor with zero user/architecture doc impact, run:');
    console.error('         DOCS_SYNC_OK=1 git commit ...');
    console.error('       (Do NOT use --no-verify.)\n');
    process.exit(1);
  }

  if (result.bypassed) {
    console.log('[pre-commit] DOCS_SYNC_OK=1 acknowledged for code-only change.');
  }
  console.log('[pre-commit] Docs-sync, OKF 0.2, version parity, and rulebook checks passed.');
}

const isEntry =
  process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url));
if (isEntry) {
  main();
}
