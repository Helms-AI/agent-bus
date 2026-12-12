#!/usr/bin/env node
// Validates local deployment configuration across deploy.config.json, wrangler.jsonc,
// plugin.site.json, package.json, .npmrc, parent .claude-plugin/plugin.json (if present),
// local GitHub Actions workflows, .github/dependabot.yml, rulebook sync, and (optionally)
// GitHub Actions secrets, Dependabot secrets, and @helms-ai/* GitHub Packages visibility.
//
// Exits 0 cleanly when valid; exits 1 with exact diagnostics and remediation commands when
// anything is still templated, missing, or out of sync.

import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const PLACEHOLDER_RE = /__[A-Z0-9_]+__|<plugin-name>|<worker>/;
const DEPENDABOT_SECRET_RE = /\$\{\{\s*secrets\.([A-Z0-9_]+)\s*\}\}/g;
const DEFAULT_VAULT = {
  repository: 'Helms-AI/plugin-deploy-vault',
  file: 'vault/deploy-secrets.enc.json',
  workflow: 'provision-repo.yml',
};

function stripJsonc(raw) {
  return raw
    .replace(/\/\*[\s\S]*?\*\//g, '')
    .replace(/^\s*\/\/.*$/gm, '');
}

function readJson(filePath) {
  if (!fs.existsSync(filePath)) return null;
  try {
    return JSON.parse(fs.readFileSync(filePath, 'utf8'));
  } catch {
    return { __parseError: true };
  }
}

function readJsonc(filePath) {
  if (!fs.existsSync(filePath)) return null;
  try {
    return JSON.parse(stripJsonc(fs.readFileSync(filePath, 'utf8')));
  } catch {
    return { __parseError: true };
  }
}

export function extractRepoSlug(repoUrlOrRemote) {
  const raw = String(repoUrlOrRemote ?? '').trim();
  const ssh = raw.match(/^git@github\.com:([^/]+\/[^/]+?)(?:\.git)?$/);
  if (ssh) return ssh[1];
  const https = raw.match(/^https?:\/\/github\.com\/([^/]+\/[^/]+?)(?:\.git|\/.*)?$/);
  if (https) return https[1];
  if (/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(raw)) return raw;
  return '';
}

export function resolveRepoSlug(repoRoot, deployCfg = {}) {
  try {
    const raw = execFileSync('git', ['remote', 'get-url', 'origin'], {
      cwd: repoRoot,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
    }).trim();
    const slug = extractRepoSlug(raw);
    if (slug) return slug;
  } catch {
    // fallback to deploy.config.json repository
  }
  return extractRepoSlug(deployCfg?.repository);
}

export function parseDependabotSecretRefs(dependabotPath) {
  if (!fs.existsSync(dependabotPath)) return [];
  const raw = fs.readFileSync(dependabotPath, 'utf8');
  const names = new Set();
  for (const match of raw.matchAll(DEPENDABOT_SECRET_RE)) {
    if (match[1]) names.add(match[1]);
  }
  return [...names].sort();
}

function parseCliArgs(argv) {
  const opts = {
    siteDir: path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..'),
    allowTemplate: false,
    checkSecrets: false,
    skipRulebook: false,
    skipDocs: false,
    json: false,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === '--allow-template') opts.allowTemplate = true;
    else if (a === '--check-secrets' || a === '--check-github') opts.checkSecrets = true;
    else if (a === '--skip-rulebook') opts.skipRulebook = true;
    else if (a === '--skip-docs') opts.skipDocs = true;
    else if (a === '--json') opts.json = true;
    else if (a === '--site-dir' && argv[i + 1]) opts.siteDir = path.resolve(argv[++i]);
  }
  return opts;
}

/**
 * @typedef {{ checked: boolean, privatePackages: string[] }} PackageVisibility
 * @param {string} owner
 * @param {readonly string[]} orgDepNames
 * @returns {PackageVisibility}
 */
