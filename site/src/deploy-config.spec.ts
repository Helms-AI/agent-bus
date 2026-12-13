import type { RulebookSubscription } from '../scripts/configure-deploy.mjs';
import { createHash } from 'node:crypto';
import deploy from '../deploy.config.json';
import project from '../../.rules/config.json';
import lock from '../../.rules/hub-lock.json';
import projections from '../../.rules/.manifest.json';
import vendor from '../../vendor.json';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, expect, it } from 'vitest';
import { configureDeploy, renderDependabotConfig } from '../scripts/configure-deploy.mjs';
import { setupGithubDeploy } from '../scripts/setup-github-deploy.mjs';
import { parseDependabotSecretRefs, validateDeployConfig } from '../scripts/validate-deploy-config.mjs';

describe('Local deployment configuration and validation', () => {
  const hub = 'rulebook-global-hub';
  const remote = 'https://github.com/ryanhelms/rulebook-global-hub.git';
  const packs = ['plugin-full'];
  const subscription: RulebookSubscription = { hub, remote, packs, checkInCi: true };

  it('locks only public plugin-full sources and excludes project instructions from the plugin', () => {
    expect(deploy.rulebook).toEqual(subscription);
    expect(project.hubs).toEqual([{ name: hub, remote, packs, enabled: true, include: [], exclude: [] }]);
    expect(lock.resolvedOrder).toEqual([hub]);
    expect(Object.keys(lock.hubs)).toEqual([hub]);
    expect(lock.hubs[hub]).toMatchObject({ remote, packs, parents: [], commit: expect.stringMatching(/^[a-f0-9]{40}$/) });
    const rules = path.resolve(process.cwd(), '..', '.rules');
    const files = fs.readdirSync(path.join(rules, 'hub'), { recursive: true, withFileTypes: true })
      .filter((entry) => !entry.isDirectory())
      .map((entry) => path.relative(rules, path.join(entry.parentPath, entry.name)).split(path.sep).join('/'));
    expect(files).toContain(`hub/${hub}/policies/git-guardrails.json`);
    expect(files).toContain(`hub/${hub}/global/core.md`);
    expect(files.sort()).toEqual(Object.keys(lock.files).sort());
    for (const [file, source] of Object.entries(lock.files)) {
      expect(source.hub).toBe(hub);
      expect(source.viaHubs).toEqual([]);
      expect(source.source).toMatch(/^(rules\/(global|stacks|workflows)\/[\w-]+\.md|policies\/git-guardrails\.json)$/);
      expect(file).toBe(`hub/${hub}/${source.source.replace(/^rules\//, '')}`);
      expect(createHash('sha256').update(fs.readFileSync(path.join(rules, file))).digest('hex')).toBe(source.sha256);
    }
    const projectOnly = ['.rules', ...projections.files.map((file) => file.split('/')[0])];
    for (const output of vendor.output) {
      expect(projectOnly).not.toContain(path.normalize(output).split(path.sep)[0]);
    }
  });

  it('defaults new sites to the public subscription and preserves explicit pack choices', () => {
    const siteDir = fs.mkdtempSync(path.join(os.tmpdir(), 'site-rulebook-'));
    try {
      const options = { siteDir, pluginName: 'demo', repository: 'https://github.com/Helms-AI/demo', dryRun: true };
      expect(configureDeploy(options).config.rulebook).toEqual(subscription);
      const custom = { ...subscription, packs: ['base'], checkInCi: false };
      fs.writeFileSync(path.join(siteDir, 'deploy.config.json'), JSON.stringify({ rulebook: custom }));
      expect(configureDeploy(options).config.rulebook).toEqual(custom);
    } finally {
      fs.rmSync(siteDir, { recursive: true, force: true });
    }
  });

  it('blocks unconfigured templated placeholders unless --allow-template is set', () => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'site-unconfigured-'));
    try {
      for (const f of ['wrangler.jsonc', 'plugin.site.json', 'package.json', '.npmrc', 'index.html']) {
        fs.copyFileSync(path.join(process.cwd(), f), path.join(tmp, f));
      }
      fs.writeFileSync(
        path.join(tmp, 'deploy.config.json'),
        JSON.stringify(
          {
            configured: false,
            pluginName: '__PLUGIN_NAME__',
            repository: 'https://github.com/Helms-AI/__PLUGIN_NAME__',
            marketplace: 'ryanhelms/marketplace',
            cloudflare: { workerName: '__WORKER_NAME__', customDomain: '' },
          },
          null,
          2,
        ),
      );
      fs.mkdirSync(path.join(tmp, '.github', 'workflows'), { recursive: true });
      fs.writeFileSync(path.join(tmp, '.github', 'workflows', 'deploy-site.yml'), 'name: deploy-site\n');

      const strict = validateDeployConfig({ siteDir: tmp, allowTemplate: false, skipRulebook: true });
      expect(strict.ok).toBe(false);
      expect(strict.needsConfiguration).toBe(true);

      const allowed = validateDeployConfig({ siteDir: tmp, allowTemplate: true, skipRulebook: true });
      expect(allowed.ok).toBe(true);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });

  it('validates the current site directory cleanly', () => {
    const deployCfg = JSON.parse(fs.readFileSync(path.join(process.cwd(), 'deploy.config.json'), 'utf8'));
    const res = validateDeployConfig({
      siteDir: process.cwd(),
      allowTemplate: deployCfg.configured !== true,
      skipRulebook: true,
    });
    expect(res.ok).toBe(true);
    expect(res).not.toHaveProperty('vault');
  });

  it.each([
    [undefined, 'Helms-AI/my-cool-plugin'],
    ['https://github.com/ryanhelms/my-cool-plugin', 'ryanhelms/my-cool-plugin'],
  ] as const)('configures and validates deployment for %s using %s', (repository, slug) => {
    const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'site-template-cfg-'));
    try {
      for (const f of ['deploy.config.json', 'wrangler.jsonc', 'plugin.site.json', 'package.json', '.npmrc', 'index.html']) {
        fs.copyFileSync(path.join(process.cwd(), f), path.join(tmp, f));
      }
      const res = configureDeploy({
        siteDir: tmp,
        repoRoot: tmp,
        pluginName: 'my-cool-plugin',
        repository,
        customDomain: 'my-cool-plugin.helms.ai',
      });
      expect(res.ok).toBe(true);
      expect(res.config.configured).toBe(true);
      expect(res.config.repository).toBe(`https://github.com/${slug}`);
      expect(res.config.cloudflare.workerName).toBe('my-cool-plugin-site');
      expect(res.config.cloudflare.customDomain).toBe('my-cool-plugin.helms.ai');
      expect(res.config).not.toHaveProperty('vault');
      expect(res.config.rulebook).toEqual(subscription);
      expect(res.config.requiredSecrets).toEqual(['CLOUDFLARE_API_TOKEN', 'CLOUDFLARE_ACCOUNT_ID']);

      const dependabotRefs = parseDependabotSecretRefs(path.join(tmp, '.github', 'dependabot.yml'));
      expect(dependabotRefs).toEqual([]);

      const validated = validateDeployConfig({ siteDir: tmp, allowTemplate: false, skipRulebook: true });
      expect(validated.ok).toBe(true);
      expect(validated.needsUserAction).toBe(false);

      const plan = setupGithubDeploy({ siteDir: tmp, dryRun: true });
      expect(plan.ok).toBe(true);
      expect(plan.mode).toBe('github');
      expect(plan.repoSlug).toBe(slug);
    } finally {
      fs.rmSync(tmp, { recursive: true, force: true });
    }
  });
});

