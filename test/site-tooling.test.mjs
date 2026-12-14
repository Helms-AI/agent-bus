import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, statSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { delimiter, dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { checkVersionParity, evaluateStagedDocsParity } from '../site/scripts/check-docs-precommit.mjs';
import { checkGithubSecrets } from '../site/scripts/github-secrets.mts';
import { configureDeploy } from '../site/scripts/configure-deploy.mjs';
import { resolveVersionMeta } from '../site/scripts/resolve-version.mjs';
import { extractRepoSlug, parseDependabotSecretRefs, validateDeployConfig, validateDeployConfigAsync } from '../site/scripts/validate-deploy-config.mjs';

/** @typedef {{ root: string, site: string }} Fixture */

/** @param {import('node:test').TestContext} t @returns {Fixture} */
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-site-tools-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return { root, site: join(root, 'site') };
}

/** @param {string} file @param {string} content @param {boolean} [executable] */
function write(file, content, executable = false) {
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, content, { mode: executable ? 0o755 : 0o600 });
}

/** @param {string} file @param {unknown} value */
function json(file, value) {
  write(file, JSON.stringify(value));
}

/** @param {Fixture} target */
function prepareSite({ root, site }) {
  const repository = 'https://github.com/example/fixture';
  json(join(root, 'package.json'), { name: 'fixture' });
  json(join(root, '.claude-plugin', 'plugin.json'), {
    name: 'fixture', displayName: 'Fixture Product', version: '3.2.1', repository: { url: repository },
  });
  json(join(site, 'package.json'), {
    name: 'template', version: '0.0.0',
    dependencies: { '@helms-ai/tokens': '^1.0.0', '@helms-ai/ui': '^1.0.0', '@helms-ai/docs': '^1.0.0' },
  });
  json(join(site, 'plugin.site.json'), {
    name: 'plugin-site-template', displayName: 'Plugin Site Template',
    harnesses: [{ command: 'open <plugin-name>', note: 'Worker: __WORKER_NAME__' }, { command: 'open <worker>' }],
  });
  write(join(site, '.npmrc'), '@helms-ai:registry=https://npm.pkg.github.com\n');
  write(join(site, 'index.html'), '<title>Original</title>');
  write(join(root, '.gitignore'), 'site/node_modules/\nsite/dist/\nsite/.wrangler/\n');
  for (const folder of ['references', 'skills', 'commands', 'agents']) mkdirSync(join(root, folder));
  write(join(root, 'knowledge', 'index.md'), '');
  return repository;
}

/** @param {string} name @param {string} cwd @param {string[]} args @param {NodeJS.ProcessEnv} [env] */
function run(name, cwd, args, env = { PATH: process.env.PATH }) {
  const script = fileURLToPath(new URL(`../site/scripts/${name}`, import.meta.url));
  const result = spawnSync(process.execPath, [script, ...args], { cwd, env, encoding: 'utf8' });
  assert.ifError(result.error);
  return result;
}

