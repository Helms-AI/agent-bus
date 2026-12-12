import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, expect, it } from 'vitest';
import { configureDeploy, renderDependabotConfig } from '../scripts/configure-deploy.mjs';
import { setupGithubDeploy } from '../scripts/setup-github-deploy.mjs';
import { parseDependabotSecretRefs, validateDeployConfig } from '../scripts/validate-deploy-config.mjs';

describe('Local deployment configuration and validation', () => {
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
    expect(res.vault?.repository).toBe('Helms-AI/plugin-deploy-vault');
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
      expect(res.config.vault.repository).toBe('Helms-AI/plugin-deploy-vault');
      expect(res.config.requiredDependabotSecrets).toContain('PACKAGES_READ_TOKEN');

      const dependabotRefs = parseDependabotSecretRefs(path.join(tmp, '.github', 'dependabot.yml'));
      expect(dependabotRefs).toEqual(['PACKAGES_READ_TOKEN']);

      const validated = validateDeployConfig({ siteDir: tmp, allowTemplate: false, skipRulebook: true });
      expect(validated.ok).toBe(true);
      expect(validated.needsUserAction).toBe(false);

      const plan = setupGithubDeploy({ siteDir: tmp, dryRun: true, env: {} });
      expect(plan.ok).toBe(true);
      expect(plan.mode).toBe('dispatch');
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
    expect(cfg).toContain('directory: /site\n    registries:\n      - github-packages');
    expect(renderDependabotConfig()).toContain('directory: /\n    registries:\n      - github-packages');
    expect(renderDependabotConfig({ githubPackageDirs: [] })).not.toContain('registries:');
  });

  it('uses the registry mapping in each package directory during setup', () => {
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
      expect(cfg).toContain('directory: /site\n    registries:\n      - github-packages');
      expect(cfg).toContain('directory: /ui\n    registries:\n      - github-packages');

      fs.copyFileSync(path.join(siteDir, '.npmrc'), path.join(repoRoot, '.npmrc'));
      configureDeploy(options);
      expect(fs.readFileSync(configPath, 'utf8')).toContain('directory: /\n    registries:\n      - github-packages');
    } finally {
      fs.rmSync(repoRoot, { recursive: true, force: true });
    }
  });
});