function checkPrivateOrgPackages(owner, orgDepNames) {
  if (!owner || orgDepNames.length === 0) return { checked: false, privatePackages: [] };
  try {
    const out = execFileSync(
      'gh',
      ['api', `orgs/${owner}/packages?package_type=npm&per_page=100`, '--paginate', '--jq', '.[] | [.name, .visibility] | @tsv'],
      { encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
    );
    const visibilityByName = new Map();
    for (const line of out.trim().split(/\r?\n/).filter(Boolean)) {
      const [name, vis] = line.split('\t');
      if (name && vis) visibilityByName.set(name, vis);
    }
    const privatePackages = [];
    let checked = true;
    for (const fullName of orgDepNames) {
      const pkgName = fullName.replace(/^@[^/]+\//, '');
      if (!visibilityByName.has(pkgName)) checked = false;
      if (visibilityByName.get(pkgName) === 'private') {
        privatePackages.push(fullName);
      }
    }
    return { checked, privatePackages };
  } catch {
    return { checked: false, privatePackages: [] };
  }
}

export function validateDeployConfig({
  siteDir,
  allowTemplate = false,
  checkSecrets = false,
  skipRulebook = false,
} = {}) {
  const absSite = path.resolve(siteDir || path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..'));
  const deployCfgPath = path.join(absSite, 'deploy.config.json');
  const deployCfg = readJson(deployCfgPath);

  const sitePathRel =
    deployCfg && !deployCfg.__parseError && deployCfg.sitePath && deployCfg.sitePath !== '.'
      ? String(deployCfg.sitePath).replace(/^\/+|\/+$/g, '')
      : '';
  const matchesSitePath =
    Boolean(sitePathRel) && absSite.replace(/\\/g, '/').endsWith(`/${sitePathRel}`);
  const fallbackParentManifest = path.resolve(absSite, '..', '.claude-plugin', 'plugin.json');
  const isSubdirSite = matchesSitePath || fs.existsSync(fallbackParentManifest);
  const repoRoot = matchesSitePath
    ? path.resolve(absSite, ...sitePathRel.split('/').map(() => '..'))
    : fs.existsSync(fallbackParentManifest)
      ? path.resolve(absSite, '..')
      : absSite;
  const pluginPathRel = (deployCfg && !deployCfg.__parseError && deployCfg.pluginPath) || '.';
  const parentManifestPath = path.resolve(repoRoot, pluginPathRel, '.claude-plugin', 'plugin.json');

  const errors = [];
  const warnings = [];
  const checks = [];
  const remediationCommands = [];

  if (!deployCfg || deployCfg.__parseError) {
    errors.push(`Missing or invalid ${path.relative(repoRoot, deployCfgPath)}`);
    return {
      ok: false,
      needsConfiguration: true,
      needsUserAction: true,
      repoRoot,
      siteDir: absSite,
      repoSlug: resolveRepoSlug(repoRoot, {}),
      vault: DEFAULT_VAULT,
      missingSecrets: [],
      missingActionsSecrets: [],
      missingDependabotSecrets: [],
      privateOrgPackages: [],
      remediationCommands,
      errors,
      warnings,
      checks,
    };
  }

  const vault = {
    repository: deployCfg.vault?.repository || DEFAULT_VAULT.repository,
    file: deployCfg.vault?.file || DEFAULT_VAULT.file,
    workflow: deployCfg.vault?.workflow || DEFAULT_VAULT.workflow,
  };
  const repoSlug = resolveRepoSlug(repoRoot, deployCfg);

  const rawDeployText = fs.readFileSync(deployCfgPath, 'utf8');
  const hasPlaceholders = PLACEHOLDER_RE.test(rawDeployText);
  const needsConfiguration = deployCfg.configured !== true || hasPlaceholders;

  if (needsConfiguration && !allowTemplate) {
    errors.push(
      'Deployment configuration is still using templated values (configured !== true or placeholder tokens present). Run configure-deploy before first deployment.',
    );
  } else {
    checks.push({
      check: 'deploy-config',
      ok: true,
      configured: deployCfg.configured === true,
      templateMode: Boolean(needsConfiguration && allowTemplate),
      vault: vault.repository,
    });
  }

  // Validate wrangler.jsonc
  const wranglerPath = path.join(absSite, 'wrangler.jsonc');
  const wranglerRaw = fs.existsSync(wranglerPath) ? fs.readFileSync(wranglerPath, 'utf8') : '';
  const wrangler = readJsonc(wranglerPath);
  if (!wrangler || wrangler.__parseError) {
    errors.push(`Missing or invalid ${path.relative(repoRoot, wranglerPath)}`);
  } else {
    if (/"account_id"\s*:/.test(wranglerRaw)) {
      errors.push('wrangler.jsonc must not hardcode account_id; supply CLOUDFLARE_ACCOUNT_ID via GitHub Actions secrets');
    }
    if (wrangler.assets?.directory !== './dist') {
      errors.push(`wrangler.jsonc assets.directory must be "./dist" (got "${wrangler.assets?.directory ?? ''}")`);
    }
    if (wrangler.assets?.not_found_handling !== 'single-page-application') {
      errors.push(
        `wrangler.jsonc assets.not_found_handling must be "single-page-application" for /docs routing (got "${wrangler.assets?.not_found_handling ?? ''}")`,
      );
    }
    if (!allowTemplate) {
      if (PLACEHOLDER_RE.test(wranglerRaw)) {
        errors.push('wrangler.jsonc still contains templated placeholder values');
      }
      if (deployCfg.cloudflare?.workerName && wrangler.name !== deployCfg.cloudflare.workerName) {
        errors.push(
          `wrangler.jsonc name ("${wrangler.name}") disagrees with deploy.config.json cloudflare.workerName ("${deployCfg.cloudflare.workerName}")`,
        );
      }
      const expectedDomain = deployCfg.cloudflare?.customDomain || '';
      const routePatterns = Array.isArray(wrangler.routes)
        ? wrangler.routes.map((r) => (typeof r === 'string' ? r : r?.pattern)).filter(Boolean)
        : [];
      if (expectedDomain && !routePatterns.includes(expectedDomain)) {
        errors.push(
          `wrangler.jsonc routes missing customDomain "${expectedDomain}" declared in deploy.config.json`,
        );
      }
      if (!expectedDomain && routePatterns.some((p) => PLACEHOLDER_RE.test(p))) {
        errors.push('wrangler.jsonc routes contains a templated domain placeholder');
      }
    }
    checks.push({ check: 'wrangler-jsonc', ok: true, workerName: wrangler.name });
  }

  // Validate plugin.site.json
  const siteCfgPath = path.join(absSite, 'plugin.site.json');
  const siteCfg = readJson(siteCfgPath);
  if (!siteCfg || siteCfg.__parseError) {
    errors.push(`Missing or invalid ${path.relative(repoRoot, siteCfgPath)}`);
  } else {
    const rawSiteCfg = fs.readFileSync(siteCfgPath, 'utf8');
    if (!allowTemplate) {
      if (PLACEHOLDER_RE.test(rawSiteCfg)) {
        errors.push('plugin.site.json still contains unreplaced placeholder values (e.g. <plugin-name> or __...__)');
      }
      if (deployCfg.pluginName && siteCfg.name !== deployCfg.pluginName) {
        errors.push(
          `plugin.site.json name ("${siteCfg.name}") disagrees with deploy.config.json pluginName ("${deployCfg.pluginName}")`,
        );
      }
      if (deployCfg.repository && siteCfg.repository !== deployCfg.repository) {
        errors.push(
          `plugin.site.json repository ("${siteCfg.repository}") disagrees with deploy.config.json repository ("${deployCfg.repository}")`,
        );
      }
      if (deployCfg.marketplace && siteCfg.marketplace !== deployCfg.marketplace) {
        errors.push(
          `plugin.site.json marketplace ("${siteCfg.marketplace}") disagrees with deploy.config.json marketplace ("${deployCfg.marketplace}")`,
        );
      }
      const expectedDomain = deployCfg.cloudflare?.customDomain || '';
      if ((siteCfg.customDomain || '') !== expectedDomain) {
        errors.push(
          `plugin.site.json customDomain ("${siteCfg.customDomain || ''}") disagrees with deploy.config.json cloudflare.customDomain ("${expectedDomain}")`,
        );
      }
    }
    checks.push({ check: 'plugin-site-json', ok: true, name: siteCfg.name, version: siteCfg.version });
  }

  // Validate package.json & @helms-ai packages
  const pkgPath = path.join(absSite, 'package.json');
  const pkg = readJson(pkgPath);
  const orgScope = deployCfg.orgDeps?.scope || '@helms-ai';
  if (orgScope !== '@helms-ai') errors.push('orgDeps.scope must be @helms-ai');
  let orgDepNames = [];
  if (!pkg || pkg.__parseError) {
    errors.push(`Missing or invalid ${path.relative(repoRoot, pkgPath)}`);
  } else {
    const deps = { ...(pkg.dependencies ?? {}), ...(pkg.devDependencies ?? {}) };
    if (!deps['@helms-ai/tokens']) errors.push('package.json must depend on @helms-ai/tokens');
    if (!deps['@helms-ai/ui']) errors.push('package.json must depend on @helms-ai/ui');
    if (!deps['@helms-ai/docs']) errors.push('package.json must depend on @helms-ai/docs');
    orgDepNames = Object.keys(deps).filter((n) => n.startsWith(`${orgScope}/`)).sort();
    if (!allowTemplate && siteCfg?.version && pkg.version !== siteCfg.version) {
      errors.push(`site package.json version ("${pkg.version}") disagrees with plugin.site.json ("${siteCfg.version}")`);
    }
    checks.push({ check: 'package-json', ok: true, version: pkg.version, orgDeps: orgDepNames });
  }

  // Validate .npmrc
  const npmrcPath = path.join(absSite, '.npmrc');
  if (!fs.existsSync(npmrcPath)) {
    errors.push('Missing .npmrc configuring @helms-ai:registry=https://npm.pkg.github.com');
  } else {
    const npmrc = fs.readFileSync(npmrcPath, 'utf8');
    if (!npmrc.includes('@helms-ai:registry=https://npm.pkg.github.com')) {
      errors.push('.npmrc must declare @helms-ai:registry=https://npm.pkg.github.com');
    }
    checks.push({ check: 'npmrc', ok: true });
  }

  // Cross-check parent plugin manifest & .gitignore when site/ is inside a plugin repository
  if (isSubdirSite) {
    const parentManifest = readJson(parentManifestPath);
    if (parentManifest && !parentManifest.__parseError) {
      if (!allowTemplate) {
        if (parentManifest.name && deployCfg.pluginName !== parentManifest.name) {
          errors.push(
            `deploy.config.json pluginName ("${deployCfg.pluginName}") disagrees with .claude-plugin/plugin.json name ("${parentManifest.name}")`,
          );
        }
        if (parentManifest.version && siteCfg?.version && parentManifest.version !== siteCfg.version) {
          errors.push(
            `site/plugin.site.json version ("${siteCfg.version}") disagrees with .claude-plugin/plugin.json version ("${parentManifest.version}")`,
          );
        }
      }
      checks.push({ check: 'parent-plugin-manifest', ok: true, name: parentManifest.name, version: parentManifest.version });
    }

    const rootGitignorePath = path.join(repoRoot, '.gitignore');
    if (fs.existsSync(rootGitignorePath)) {
      const gi = fs.readFileSync(rootGitignorePath, 'utf8');
      const relPrefix = sitePathRel || path.relative(repoRoot, absSite).replace(/\\/g, '/');
      const missingIgnores = [`${relPrefix}/node_modules/`, `${relPrefix}/dist/`, `${relPrefix}/.wrangler/`].filter(
        (p) => !gi.includes(p),
      );
      if (missingIgnores.length > 0) {
        warnings.push(`Root .gitignore missing site build entries: ${missingIgnores.join(', ')}`);
      }
    }
  }

  // Validate repo-local self-contained GitHub workflows & dependabot.yml
  const deployWfPath = path.join(repoRoot, '.github', 'workflows', 'deploy-site.yml');
  const syncDepsWfPath = path.join(repoRoot, '.github', 'workflows', 'sync-ryanhelms-deps.yml');
  const dependabotPath = path.join(repoRoot, '.github', 'dependabot.yml');
  const dependabotSecretRefs = parseDependabotSecretRefs(dependabotPath);

  if (!fs.existsSync(deployWfPath)) {
    errors.push('Missing local .github/workflows/deploy-site.yml');
  } else {
    const wf = fs.readFileSync(deployWfPath, 'utf8');
    if (wf.includes('ryanhelms/marketplace/.github/workflows/deploy-site.yml')) {
      errors.push('.github/workflows/deploy-site.yml must be self-contained and local, not referencing an external marketplace workflow');
    }
    if (!allowTemplate && PLACEHOLDER_RE.test(wf)) {
      errors.push('.github/workflows/deploy-site.yml still contains templated placeholder values');
    }
    checks.push({ check: 'local-deploy-workflow', ok: true });
  }

  if (!fs.existsSync(syncDepsWfPath)) {
    warnings.push('Missing local .github/workflows/sync-ryanhelms-deps.yml for automatic @helms-ai/* package updates');
  } else {
    const wf = fs.readFileSync(syncDepsWfPath, 'utf8');
    if (wf.includes('ryanhelms/marketplace/.github/workflows/sync-ryanhelms-deps.yml')) {
      errors.push('.github/workflows/sync-ryanhelms-deps.yml must be self-contained and local');
    }
    checks.push({ check: 'local-sync-deps-workflow', ok: true });
  }

  if (fs.existsSync(dependabotPath)) {
    checks.push({ check: 'dependabot-yml', ok: true, secretRefs: dependabotSecretRefs });
  }

  // Rulebook hub subscription and drift check
  if (!skipRulebook && deployCfg.rulebook?.checkInCi !== false) {
    const rulesConfigPath = path.join(repoRoot, '.rules', 'config.json');
    const embeddedSyncPath = path.join(repoRoot, '.rules', 'sync.mjs');
    const rulesCfg = readJson(rulesConfigPath);
    if (!rulesCfg || rulesCfg.__parseError) {
      warnings.push('Rulebook not initialized (.rules/config.json missing)');
    } else if (rulesCfg.hub?.name !== (deployCfg.rulebook?.hub || 'plugin-site-rulebook-hub')) {
      warnings.push(`Rulebook hub is "${rulesCfg.hub?.name || 'none'}", expected "${deployCfg.rulebook?.hub || 'plugin-site-rulebook-hub'}"`);
    }
    if (fs.existsSync(embeddedSyncPath)) {
      try {
        execFileSync(process.execPath, [embeddedSyncPath, '--check'], {
          cwd: repoRoot,
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'pipe'],
        });
        checks.push({ check: 'rulebook-sync', ok: true });
      } catch {
        errors.push('Rulebook projections are out of sync (run: node .rules/sync.mjs)');
      }
    }
  }

  // Optional GitHub Actions secrets, Dependabot secrets, and @helms-ai/* package visibility checks
  let missingActionsSecrets = [];
  let missingDependabotSecrets = [];
  let privateOrgPackages = [];
  if (checkSecrets && !allowTemplate) {
    const owner = orgScope.replace(/^@/, '');
    const pkgCheck = checkPrivateOrgPackages(owner, orgDepNames);
    privateOrgPackages = pkgCheck.privatePackages;

    const configuredActionsRequired = Array.isArray(deployCfg.requiredSecrets)
      ? deployCfg.requiredSecrets
      : ['CLOUDFLARE_API_TOKEN', 'CLOUDFLARE_ACCOUNT_ID'];
    // Only require PACKAGES_READ_TOKEN in Actions if private @helms-ai/* packages are detected
    // (or package visibility could not be verified)
    const effectiveActionsRequired = configuredActionsRequired.filter(
      (s) => s !== 'PACKAGES_READ_TOKEN' || !pkgCheck.checked || privateOrgPackages.length > 0,
    );
    if (privateOrgPackages.length > 0 && !effectiveActionsRequired.includes('PACKAGES_READ_TOKEN')) {
      effectiveActionsRequired.push('PACKAGES_READ_TOKEN');
    }

    const configuredDependabotRequired = Array.isArray(deployCfg.requiredDependabotSecrets)
      ? deployCfg.requiredDependabotSecrets
      : [];
    const effectiveDependabotRequired = [...new Set([...configuredDependabotRequired, ...dependabotSecretRefs])].sort();

    if (!repoSlug) {
      warnings.push('Could not determine GitHub owner/repo slug to verify secrets (ensure git remote origin is set)');
    } else {
      try {
        const actionsListed = execFileSync(
          'gh',
          ['secret', 'list', '-R', repoSlug, '--json', 'name', '--jq', '.[].name'],
          { cwd: repoRoot, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
        )
          .trim()
          .split(/\r?\n/)
          .filter(Boolean);
        const actionsSet = new Set(actionsListed);
        missingActionsSecrets = effectiveActionsRequired.filter((s) => !actionsSet.has(s));

        if (missingActionsSecrets.length > 0) {
          const pkgNote =
            missingActionsSecrets.includes('PACKAGES_READ_TOKEN') && privateOrgPackages.length > 0
              ? ` (private GitHub Packages: ${privateOrgPackages.join(', ')})`
              : '';
          errors.push(`Missing required GitHub Actions secrets on ${repoSlug}: ${missingActionsSecrets.join(', ')}${pkgNote}`);
        } else {
          checks.push({ check: 'github-actions-secrets', ok: true, verified: effectiveActionsRequired });
        }

        const vendorWfPath = path.join(repoRoot, '.github', 'workflows', 'vendor.yml');
        if (fs.existsSync(vendorWfPath) && !actionsSet.has('APP_PRIVATE_KEY')) {
          warnings.push(`Actions secret APP_PRIVATE_KEY is missing on ${repoSlug} (needed by .github/workflows/vendor.yml)`);
        }
      } catch {
        warnings.push(`Could not verify GitHub Actions secrets for ${repoSlug} via gh CLI`);
      }

      if (effectiveDependabotRequired.length > 0) {
        try {
          const depListed = execFileSync(
            'gh',
            ['secret', 'list', '--app', 'dependabot', '-R', repoSlug, '--json', 'name', '--jq', '.[].name'],
            { cwd: repoRoot, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
          )
            .trim()
            .split(/\r?\n/)
            .filter(Boolean);
          const depSet = new Set(depListed);
          missingDependabotSecrets = effectiveDependabotRequired.filter((s) => !depSet.has(s));
          if (missingDependabotSecrets.length > 0) {
            errors.push(
              `Missing required GitHub Dependabot secrets on ${repoSlug}: ${missingDependabotSecrets.join(', ')} (referenced by .github/dependabot.yml)`,
            );
          } else {
            checks.push({ check: 'github-dependabot-secrets', ok: true, verified: effectiveDependabotRequired });
          }
        } catch {
          warnings.push(`Could not verify GitHub Dependabot secrets for ${repoSlug} via gh CLI`);
        }
      }

      if (missingActionsSecrets.length > 0 || missingDependabotSecrets.length > 0) {
        remediationCommands.push(
          isSubdirSite ? 'npm run setup:github' : 'npm run setup:github',
          `gh workflow run ${vault.workflow} -R ${vault.repository} -f target_repo=${repoSlug}`,
        );
      }
    }
  }

  const ok = errors.length === 0;
  return {
    ok,
    needsConfiguration,
    needsUserAction: !ok,
    repoRoot,
    siteDir: absSite,
    repoSlug: repoSlug || null,
    pluginName: deployCfg.pluginName,
    workerName: deployCfg.cloudflare?.workerName ?? null,
    customDomain: deployCfg.cloudflare?.customDomain || null,
    vault,
    missingSecrets: missingActionsSecrets,
    missingActionsSecrets,
    missingDependabotSecrets,
    privateOrgPackages,
    remediationCommands,
    errors,
    warnings,
    checks,
  };
}

export async function validateDeployConfigAsync(options = {}) {
  const result = validateDeployConfig(options);
  if (options.skipDocs) return result;

  const deployCfg = readJson(path.join(result.siteDir, 'deploy.config.json'));
  if (!deployCfg || deployCfg.__parseError || deployCfg.docs?.checkInCi === false) {
    return result;
  }

  const checkCandidates = [
    path.join(result.siteDir, 'node_modules', '@helms-ai', 'docs', 'node', 'check.mjs'),
    path.join(result.repoRoot, 'node_modules', '@helms-ai', 'docs', 'node', 'check.mjs'),
  ];
  const checkModPath = checkCandidates.find((p) => fs.existsSync(p));
  if (!checkModPath) {
    result.warnings.push('Skipped OKF docs check (@helms-ai/docs not installed yet; run npm ci before validate:deploy).');
    return result;
  }

  const script = [
    'const { checkDocsSite } = await import(process.argv[1]);',
    'const opts = JSON.parse(process.argv[2]);',
    'const res = await checkDocsSite(opts);',
    'process.stdout.write(JSON.stringify(res));',
  ].join(' ');
  const stdout = execFileSync(
    process.execPath,
    [
      '--input-type=module',
      '-e',
      script,
      pathToFileURL(checkModPath).href,
      JSON.stringify({ siteDir: result.siteDir, repoRoot: result.repoRoot, deployConfig: deployCfg }),
    ],
    { cwd: result.repoRoot, encoding: 'utf8', stdio: ['ignore', 'pipe', 'pipe'] },
  );
  const docsResult = JSON.parse(stdout);

  for (const err of docsResult.errors) result.errors.push(err);
  for (const warn of docsResult.warnings) result.warnings.push(warn);
  result.checks.push({
    check: 'okf-docs',
    ok: docsResult.ok,
    bundles: docsResult.checkedBundles.length,
    looseFiles: docsResult.looseFiles.length,
  });
  result.ok = result.errors.length === 0;
  result.needsUserAction = !result.ok;
  return result;
}

if (process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url))) {
  const opts = parseCliArgs(process.argv.slice(2));
  const result = await validateDeployConfigAsync(opts);
  if (opts.json) {
    process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  } else if (result.ok) {
    console.log(
      `[validate-deploy-config] OK (${result.pluginName || 'template'} -> worker=${result.workerName || 'unset'}${result.customDomain ? `, domain=${result.customDomain}` : ''})`,
    );
    for (const w of result.warnings) console.warn(`[validate-deploy-config] WARN: ${w}`);
  } else {
    console.error('[validate-deploy-config] FAILED:');
    for (const e of result.errors) console.error(`  - ${e}`);
    for (const w of result.warnings) console.warn(`  ! WARN: ${w}`);
    if (result.remediationCommands.length > 0) {
      console.error('  Remediation:');
      for (const cmd of result.remediationCommands) console.error(`    ${cmd}`);
    }
  }
  if (!result.ok) process.exit(1);
}