test('site deployment dry run leaves files unchanged and apply derives coherent artifacts', (t) => {
  const target = fixture(t);
  const { root, site } = target;
  const repository = prepareSite(target);
  const options = { siteDir: site, repoRoot: root, workerName: 'fixture-preview', customDomain: 'docs.example.test' };
  const before = readFileSync(join(site, 'package.json'), 'utf8');
  const dry = configureDeploy({ ...options, dryRun: true });
  assert.deepEqual(dry.filesUpdated, []);
  assert.equal(readFileSync(join(site, 'package.json'), 'utf8'), before);
  assert.ok(!existsSync(join(site, 'deploy.config.json')));

  const applied = configureDeploy(options);
  assert.equal(applied.ok, true, JSON.stringify(applied.validation));
  assert.equal(applied.config?.repository, repository);
  assert.deepEqual(applied.config?.orgDeps?.dirs, ['.', 'site']);
  assert.equal(applied.config?.orgDeps?.commitMode, 'pr');
  assert.deepEqual(applied.config?.docs?.mounts?.map(({ kind }) => kind),
    ['okf', 'markdown-tree', 'plugin-components']);
  assert.match(readFileSync(join(site, 'wrangler.jsonc'), 'utf8'), /"pattern": "docs\.example\.test"/);
  assert.match(readFileSync(join(site, 'index.html'), 'utf8'), /<title>Fixture Product<\/title>/);
  assert.match(readFileSync(join(site, 'plugin.site.json'), 'utf8'), /open fixture/);
  assert.match(readFileSync(join(site, 'plugin.site.json'), 'utf8'), /Worker: fixture-preview/);
  assert.ok(applied.filesUpdated.includes('.github/workflows/deploy-site.yml'));
  assert.deepEqual(parseDependabotSecretRefs(join(root, '.github', 'dependabot.yml')), []);

  const customized = configureDeploy({ ...options, orgDepDirs: ['site'], commitMode: 'direct' });
  assert.equal(customized.ok, true);
  const rerun = configureDeploy({ ...options, dryRun: true });
  assert.deepEqual(rerun.config?.orgDeps?.dirs, ['site']);
  assert.equal(rerun.config?.orgDeps?.commitMode, 'direct');
  assert.throws(() => configureDeploy({ ...options, orgDepDirs: ['../outside'], dryRun: true }),
    /repository-relative package directories/);
});

test('standalone site defaults to a direct dependency update and CLI planning is local', (t) => {
  const { root, site } = fixture(t);
  mkdirSync(site);
  const result = run('configure-deploy.mjs', root, [
    '--dry-run', '--site-dir', site, '--repo-root', site, '--plugin-path', '.',
    '--name', 'fixture', '--display-name', 'Title', '--repo', 'https://github.com/example/fixture',
    '--worker', 'fixture-preview', '--domain', '', '--dirs', ' . , ', '--commit-mode', 'direct',
  ]);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /fixture-preview/);
  assert.ok(!existsSync(join(site, 'deploy.config.json')));
  const standalone = configureDeploy({ siteDir: site, repoRoot: site, pluginName: 'fixture', dryRun: true });
  assert.equal(standalone.config?.orgDeps?.commitMode, 'direct');
  assert.deepEqual(standalone.config?.orgDeps?.dirs, ['.']);
});

test('site validation diagnoses drift across asset routes, versions, dependencies, and local workflows', (t) => {
  const target = fixture(t);
  const { root, site } = target;
  prepareSite(target);
  assert.equal(configureDeploy({ repoRoot: root, siteDir: site, customDomain: 'docs.example.test' }).ok, true);
  json(join(site, 'wrangler.jsonc'), {
    name: '__WORKER__', assets: { directory: './other', not_found_handling: '404-page' },
    routes: ['other.example.test', { pattern: 'extra.example.test' }],
  });
  json(join(site, 'plugin.site.json'), {
    name: '<plugin-name>', version: '9.9.0', marketplace: 'example/elsewhere', repository: 'example/elsewhere',
  });
  json(join(site, 'package.json'), { version: '1.0.0' });
  write(join(site, '.npmrc'), 'fund=false\n');
  write(join(root, '.gitignore'), 'build\n');
  write(join(root, '.github', 'workflows', 'deploy-site.yml'), 'uses: example/marketplace/.github/workflows/deploy-site.yml\n');
  write(join(root, '.github', 'workflows', 'sync-ryanhelms-deps.yml'),
    'uses: example/marketplace/.github/workflows/sync-ryanhelms-deps.yml\n');
  json(join(root, '.rules', 'config.json'), { hub: { name: 'different' } });
  write(join(root, '.rules', 'sync.mjs'), 'process.exitCode = 1;\n');

  const result = validateDeployConfig({ siteDir: site });
  assert.equal(result.ok, false);
  const diagnostics = result.errors.join('\n');
  for (const expected of [
    'assets.directory', 'single-page-application', 'placeholder', 'disagrees', 'routes missing customDomain',
    'must depend on @helms-ai/tokens', 'must depend on @helms-ai/ui', 'must depend on @helms-ai/docs',
    '.npmrc must declare', 'must be self-contained', 'out of sync',
  ]) {
    assert.ok(diagnostics.includes(expected), diagnostics);
  }
  assert.match(result.warnings.join('\n'), /missing site build entries/);
  assert.match(result.warnings.join('\n'), /legacy v1\/v2 format/);
});

