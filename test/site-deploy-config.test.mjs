import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import {
  configureDeploy,
  renderDependabotConfig,
  renderLocalDeployWorkflow,
  renderLocalSyncDepsWorkflow,
} from '../site/scripts/configure-deploy.mjs';
import {
  extractRepoSlug,
  validateDeployConfig,
  validateDeployConfigAsync,
} from '../site/scripts/validate-deploy-config.mjs';

const version = '1.4.2';
const repository = 'https://github.com/example-tools/sample-plugin';

/**
 * @typedef {{
 *   root: string,
 *   site: string,
 *   write: (path: string, value: object | string) => void,
 * }} SiteFixture
 */

/** @param {import('node:test').TestContext} t @returns {SiteFixture} */
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'site-config-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const site = join(root, 'site');
  /** @param {string} name @param {object | string} value */
  const write = (name, value) => {
    const path = join(root, name);
    mkdirSync(dirname(path), { recursive: true });
    writeFileSync(path, typeof value === 'string' ? value : JSON.stringify(value));
  };
  write('package.json', { name: 'sample-plugin', version });
  write('.claude-plugin/plugin.json', { name: 'sample-plugin', displayName: 'Sample Plugin', version, repository });
  write('site/package.json', { dependencies: { '@helms-ai/tokens': '^1', '@helms-ai/ui': '^1', '@helms-ai/docs': '^1' } });
  write('site/.npmrc', '@helms-ai:registry=https://npm.pkg.github.com\n');
  write('site/index.html', '<title>Template</title>');
  write('site/plugin.site.json', {
    name: 'plugin-site-template',
    displayName: 'Plugin Site Template',
    harnesses: [{ command: 'enable <plugin-name>', note: 'Deploy __WORKER_NAME__' }],
  });
  write('site/deploy.config.json', { docs: { checkInCi: false }, rulebook: { checkInCi: false } });
  write('knowledge/index.md', '# Sample bundle\n');
  write('skills/configure/SKILL.md', '# Configure\n');
  write('references/settings.md', '# Settings\n');
  return { root, site, write };
}

test('deployment configuration writes matching manifests, docs mounts, and local workflows', t => {
  const { root, site } = fixture(t);
  const preview = configureDeploy({
    siteDir: site, repoRoot: root, customDomain: 'sample.example.test', dryRun: true,
  });
  assert.equal(preview.ok, true);
  assert.deepEqual(preview.filesUpdated, []);
  assert.match(readFileSync(join(site, 'index.html'), 'utf8'), /Template/);

  const applied = configureDeploy({
    siteDir: site, repoRoot: root, customDomain: 'sample.example.test', orgDepDirs: ['site'], commitMode: 'direct',
  });
  assert.deepEqual(applied.validation.errors, []);
  assert.equal(applied.config.sitePath, 'site');
  assert.equal(applied.config.cloudflare.workerName, 'sample-plugin-site');
  assert.equal(applied.config.cloudflare.customDomain, 'sample.example.test');
  assert.deepEqual(applied.config.docs.mounts.map(mount => mount.kind), ['okf', 'markdown-tree', 'plugin-components']);
  assert.deepEqual(applied.config.orgDeps.dirs, ['site']);
  assert.equal(applied.config.orgDeps.commitMode, 'direct');

  const manifest = JSON.parse(readFileSync(join(site, 'plugin.site.json'), 'utf8'));
  assert.equal(manifest.version, version);
  assert.equal(manifest.repository, repository);
  assert.equal(manifest.harnesses[0].command, 'enable sample-plugin');
  assert.equal(manifest.harnesses[0].note, 'Deploy sample-plugin-site');
  assert.match(readFileSync(join(site, 'index.html'), 'utf8'), /<title>Sample Plugin<\/title>/);
  assert.match(readFileSync(join(root, '.github/workflows/deploy-site.yml'), 'utf8'), /SITE_PATH: "site"/);

  const resumed = configureDeploy({ siteDir: site, dryRun: true });
  assert.deepEqual(resumed.config.orgDeps, applied.config.orgDeps);
  assert.deepEqual(resumed.config.docs.mounts, applied.config.docs.mounts);
  assert.equal(resumed.repoRoot, root);
});