describe('Dependabot registry scope', () => {
  it('keeps ordinary root updates independent of a nested site', () => {
    const cfg = renderDependabotConfig({ sitePath: '/site/' });
    expect(cfg).toContain('directory: /\n    schedule:');
    expect(cfg).toContain('directory: /site\n    schedule:');
    expect(renderDependabotConfig()).toContain('directory: /\n    schedule:');
    expect(renderDependabotConfig({ githubPackageDirs: [] })).not.toContain('registries:');
  });

  it('keeps mapped packages on native Dependabot authentication', () => {
    const repoRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'dependabot-scope-'));
    try {
      const siteDir = path.join(repoRoot, 'site');
      fs.mkdirSync(siteDir);
      for (const file of ['deploy.config.json', 'wrangler.jsonc', 'plugin.site.json', 'package.json', '.npmrc', 'index.html']) {
        fs.copyFileSync(path.join(process.cwd(), file), path.join(siteDir, file));
      }
      fs.writeFileSync(path.join(repoRoot, 'package.json'), '{}');
      fs.writeFileSync(path.join(repoRoot, '.npmrc'), 'registry=https://registry.npmjs.org/\n');
      fs.mkdirSync(path.join(repoRoot, 'ui'));
      fs.writeFileSync(path.join(repoRoot, 'ui', 'package.json'), '{}');
      fs.copyFileSync(path.join(siteDir, '.npmrc'), path.join(repoRoot, 'ui', '.npmrc'));
      const options = { siteDir, repoRoot, pluginName: 'demo', repository: 'https://github.com/Helms-AI/demo' };
      const configPath = path.join(repoRoot, '.github', 'dependabot.yml');
      configureDeploy(options);
      const cfg = fs.readFileSync(configPath, 'utf8');
      expect(cfg).toContain('directory: /\n    schedule:');
      expect(cfg).toContain('directory: /site\n    schedule:');
      expect(cfg).toContain('directory: /ui\n    schedule:');

      fs.copyFileSync(path.join(siteDir, '.npmrc'), path.join(repoRoot, '.npmrc'));
      configureDeploy(options);
      expect(fs.readFileSync(configPath, 'utf8')).toContain('directory: /\n    schedule:');
    } finally {
      fs.rmSync(repoRoot, { recursive: true, force: true });
    }
  });
});