test('site validation CLI returns structured diagnostics for broken JSON', (t) => {
  const { root, site } = fixture(t);
  write(join(site, 'deploy.config.json'), '{broken');
  const result = run('validate-deploy-config.mjs', root,
    ['--site-dir', site, '--skip-rulebook', '--skip-docs', '--allow-template', '--json']);
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stdout, /Missing or invalid deploy\.config\.json/);
  assert.equal(extractRepoSlug('git@github.com:example/fixture.git'), 'example/fixture');
  assert.equal(extractRepoSlug('https://github.com/example/fixture/releases'), 'example/fixture');
  assert.equal(extractRepoSlug('ftp://example.test/fixture'), '');
});

test('version metadata falls back from CI to plugin, site config, package, and defaults', (t) => {
  const { root, site } = fixture(t);
  mkdirSync(site);
  const fallback = resolveVersionMeta(site, {});
  assert.equal(fallback.source, 'fallback');
  assert.equal(fallback.commit, 'dev');
  assert.equal(fallback.tag, 'v0.0.0');
  json(join(site, 'package.json'), { name: 'fixture-package', version: '1.0.0' });
  write(join(site, 'plugin.site.json'), 'invalid json');
  assert.equal(resolveVersionMeta(site, {}).source, 'package.json');
  json(join(site, 'plugin.site.json'), { name: 'fixture-site', version: 'v2.0.0', marketplace: 'example/catalog' });
  const metadata = resolveVersionMeta(site, { GITHUB_SHA: 'abcdef0123456' });
  assert.equal(metadata.source, 'plugin.site.json');
  assert.equal(metadata.version, '2.0.0');
  assert.equal(metadata.commit, 'abcdef0');
  assert.equal(metadata.marketplace, 'example/catalog');
  json(join(root, '.claude-plugin', 'plugin.json'), { name: 'fixture-plugin', version: 'v3.0.0' });
  assert.equal(resolveVersionMeta(site, {}).source, 'plugin.json');
  const overridden = resolveVersionMeta(site, {
    VITE_PLUGIN_NAME: 'ci-fixture', VITE_PLUGIN_VERSION: 'v4.0.0', VITE_RELEASE_TAG: 'candidate',
    VITE_GIT_SHA: '12345678', VITE_BUILD_DATE: '2026-01-01T00:00:00Z',
  });
  assert.deepEqual(overridden, {
    name: 'ci-fixture', version: '4.0.0', tag: 'candidate', commit: '1234567',
    builtAt: '2026-01-01T00:00:00Z', marketplace: 'example/catalog', source: 'env',
  });
});

test('hook installer and Rulebook checker use their fixture checkout', (t) => {
  const { root, site } = fixture(t);
  mkdirSync(site);
  assert.equal(spawnSync('git', ['init', '-q', root]).status, 0);
  assert.equal(run('install-hooks.mjs', site, []).status, 1);
  const hook = join(root, '.githooks', 'pre-commit');
  write(hook, '#!/bin/sh\nexit 0\n');
  const installed = run('install-hooks.mjs', site, []);
  assert.equal(installed.status, 0, installed.stderr);
  const local = spawnSync('git', ['config', '--local', 'core.hooksPath'], { cwd: root, encoding: 'utf8' });
  assert.equal(local.stdout.trim(), '.githooks');
  assert.notEqual(statSync(hook).mode & 0o100, 0);
  const missing = run('check-rules.mjs', site, []);
  assert.equal(missing.status, 1);
  assert.match(missing.stderr, /Could not find/);
  write(join(root, '.rules', 'sync.mjs'), 'console.log(process.argv.slice(2).join(" "));\n');
  const checked = run('check-rules.mjs', site, []);
  assert.equal(checked.status, 0, checked.stderr);
  assert.equal(checked.stdout.trim(), '--check');
});