test('deployment validation diagnoses configuration drift locally', async t => {
  const { root, site, write } = fixture(t);
  assert.equal(configureDeploy({ siteDir: site, repoRoot: root, customDomain: 'sample.example.test' }).ok, true);

  write('site/wrangler.jsonc', {
    name: 'other-site',
    assets: { directory: './bad', not_found_handling: '404-page' },
    routes: [{ pattern: 'wrong.example.test' }],
  });
  write('site/plugin.site.json', { name: 'changed', repository: 'https://github.com/example-tools/other', version: '0.1.0' });
  write('site/.npmrc', 'registry=https://registry.npmjs.org\n');
  write('.gitignore', 'build/\n');
  write('.github/workflows/sync-ryanhelms-deps.yml', 'uses: /marketplace/.github/workflows/sync-ryanhelms-deps.yml');
  const validated = await validateDeployConfigAsync({ siteDir: site });
  assert.equal(validated.ok, false);
  assert.equal(validated.needsUserAction, true);
  for (const diagnostic of ['assets.directory', 'not_found_handling', 'workerName', 'routes missing customDomain',
    'plugin.site.json name', 'plugin.site.json repository', 'site package.json version',
    '.npmrc must declare', 'must be self-contained']) {
    assert(validated.errors.some(message => message.includes(diagnostic)), diagnostic);
  }
  assert(validated.warnings.some(message => message.includes('missing site build entries')));
});

test('site deployment rejects unknown package scopes and recognizes supported repository addresses', t => {
  const { root, site, write } = fixture(t);
  assert.throws(() => configureDeploy({ siteDir: site, repoRoot: root, orgDepDirs: ['../other'] }), /repository-relative/);
  assert.throws(() => configureDeploy({ siteDir: site, repoRoot: root, commitMode: 'push' }), /commit mode/);
  write('site/deploy.config.json', 'broken-json');
  const missing = validateDeployConfig({ siteDir: site });
  assert.equal(missing.needsConfiguration, true);
  assert(missing.errors.some(message => message.includes('Missing or invalid')));

  assert.equal(extractRepoSlug('git@github.com:example-tools/sample-plugin.git'), 'example-tools/sample-plugin');
  assert.equal(extractRepoSlug(repository + '/tree/main'), 'example-tools/sample-plugin');
  assert.equal(extractRepoSlug('example-tools/sample-plugin'), 'example-tools/sample-plugin');
  assert.equal(extractRepoSlug('https://example.test/sample-plugin'), '');

  assert.match(renderLocalDeployWorkflow({ sitePath: '.', pluginPath: 'plugins/one' }), /plugins\/one/);
  assert.match(renderLocalSyncDepsWorkflow({ sitePath: '.', dirs: ['templates/site'], commitMode: 'pr' }), /verify-site-template/);
  const dependabot = renderDependabotConfig({ sitePath: 'web', githubPackageDirs: ['web'], hasRootPackageJson: false });
  assert.match(dependabot, /directory: \/web/);
  assert(!dependabot.includes('directory: /\n'));
});

test('deployment CLI preserves scoped package choices and reports validation failures in both output modes', t => {
  const { root, site, write } = fixture(t);
  const configure = fileURLToPath(new URL('../site/scripts/configure-deploy.mjs', import.meta.url));
  const validate = fileURLToPath(new URL('../site/scripts/validate-deploy-config.mjs', import.meta.url));
  const args = [
    '--site-dir', site, '--repo-root', root, '--plugin-path', './',
    '--name', 'Sample Plugin', '--display-name', 'Release Site',
    '--repo', repository, '--worker', 'release-worker', '--domain', 'release.example.test',
    '--dirs', '.,site,', '--commit-mode', 'pr',
  ];
  const preview = spawnSync(process.execPath, [configure, ...args, '--dry-run'], { encoding: 'utf8' });
  assert.equal(preview.status, 0, preview.stderr);
  const result = JSON.parse(preview.stdout);
  assert.deepEqual(result.filesUpdated, []);
  assert.equal(result.config.pluginName, 'sample-plugin');
  assert.equal(result.config.cloudflare.workerName, 'release-worker');
  assert.deepEqual(result.config.orgDeps.dirs, ['.', 'site']);
  assert.equal(result.config.orgDeps.commitMode, 'pr');

  const apply = spawnSync(process.execPath, [configure, ...args], { encoding: 'utf8' });
  assert.equal(apply.status, 0, apply.stderr || apply.stdout);
  assert.match(readFileSync(join(site, 'index.html'), 'utf8'), /<title>Release Site<\/title>/);
  const verified = spawnSync(process.execPath, [validate, '--site-dir', site], { encoding: 'utf8' });
  assert.equal(verified.status, 0, verified.stderr);
  assert.match(verified.stdout, /worker=release-worker, domain=release.example.test/);

  write('site/wrangler.jsonc', '{invalid-json');
  const failed = spawnSync(process.execPath, [validate, '--site-dir', site, '--json'], { encoding: 'utf8' });
  assert.equal(failed.status, 1, failed.stderr);
  assert(JSON.parse(failed.stdout).errors.some(message => message.includes('Missing or invalid site/wrangler.jsonc')));
  const readable = spawnSync(process.execPath, [validate, '--site-dir', site], { encoding: 'utf8' });
  assert.equal(readable.status, 1);
  assert.match(readable.stderr, /FAILED:[\s\S]*Missing or invalid site\/wrangler\.jsonc/);
});

