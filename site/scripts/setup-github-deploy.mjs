#!/usr/bin/env node
// Local GitHub deployment secret bootstrapper built into the plugin website template.
// Automatically provisions missing GitHub Actions & Dependabot secrets for this repo from the
// private AES-256-GCM encrypted vault (Helms-AI/plugin-deploy-vault), either by dispatching
// its GitHub Actions provisioner (requires zero local secret files or keys!) or by decrypting
// strictly in memory when FORGE_VAULT_KEY is provided.

import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { decryptVault, validateVaultEnvelope } from './vault-crypto.mjs';
import { resolveRepoSlug, validateDeployConfig } from './validate-deploy-config.mjs';

const DEFAULT_VAULT = {
  repository: 'Helms-AI/plugin-deploy-vault',
  file: 'vault/deploy-secrets.enc.json',
  workflow: 'provision-repo.yml',
};

function readJson(filePath) {
  if (!fs.existsSync(filePath)) return null;
  try {
    return JSON.parse(fs.readFileSync(filePath, 'utf8'));
  } catch {
    return null;
  }
}

function fetchVaultEnvelopeFromGitHub(vaultRepo, vaultFile) {
  const b64 = execFileSync('gh', ['api', `repos/${vaultRepo}/contents/${vaultFile}`, '--jq', '.content'], {
    encoding: 'utf8',
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  const raw = Buffer.from(b64.replace(/\s+/g, ''), 'base64').toString('utf8');
  return JSON.parse(raw);
}

function setGitHubSecret(repoSlug, name, value, app = 'actions') {
  const args = ['secret', 'set', name, '-R', repoSlug];
  if (app === 'dependabot') args.splice(2, 0, '--app', 'dependabot');
  execFileSync('gh', args, {
    input: value,
    encoding: 'utf8',
    stdio: ['pipe', 'pipe', 'pipe'],
  });
}

function sleepSync(ms) {
  Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, ms);
}

function waitForProvisionRun(vaultRepo, workflow, sinceMs, timeoutMs = 90000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    sleepSync(4000);
    try {
      const out = execFileSync(
        'gh',
        [
          'run',
          'list',
          '-R',
          vaultRepo,
          '--workflow',
          workflow,
          '--limit',
          '3',
          '--json',
          'databaseId,status,conclusion,createdAt,url',
        ],
        { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
      );
      const runs = JSON.parse(out);
      const match = runs.find((r) => Date.parse(r.createdAt) >= sinceMs - 15000);
      if (match && match.status === 'completed') {
        return {
          completed: true,
          ok: match.conclusion === 'success',
          conclusion: match.conclusion,
          runId: match.databaseId,
          url: match.url,
        };
      }
    } catch {
      // retry until timeout
    }
  }
  return { completed: false, ok: false, conclusion: 'timeout' };
}

export function setupGithubDeploy({
  siteDir,
  mode = 'auto',
  force = false,
  includeVendor,
  wait = true,
  dryRun = false,
  vaultFile,
  env = process.env,
} = {}) {
  const absSite = path.resolve(siteDir || path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..'));
  const deployCfg = readJson(path.join(absSite, 'deploy.config.json')) || {};
  const sitePathRel =
    deployCfg.sitePath && deployCfg.sitePath !== '.' ? String(deployCfg.sitePath).replace(/^\/+|\/+$/g, '') : '';
  const parentManifestPath = path.resolve(absSite, '..', '.claude-plugin', 'plugin.json');
  const repoRoot = sitePathRel
    ? path.resolve(absSite, ...sitePathRel.split('/').map(() => '..'))
    : fs.existsSync(parentManifestPath)
      ? path.resolve(absSite, '..')
      : absSite;
  const repoSlug = resolveRepoSlug(repoRoot, deployCfg);
  const vault = {
    repository: deployCfg.vault?.repository || DEFAULT_VAULT.repository,
    file: deployCfg.vault?.file || DEFAULT_VAULT.file,
    workflow: deployCfg.vault?.workflow || DEFAULT_VAULT.workflow,
  };
  const hasVendorWf = fs.existsSync(path.join(repoRoot, '.github', 'workflows', 'vendor.yml'));
  const wantVendor = includeVendor !== undefined ? Boolean(includeVendor) : hasVendorWf;

  const initial = validateDeployConfig({
    siteDir: absSite,
    allowTemplate: deployCfg.configured !== true,
    checkSecrets: !dryRun,
    skipRulebook: true,
  });

  if (initial.needsConfiguration && deployCfg.configured !== true) {
    return {
      ok: false,
      needsConfiguration: true,
      repoSlug: repoSlug || null,
      error: 'Repository deployment config still has templated placeholders. Run configure-deploy first.',
      validation: initial,
    };
  }

  if (
    !dryRun &&
    !force &&
    initial.missingActionsSecrets.length === 0 &&
    initial.missingDependabotSecrets.length === 0
  ) {
    return {
      ok: true,
      alreadyConfigured: true,
      mode: 'noop',
      repoSlug,
      vault,
      validation: initial,
    };
  }

  if (!repoSlug) {
    return {
      ok: false,
      error: 'Could not determine GitHub owner/repo slug (set git remote origin or repository in deploy.config.json).',
      vault,
    };
  }

  const chosenMode =
    mode !== 'auto'
      ? mode
      : env.FORGE_VAULT_KEY
        ? 'local'
        : env.CLOUDFLARE_API_TOKEN && env.CLOUDFLARE_ACCOUNT_ID
          ? 'env'
          : 'dispatch';

  if (dryRun) {
    return {
      ok: true,
      dryRun: true,
      mode: chosenMode,
      repoSlug,
      includeVendor: wantVendor,
      vault,
      command:
        chosenMode === 'dispatch'
          ? `gh workflow run ${vault.workflow} -R ${vault.repository} -f target_repo=${repoSlug} -f include_vendor=${wantVendor ? 'true' : 'false'}${force ? ' -f force_rotate=true' : ''}`
          : chosenMode === 'local'
            ? `Decrypt ${vault.repository}:${vault.file} in memory using FORGE_VAULT_KEY and push secrets to ${repoSlug}`
            : `Push exported env secrets directly to ${repoSlug} (Actions + Dependabot)`,
    };
  }

  if (chosenMode === 'dispatch') {
    let envelope;
    try {
      envelope = fetchVaultEnvelopeFromGitHub(vault.repository, vault.file);
    } catch (err) {
      return {
        ok: false,
        mode: 'dispatch',
        repoSlug,
        vault,
        error: `Could not read encrypted vault ${vault.repository}:${vault.file} via gh CLI (${err.message}). Ensure gh is authenticated and the private vault repository exists.`,
      };
    }

    const envCheck = validateVaultEnvelope(envelope);
    if (!envCheck.ok || !envCheck.initialized) {
      return {
        ok: false,
        mode: 'dispatch',
        repoSlug,
        vault,
        vaultInitialized: false,
        error: `Encrypted vault ${vault.repository}:${vault.file} is not initialized yet.`,
        nextSteps: [
          `Clone ${vault.repository} and run \`npm run vault:init\` with CLOUDFLARE_API_TOKEN, CLOUDFLARE_ACCOUNT_ID, PACKAGES_READ_TOKEN, and APP_PRIVATE_KEY.`,
          `Set FORGE_VAULT_KEY and VAULT_PROVISION_TOKEN as Actions secrets on ${vault.repository}.`,
          `Commit and push ${vault.file} to main — GitHub Actions will automatically provision all registered repos (or re-run \`npm run setup:github\`).`,
        ],
      };
    }

    const startedAt = Date.now();
    const dispatchArgs = [
      'workflow',
      'run',
      vault.workflow,
      '-R',
      vault.repository,
      '-f',
      `target_repo=${repoSlug}`,
      '-f',
      `include_vendor=${wantVendor ? 'true' : 'false'}`,
      '-f',
      `force_rotate=${force ? 'true' : 'false'}`,
      '-f',
      'register_repo=true',
    ];
    execFileSync('gh', dispatchArgs, { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] });

    const runResult = wait ? waitForProvisionRun(vault.repository, vault.workflow, startedAt) : { dispatched: true };
    const verified = wait
      ? validateDeployConfig({ siteDir: absSite, allowTemplate: false, checkSecrets: true, skipRulebook: true })
      : null;

    return {
      ok: wait ? Boolean(runResult.ok && verified?.ok) : true,
      mode: 'dispatch',
      repoSlug,
      vault,
      workflowRun: runResult,
      validation: verified,
    };
  }

  if (chosenMode === 'local') {
    const key = env.FORGE_VAULT_KEY;
    if (!key) {
      return {
        ok: false,
        mode: 'local',
        repoSlug,
        error: 'FORGE_VAULT_KEY environment variable is required for --mode local',
      };
    }
    const envelope = vaultFile
      ? readJson(path.resolve(vaultFile))
      : fetchVaultEnvelopeFromGitHub(vault.repository, vault.file);
    const payload = decryptVault(envelope, key);

    const actionsSet = [];
    for (const [name, value] of Object.entries(payload.actionsSecrets)) {
      if (name === 'APP_PRIVATE_KEY' && !wantVendor) continue;
      if (force || initial.missingActionsSecrets.includes(name) || (name === 'APP_PRIVATE_KEY' && wantVendor)) {
        setGitHubSecret(repoSlug, name, value, 'actions');
        actionsSet.push(name);
      }
    }
    const dependabotSet = [];
    for (const [name, value] of Object.entries(payload.dependabotSecrets)) {
      if (force || initial.missingDependabotSecrets.includes(name)) {
        setGitHubSecret(repoSlug, name, value, 'dependabot');
        dependabotSet.push(name);
      }
    }
    const verified = validateDeployConfig({ siteDir: absSite, allowTemplate: false, checkSecrets: true, skipRulebook: true });
    return {
      ok: verified.ok,
      mode: 'local',
      repoSlug,
      vault,
      actionsSet,
      dependabotSet,
      validation: verified,
    };
  }

  if (chosenMode === 'env') {
    const actionsSet = [];
    for (const name of ['CLOUDFLARE_API_TOKEN', 'CLOUDFLARE_ACCOUNT_ID', 'PACKAGES_READ_TOKEN', 'APP_PRIVATE_KEY']) {
      if (name === 'APP_PRIVATE_KEY' && !wantVendor) continue;
      const val = String(env[name] ?? '').trim();
      if (val && (force || initial.missingActionsSecrets.includes(name) || name === 'APP_PRIVATE_KEY')) {
        setGitHubSecret(repoSlug, name, val, 'actions');
        actionsSet.push(name);
      }
    }
    const dependabotSet = [];
    const depToken = String(env.DEPENDABOT_PACKAGES_READ_TOKEN || env.PACKAGES_READ_TOKEN || '').trim();
    if (depToken && (force || initial.missingDependabotSecrets.includes('PACKAGES_READ_TOKEN'))) {
      setGitHubSecret(repoSlug, 'PACKAGES_READ_TOKEN', depToken, 'dependabot');
      dependabotSet.push('PACKAGES_READ_TOKEN');
    }
    const verified = validateDeployConfig({ siteDir: absSite, allowTemplate: false, checkSecrets: true, skipRulebook: true });
    return {
      ok: verified.ok,
      mode: 'env',
      repoSlug,
      actionsSet,
      dependabotSet,
      validation: verified,
    };
  }

  return { ok: false, error: `Unknown setup mode "${chosenMode}" (expected auto|dispatch|local|env)` };
}

if (process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url))) {
  const argv = process.argv.slice(2);
  const opts = {};
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === '--dry-run') opts.dryRun = true;
    else if (a === '--force') opts.force = true;
    else if (a === '--no-wait') opts.wait = false;
    else if (a === '--include-vendor') opts.includeVendor = true;
    else if (a === '--no-vendor') opts.includeVendor = false;
    else if (a === '--mode' && argv[i + 1]) opts.mode = argv[++i];
    else if (a === '--site-dir' && argv[i + 1]) opts.siteDir = argv[++i];
    else if (a === '--vault-file' && argv[i + 1]) opts.vaultFile = argv[++i];
  }
  const result = setupGithubDeploy(opts);
  process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  if (!result.ok) process.exit(1);
}