test('dependency sync resolves all scoped versions before writing and reuses repeated lookups', (t) => {
  const { root, site } = fixture(t);
  const bin = join(root, 'bin');
  const calls = join(root, 'npm.calls');
  const output = join(root, 'workflow-output');
  const dependencies = {
    '@example/tool': '^1.0.0', '@example/local': 'file:../lib', '@example/range': '>1',
    '@example/old': '3.0.0', unrelated: '1.0.0',
  };
  json(join(root, 'package.json'), { dependencies });
  json(join(site, 'package.json'), { devDependencies: { '@example/tool': '~1.1.0' } });
  json(join(site, 'deploy.config.json'), { sitePath: 'site', orgDeps: { dirs: ['.', 'site', '.'] } });
  write(join(bin, 'npm'), `#!/usr/bin/env node
const { appendFileSync } = require('node:fs');
const [, , action, name, property] = process.argv;
if (action !== 'view' || property !== 'version') process.exit(2);
appendFileSync(process.env.FIXTURE_NPM_CALLS, name + '\\n');
console.log(name === '@example/old' ? '2.0.0' : process.env.FIXTURE_NPM_REPLY);
`, true);
  const env = { PATH: [bin, process.env.PATH].join(delimiter), FIXTURE_NPM_CALLS: calls, FIXTURE_NPM_REPLY: '2.3.0' };
  const args = ['--scope', '@example', '--registry', 'https://registry.example.test', '--github-output', output];
  const dry = run('sync-ryanhelms-deps.mjs', site, [...args, '--dry-run'], env);
  assert.equal(dry.status, 0, dry.stderr);
  assert.match(dry.stdout, /"dryRun": true/);
  assert.equal(readFileSync(join(root, 'package.json'), 'utf8'), JSON.stringify({ dependencies }));
  assert.equal(readFileSync(calls, 'utf8'), '@example/tool\n@example/old\n');
  assert.match(readFileSync(output, 'utf8'), /updated=true/);
  const rejected = run('sync-ryanhelms-deps.mjs', root, args, { ...env, FIXTURE_NPM_REPLY: 'invalid version' });
  assert.equal(rejected.status, 1);
  assert.match(rejected.stderr, /Could not resolve @example\/tool/);
  assert.equal(readFileSync(join(root, 'package.json'), 'utf8'), JSON.stringify({ dependencies }));
  const applied = run('sync-ryanhelms-deps.mjs', root, args, env);
  assert.equal(applied.status, 0, applied.stderr);
  assert.match(readFileSync(join(root, 'package.json'), 'utf8'), /"@example\/tool": "\^2\.3\.0"/);
  assert.match(readFileSync(join(site, 'package.json'), 'utf8'), /"@example\/tool": "~2\.3\.0"/);
});

test('staged docs parity normalizes paths and permits changes to test files without docs', () => {
  const result = evaluateStagedDocsParity([
    '', './site/src/view.ts', 'lib/core.test.mjs', 'lib\\module.mjs', './plugins/sample/commands/create.md',
    '.rules/config.json', 'docs/transport.md',
  ]);
  assert.deepEqual(result.publicCodeFiles, ['lib/module.mjs', 'plugins/sample/commands/create.md']);
  assert.deepEqual(result.docsFiles, ['docs/transport.md']);
  assert.equal(result.needsDocsValidation, true);
  assert.equal(result.needsRulebookCheck, true);
  assert.equal(result.missingDocsParity, false);
  assert.deepEqual(evaluateStagedDocsParity(['internal/probe_test.go', 'test/site-tooling.test.mjs']).publicCodeFiles, []);
  assert.equal(evaluateStagedDocsParity(['lib/example.mjs'], { docsSyncOk: true }).bypassed, true);
});