test('deployment validation includes rulebook and OKF diagnostics with their independent controls', async t => {
  const { root, site, write } = fixture(t);
  write('site/deploy.config.json', { docs: { checkInCi: true }, rulebook: { checkInCi: true, hub: 'release-hub' } });
  const configured = configureDeploy({ siteDir: site, repoRoot: root });
  assert.equal(configured.ok, true);
  assert(configured.validation.warnings.some(message => message.includes('Rulebook not initialized')));

  write('.rules/config.json', { version: 2, hub: { name: 'previous-hub' } });
  write('.rules/sync.mjs', 'process.exit(1);');
  write('node_modules/@helms-ai/docs/node/check.mjs', [
    'export async function checkDocsSite({ siteDir, repoRoot, deployConfig }) {',
    '  if (siteDir !== repoRoot + "/site" || deployConfig.pluginName !== "sample-plugin") throw new Error("wrong fixture paths");',
    '  return { ok: false, errors: ["Fixture docs error"], warnings: ["Fixture docs warning"],',
    '    checkedBundles: ["fixture"], looseFiles: ["loose.md"] };',
    '}',
  ].join('\n'));
  const invalid = await validateDeployConfigAsync({ siteDir: site });
  assert.equal(invalid.ok, false);
  assert(invalid.errors.includes('Fixture docs error'));
  assert(invalid.errors.some(message => message.includes('Rulebook projections are out of sync')));
  assert(invalid.warnings.includes('Fixture docs warning'));
  assert(invalid.warnings.some(message => message.includes('legacy v1/v2')));
  assert(invalid.warnings.some(message => message.includes('previous-hub') && message.includes('release-hub')));
  assert.deepEqual(invalid.checks.find(row => row.check === 'okf-docs'), {
    check: 'okf-docs', ok: false, bundles: 1, looseFiles: 1,
  });

  const docsOnly = await validateDeployConfigAsync({ siteDir: site, skipRulebook: true });
  assert.deepEqual(docsOnly.errors, ['Fixture docs error']);
  write('.rules/config.json', { version: 3, hubs: [{ name: 'release-hub' }, { name: 'disabled', enabled: false }] });
  write('.rules/sync.mjs', 'if (process.argv[2] !== "--check") process.exit(1);');
  const rulebookOnly = await validateDeployConfigAsync({ siteDir: site, skipDocs: true });
  assert.deepEqual(rulebookOnly.errors, []);
  assert.deepEqual(rulebookOnly.checks.find(row => row.check === 'rulebook-sync'), { check: 'rulebook-sync', ok: true });
});

test('deployment validation allows template preview and refuses mismatched GitHub origin for secret checks', t => {
  const { root, site, write } = fixture(t);
  const configured = configureDeploy({ siteDir: site, repoRoot: root });
  assert.equal(configured.ok, true);
  write('site/deploy.config.json', { ...configured.config, configured: false });
  const preview = validateDeployConfig({ siteDir: site, allowTemplate: true, checkSecrets: true });
  assert.equal(preview.ok, true);
  assert.equal(preview.needsConfiguration, true);
  assert.deepEqual(preview.checks.find(row => row.check === 'deploy-config'), {
    check: 'deploy-config', ok: true, configured: false, templateMode: true,
  });
  assert(validateDeployConfig({ siteDir: site }).errors.some(message => message.includes('templated values')));

  write('site/deploy.config.json', configured.config);
  for (const args of ['init -q', 'remote add origin https://github.com/example-tools/other-plugin']) {
    const git = spawnSync('git', args.split(' '), { cwd: root, encoding: 'utf8' });
    assert.equal(git.status, 0, git.stderr);
  }
  const mismatch = validateDeployConfig({ siteDir: site, checkSecrets: true });
  assert.equal(mismatch.ok, false);
  assert(mismatch.errors.some(message => message.includes('GitHub origin matches')));
  assert.deepEqual(mismatch.missingActionsSecrets, []);
});