test('pre-commit checks the staged fixture and blocks mismatched versions and missing docs', (t) => {
  const { root, site } = fixture(t);
  assert.equal(spawnSync('git', ['init', '-q', root]).status, 0);
  const noFiles = run('check-docs-precommit.mjs', root, []);
  assert.equal(noFiles.status, 0, noFiles.stderr);
  write(join(root, 'lib', 'surface.mjs'), 'export const fixture = true;\n');
  assert.equal(spawnSync('git', ['add', 'lib/surface.mjs'], { cwd: root }).status, 0);
  const requiredDocs = run('check-docs-precommit.mjs', root, []);
  assert.equal(requiredDocs.status, 1);
  assert.match(requiredDocs.stderr, /Docs-sync check FAILED/);
  assert.match(requiredDocs.stderr, /lib\/surface\.mjs/);
  const acknowledged = run('check-docs-precommit.mjs', root, [], { PATH: process.env.PATH, DOCS_SYNC_OK: '1' });
  assert.equal(acknowledged.status, 0, acknowledged.stderr);
  assert.match(acknowledged.stdout, /acknowledged for code-only change/);

  json(join(site, 'deploy.config.json'), { configured: true, pluginPath: '..' });
  json(join(root, '.claude-plugin', 'plugin.json'), { version: '3.0.0' });
  json(join(site, 'plugin.site.json'), { version: '2.0.0' });
  write(join(site, 'scripts', 'validate-deploy-config.mjs'), 'console.log("local docs validation");\n');
  write(join(root, 'sites', 'notes.txt'), 'Not a site\n');
  write(join(root, '.rules', 'sync.mjs'), 'console.log("local rules validation");\n');
  assert.deepEqual(checkVersionParity(root, ['test/only.test.mjs']), []);
  const parity = run('check-docs-precommit.mjs', root, [
    '--staged-files', ' .claude-plugin/plugin.json,site/plugin.site.json,.rules/config.json ',
  ]);
  assert.equal(parity.status, 1);
  assert.match(parity.stdout, /local docs validation/);
  assert.match(parity.stdout, /local rules validation/);
  assert.match(parity.stderr, /Version mismatch: .*3\.0\.0.*2\.0\.0/);
  json(join(site, 'plugin.site.json'), { version: '3.0.0' });
  const matched = run('check-docs-precommit.mjs', root, [
    '--staged-files', '.claude-plugin/plugin.json,site/plugin.site.json',
  ]);
  assert.equal(matched.status, 0, matched.stderr);
  assert.match(matched.stdout, /version parity.*checks passed/);
});

test('GitHub setup validates metadata without modifying repository settings', (t) => {
  const target = fixture(t);
  const { root, site } = target;
  const repository = prepareSite(target);
  assert.equal(configureDeploy({ siteDir: site, repoRoot: root, repository }).ok, true);
  const dry = run('setup-github-deploy.mjs', root, ['--site-dir', site, '--dry-run']);
  assert.equal(dry.status, 0, dry.stderr);
  assert.match(dry.stdout, /example\/fixture\/settings\/secrets\/actions/);
  const usage = run('setup-github-deploy.mjs', root, ['--unknown']);
  assert.equal(usage.status, 2);
  assert.match(usage.stderr, /only checks access/);

  write(join(root, '.github', 'dependabot.yml'), 'secret: ${{ secrets.FIXTURE_REGISTRY }}\n');
  write(join(root, '.github', 'workflows', 'vendor.yml'), 'app-private-key: ${{ secrets.APP_PRIVATE_KEY }}\n');
  const bin = join(root, 'bin');
  write(join(bin, 'gh'), `#!/usr/bin/env node
const [, , command, target] = process.argv;
if (command !== 'api') process.exit(2);
if (target === 'graphql') console.log('Organization');
else if (target.includes('/actions/organization-secrets?')) console.log('CLOUDFLARE_API_TOKEN');
else if (target.includes('/actions/secrets?')) console.log('CLOUDFLARE_API_TOKEN\\nCLOUDFLARE_ACCOUNT_ID');
else if (target.includes('/dependabot/secrets?')) console.log('OTHER');
else process.exit(3);
`, true);
  const checked = run('setup-github-deploy.mjs', root, ['--site-dir', site], {
    PATH: [bin, process.env.PATH].join(delimiter),
  });
  assert.equal(checked.status, 1, checked.stderr);
  assert.match(checked.stdout, /Repository secrets shadow shared Actions secrets/);
  assert.match(checked.stdout, /Missing repository Dependabot secrets.*FIXTURE_REGISTRY/);
  assert.match(checked.stdout, /Check APP_PRIVATE_KEY.*marketplace publishing/);
  assert.match(checked.stdout, /npm run setup:github/);

  assert.deepEqual(checkGithubSecrets({
    repoRoot: root, repoSlug: 'example/fixture', actions: ['CLOUDFLARE_ACCOUNT_ID'], dependabot: [], vendor: null,
  }, (_path, selector) => selector === '.owner.type' ? 'User' : 'cloudflare_account_id'), {
    missingActions: [], missingDependabot: [], shadowed: [], inherited: [], vendorMissing: false,
  });
  assert.throws(() => checkGithubSecrets({
    repoRoot: root, repoSlug: 'example/fixture', actions: [], dependabot: [], vendor: null,
  }, (_path, selector) => selector === '.owner.type' ? 'User' : '<invalid>'), /Unexpected secret metadata/);
});

test('the asynchronous deploy validator propagates diagnostics from the local docs checker', async (t) => {
  const target = fixture(t);
  const { root, site } = target;
  prepareSite(target);
  assert.equal(configureDeploy({ repoRoot: root, siteDir: site }).ok, true);
  const before = await validateDeployConfigAsync({ siteDir: site });
  assert.equal(before.ok, true);
  assert.match(before.warnings.join('\n'), /docs not installed yet/);

  const checker = join(root, 'node_modules', '@helms-ai', 'docs', 'node', 'check.mjs');
  write(checker, `export async function checkDocsSite(options) {
    if (options.deployConfig.pluginName !== 'fixture' || options.siteDir === options.repoRoot) {
      throw new Error('The docs checker must receive the site and deploy configuration.');
    }
    return {
      ok: false, errors: ['Fixture docs are invalid.'], warnings: ['Check fixture frontmatter.'],
      checkedBundles: ['docs'], looseFiles: ['docs/fixture.md'],
    };
  }\n`);
  const report = await validateDeployConfigAsync({ siteDir: site });
  assert.equal(report.ok, false);
  assert.equal(report.needsUserAction, true);
  assert.deepEqual(report.errors, ['Fixture docs are invalid.']);
  assert.ok(report.warnings.includes('Check fixture frontmatter.'));
  assert.deepEqual(report.checks.find(({ check }) => check === 'okf-docs'), {
    check: 'okf-docs', ok: false, bundles: 1, looseFiles: 1,
  });
  const cli = run('validate-deploy-config.mjs', root, ['--site-dir', site]);
  assert.equal(cli.status, 1);
  assert.match(cli.stderr, /Fixture docs are invalid/);
  assert.match(cli.stderr, /Check fixture frontmatter/);
  const skip = run('validate-deploy-config.mjs', root, ['--site-dir', site, '--skip-docs']);
  assert.equal(skip.status, 0, skip.stderr);
  assert.match(skip.stdout, /OK \(fixture/);
});

test('dependency sync rejects malformed configuration without invoking a registry', (t) => {
  const { root, site } = fixture(t);
  const command = 'sync-ryanhelms-deps.mjs';
  const bin = join(root, 'bin');
  const invoked = join(root, 'registry-invoked');
  write(join(bin, 'npm'), `#!/usr/bin/env node
require('node:fs').writeFileSync(process.env.FIXTURE_NPM_CALLS, 'invoked');
process.exitCode = 99;
`, true);
  const env = { PATH: [bin, process.env.PATH].join(delimiter), FIXTURE_NPM_CALLS: invoked };
  const options = [
    { args: ['--scope'], error: /Expected an option value/ },
    { args: ['--unknown', 'fixture'], error: /Unknown sync option/ },
    { args: ['--dirs', ','], error: /No dependency directories/ },
    { args: ['--dirs', 'absent'], error: /Missing absent\/package\.json/ },
  ];
  for (const { args, error } of options) {
    const rejected = run(command, root, args, env);
    assert.equal(rejected.status, 1);
    assert.match(rejected.stderr, error);
  }
  json(join(site, 'deploy.config.json'), { orgDeps: { dirs: 'site' } });
  const badDirs = run(command, root, [], env);
  assert.equal(badDirs.status, 1);
  assert.match(badDirs.stderr, /Invalid orgDeps\.dirs/);
  assert.ok(!existsSync(invoked));
});

test('template validation keeps missing assets visible and defers external metadata checks', (t) => {
  const { site } = fixture(t);
  json(join(site, 'deploy.config.json'), {
    configured: false, pluginName: '__PLUGIN_NAME__', orgDeps: { scope: '@unconfigured' },
  });
  write(join(site, 'wrangler.jsonc'), '// Invalid fixture configuration\n{\n');
  write(join(site, 'plugin.site.json'), 'invalid json');
  mkdirSync(join(site, 'config'));
  const result = validateDeployConfig({ siteDir: site, allowTemplate: true, checkSecrets: true, skipRulebook: true });
  assert.equal(result.needsConfiguration, true);
  assert.equal(result.needsUserAction, true);
  const errors = result.errors.join('\n');
  for (const diagnostic of ['wrangler.jsonc', 'plugin.site.json', 'package.json', '.npmrc', 'orgDeps.scope', 'deploy-site.yml']) {
    assert.ok(errors.includes(diagnostic), errors);
  }
  assert.deepEqual(result.missingSecrets, []);
  assert.equal(result.checks.find(({ check }) => check === 'deploy-config')?.templateMode, true);
});

test('site configuration detects private registry use without retaining credential values', (t) => {
  const { root, site } = fixture(t);
  prepareSite({ root, site });
  json(join(root, 'ui', 'package.json'), { name: 'fixture-console' });
  write(join(root, 'ui', '.npmrc'), '@helms-ai:registry=https://npm.pkg.github.com/\n');
  const configured = configureDeploy({ repoRoot: root, siteDir: site });
  assert.equal(configured.ok, true, JSON.stringify(configured.validation));
  const dependencies = readFileSync(join(root, '.github', 'dependabot.yml'), 'utf8');
  assert.match(dependencies, /directory: \/ui/);
  assert.match(dependencies, /directory: \/site/);
  assert.deepEqual(parseDependabotSecretRefs(join(root, '.github', 'dependabot.yml')), []);
});

test('nested site metadata follows its configured plugin path and retains selected docs mounts', (t) => {
  const { root } = fixture(t);
  const site = join(root, 'sites', 'manual');
  const plugin = join(root, 'plugins', 'sample');
  json(join(plugin, '.claude-plugin', 'plugin.json'), {
    name: 'sample', displayName: 'Sample Plugin', version: 'v3.4.5',
  });
  json(join(site, 'deploy.config.json'), {
    configured: true, pluginName: 'sample', sitePath: '/sites/manual/', pluginPath: 'plugins/sample',
    cloudflare: { customDomain: 'manual.example.test' },
    docs: {
      mounts: [{ id: 'selected', kind: 'okf', path: 'docs', label: 'Selected notes' }],
      hygieneRoot: 'docs',
      ignorePaths: ['docs/fixture.md'],
    },
    orgDeps: { dirs: ['sites/manual'], commitMode: 'direct' },
  });
  const metadata = resolveVersionMeta(site, {});
  assert.equal(metadata.name, 'sample');
  assert.equal(metadata.version, '3.4.5');
  const plan = configureDeploy({ siteDir: site, dryRun: true });
  assert.equal(plan.repoRoot, root);
  assert.equal(plan.config?.sitePath, 'sites/manual');
  assert.equal(plan.config?.pluginPath, 'plugins/sample');
  assert.equal(plan.config?.cloudflare?.customDomain, 'manual.example.test');
  assert.equal(plan.config?.docs?.hygieneRoot, 'docs');
  assert.deepEqual(plan.config?.docs?.ignorePaths, ['docs/fixture.md']);
  assert.deepEqual(plan.config?.docs?.mounts?.map(({ id }) => id), ['selected']);
});

test('registry sync forwards build authorization to the npm child via a private temporary config', (t) => {
  const { root } = fixture(t);
  const bin = join(root, 'bin');
  json(join(root, 'package.json'), { optionalDependencies: { '@example/tool': '2.0.0' } });
  write(join(bin, 'npm'), `#!/usr/bin/env node
const { readFileSync, statSync } = require('node:fs');
const args = process.argv.slice(2);
const index = args.indexOf('--userconfig');
if (index < 0) process.exit(2);
const file = args[index + 1];
const text = readFileSync(file, 'utf8');
if (text.includes(process.env.NODE_AUTH_TOKEN) || !text.includes(String.fromCharCode(36) + '{NODE_AUTH_TOKEN}')) {
  process.exit(3);
}
if ((statSync(file).mode & 0o077) !== 0) process.exit(4);
if (process.env.NODE_AUTH_TOKEN !== 'fixture authorization') process.exit(5);
console.log('2.0.0');
`, true);
  const env = { PATH: [bin, process.env.PATH].join(delimiter), GITHUB_TOKEN: 'fixture authorization' };
  const result = run('sync-ryanhelms-deps.mjs', root, [
    '--scope', '@example', '--registry', 'https://registry.example.test/',
  ], env);
  assert.equal(result.status, 0, result.stderr);
  assert.match(result.stdout, /"updated": false/);
  assert.doesNotMatch(result.stdout, /fixture authorization/);
});

test('GitHub metadata check reports unavailable access and missing deployment secrets without mutation', (t) => {
  const target = fixture(t);
  const { root, site } = target;
  prepareSite(target);
  assert.equal(configureDeploy({ repoRoot: root, siteDir: site }).ok, true);
  const bin = join(root, 'bin');
  const env = { PATH: [bin, process.env.PATH].join(delimiter) };
  const args = ['--site-dir', site];
  write(join(bin, 'gh'), '#!/bin/sh\nexit 3\n', true);
  const denied = run('setup-github-deploy.mjs', root, args, env);
  assert.equal(denied.status, 1);
  assert.match(denied.stdout, /Unable to verify GitHub secret metadata/);
  write(join(bin, 'gh'), `#!/usr/bin/env node
const target = process.argv[3];
if (target === 'graphql') console.log('Organization');
else if (target.includes('/organization-secrets?')) console.log('CLOUDFLARE_API_TOKEN');
`, true);
  const partial = run('setup-github-deploy.mjs', root, args, env);
  assert.equal(partial.status, 1);
  assert.match(partial.stdout, /Missing GitHub Actions secrets.*CLOUDFLARE_ACCOUNT_ID/);
  assert.match(partial.stdout, /"inheritedActionsSecrets": \[\s*"CLOUDFLARE_API_TOKEN"/);
});
