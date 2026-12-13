#!/usr/bin/env node
// Local deployment configurator built into the plugin website template.
// Replaces all templated placeholder values in deploy.config.json, wrangler.jsonc,
// plugin.site.json, package.json, index.html, and local .github/workflows/*.yml
// with repo-specific values, then immediately runs validate-deploy-config.mjs.

import { execFileSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { validateDeployConfig } from './validate-deploy-config.mjs';

function sanitizeSlug(v) {
  return String(v ?? '')
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, '-')
    .replace(/^-+|-+$/g, '');
}

function toDisplayName(slug) {
  return slug
    .split('-')
    .filter(Boolean)
    .map((w) => w[0].toUpperCase() + w.slice(1))
    .join(' ');
}

function tryGitRemote(cwd) {
  try {
    const raw = execFileSync('git', ['remote', 'get-url', 'origin'], {
      cwd,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'ignore'],
    }).trim();
    const ssh = raw.match(/^git@github\.com:([^/]+\/[^/]+?)(?:\.git)?$/);
    if (ssh) return `https://github.com/${ssh[1]}`;
    const https = raw.match(/^https:\/\/github\.com\/([^/]+\/[^/]+?)(?:\.git)?$/);
    if (https) return `https://github.com/${https[1]}`;
  } catch {
    // ignore
  }
  return '';
}

function readJson(p) {
  if (!fs.existsSync(p)) return null;
  try {
    return JSON.parse(fs.readFileSync(p, 'utf8'));
  } catch {
    return null;
  }
}

export function renderLocalDeployWorkflow({ sitePath = '.', pluginPath = '.' } = {}) {
  const siteRel = sitePath === '.' ? '.' : sitePath.replace(/^\/+|\/+$/g, '');
  const validateCmd =
    siteRel === '.'
      ? 'node scripts/validate-deploy-config.mjs'
      : `node ${siteRel}/scripts/validate-deploy-config.mjs --site-dir ${siteRel}`;

  const release = "github.event_name != 'pull_request' && github.ref == 'refs/heads/main' && github.repository != 'Helms-AI/plugin-site-template'";
  return `# Self-contained local Cloudflare Workers Static Assets deployment workflow.
# Runs dry-run validation & build on pull requests, and deploys version-tagged static assets on push to main.
name: deploy-site

on:
  pull_request:
    branches: [main]
  push:
    branches: [main]
  workflow_dispatch:

permissions:
  contents: read
  packages: read

concurrency:
  group: deploy-site-\${{ github.event.pull_request.number || 'production' }}
  cancel-in-progress: false

jobs:
  build:
    runs-on: ubuntu-latest
    outputs:
      name: \${{ steps.meta.outputs.name }}
      version: \${{ steps.meta.outputs.version }}
    env:
      SITE_PATH: "${siteRel}"
      PLUGIN_PATH: "${pluginPath}"
    steps:
      - uses: actions/checkout@v7
        with:
          fetch-depth: 0
          persist-credentials: false

      - uses: actions/setup-node@v7
        with:
          node-version: "24"

      - name: Install website dependencies
        working-directory: \${{ env.SITE_PATH }}
        env:
          NODE_AUTH_TOKEN: \${{ github.token }}
        run: npm ci --ignore-scripts --no-audit --no-fund

      - name: Validate local deployment configuration and OKF documentation
        run: |
          if [ "$GITHUB_REPOSITORY" = "Helms-AI/plugin-site-template" ]; then
            ${validateCmd} --allow-template
          else
            ${validateCmd}
          fi

      - name: Verify canonical rulebook projections
        run: |
          if [ -f ".rules/sync.mjs" ]; then
            node .rules/sync.mjs --check
          fi

      - name: Resolve plugin name and version
        id: meta
        run: |
          node - <<'EOF' >> "$GITHUB_OUTPUT"
          const fs = require('node:fs');
          const path = require('node:path');
          const { execSync } = require('node:child_process');

          const sitePath = process.env.SITE_PATH || '.';
          const pluginPath = process.env.PLUGIN_PATH || '.';
          const read = (p) => (fs.existsSync(p) ? JSON.parse(fs.readFileSync(p, 'utf8')) : null);

          const pluginJson = read(path.join(pluginPath, '.claude-plugin', 'plugin.json'));
          const siteCfg = read(path.join(sitePath, 'plugin.site.json'));
          const sitePkg = read(path.join(sitePath, 'package.json'));

          const name = pluginJson?.name || siteCfg?.name || sitePkg?.name || 'plugin-site';
          const version = pluginJson?.version || siteCfg?.version || sitePkg?.version || '0.0.0';
          const sha = process.env.GITHUB_SHA || execSync('git rev-parse HEAD', { encoding: 'utf8' }).trim();
          const shortSha = sha.slice(0, 7);
          const builtAt = execSync('git log -1 --format=%cI', { encoding: 'utf8' }).trim() || new Date().toISOString();

          console.log(\`name=\${name}\`);
          console.log(\`version=\${version}\`);
          console.log(\`tag=v\${version}\`);
          console.log(\`short_sha=\${shortSha}\`);
          console.log(\`built_at=\${builtAt}\`);
          EOF

      - name: Typecheck, test, and build static website
        working-directory: \${{ env.SITE_PATH }}
        env:
          VITE_PLUGIN_NAME: \${{ steps.meta.outputs.name }}
          VITE_PLUGIN_VERSION: \${{ steps.meta.outputs.version }}
          VITE_RELEASE_TAG: \${{ steps.meta.outputs.tag }}
          VITE_GIT_SHA: \${{ steps.meta.outputs.short_sha }}
          VITE_BUILD_DATE: \${{ steps.meta.outputs.built_at }}
        run: |
          npm run typecheck
          npm test
          npm run build

      - name: Verify built dist/version.json and OKF docs endpoints
        working-directory: \${{ env.SITE_PATH }}
        env:
          EXPECTED_VERSION: \${{ steps.meta.outputs.version }}
        run: |
          node - <<'EOF'
            const fs = require("node:fs");
            const v = JSON.parse(fs.readFileSync("dist/version.json", "utf8"));
            if (v.version !== process.env.EXPECTED_VERSION) {
              console.error(\`version.json mismatch: got \${v.version}, expected \${process.env.EXPECTED_VERSION}\`);
              process.exit(1);
            }
            for (const f of ["dist/docs.json", "dist/docs-index.json", "dist/llms.txt", "dist/llms-full.txt"]) {
              if (!fs.existsSync(f)) {
                console.error(\`Missing required docs artifact: \${f}\`);
                process.exit(1);
              }
            }
            const docs = JSON.parse(fs.readFileSync("dist/docs.json", "utf8"));
            console.log("Verified dist/version.json & OKF docs:", { version: v.version, concepts: docs.conceptCount, bundles: docs.bundles.length });
          EOF

      - name: Save the verified website
        if: ${release}
        uses: actions/upload-artifact@v4
        with:
          name: verified-site
          path: \${{ env.SITE_PATH }}/dist/
          if-no-files-found: error
          retention-days: 3

  deploy:
    needs: build
    if: ${release}
    runs-on: ubuntu-latest
    env:
      SITE_PATH: "${siteRel}"
    steps:
      - uses: actions/checkout@v7
        with:
          persist-credentials: false
      - uses: actions/setup-node@v7
        with:
          node-version: "24"
      - name: Install the locked Wrangler version
        working-directory: \${{ env.SITE_PATH }}
        env:
          NODE_AUTH_TOKEN: \${{ github.token }}
        run: npm ci --ignore-scripts --no-audit --no-fund
      - uses: actions/download-artifact@v4
        with:
          name: verified-site
          path: \${{ env.SITE_PATH }}/dist
      - name: Check release identity
        working-directory: \${{ env.SITE_PATH }}
        env:
          PLUGIN_NAME: \${{ needs.build.outputs.name }}
          PLUGIN_VERSION: \${{ needs.build.outputs.version }}
        run: |
          jq -e --arg name "$PLUGIN_NAME" --arg version "$PLUGIN_VERSION" --arg commit "\${GITHUB_SHA:0:7}" \\
            '.name == $name and .version == $version and .commit == $commit' dist/version.json
      - name: Deploy to Cloudflare Workers Static Assets
        working-directory: \${{ env.SITE_PATH }}
        env:
          CLOUDFLARE_API_TOKEN: \${{ secrets.CLOUDFLARE_API_TOKEN }}
          CLOUDFLARE_ACCOUNT_ID: \${{ secrets.CLOUDFLARE_ACCOUNT_ID }}
          PLUGIN_NAME: \${{ needs.build.outputs.name }}
          PLUGIN_VERSION: \${{ needs.build.outputs.version }}
        run: |
          if [[ -z "$CLOUDFLARE_API_TOKEN" || -z "$CLOUDFLARE_ACCOUNT_ID" ]]; then
            echo "::error::Check the GitHub Actions secrets for $GITHUB_REPOSITORY with npm run setup:github."
            exit 1
          fi
          SHORT_SHA="\${GITHUB_SHA:0:7}"
          ./node_modules/.bin/wrangler deploy \\
            --tag "v\${PLUGIN_VERSION}-\${SHORT_SHA}" \\
            --message "Deploy \${PLUGIN_NAME} v\${PLUGIN_VERSION} (\${SHORT_SHA})"
`;
}

export function renderLocalSyncDepsWorkflow({
  sitePath = '.',
  dirs = ['.'],
  commitMode = 'direct',
} = {}) {
  const siteRel = sitePath === '.' ? '.' : sitePath.replace(/^\/+|\/+$/g, '');
  const scriptPath = siteRel === '.' ? 'scripts/sync-ryanhelms-deps.mjs' : `${siteRel}/scripts/sync-ryanhelms-deps.mjs`;
  const dirsCsv = dirs.join(',');
  // A bundled site acquires its docs and deployment files when scaffolded.
  const checkBundle = dirs.includes('templates/site') ? `
              if [ "$dir" = "templates/site" ]; then
                cd "$GITHUB_WORKSPACE"
                exec node scripts/verify-site-template.mjs "$dir"
              fi` : '';

  return `# Self-contained local workflow that automatically updates @helms-ai/* org packages
# on package notifications, on the daily schedule, or by manual dispatch.
name: sync-ryanhelms-deps

on:
  repository_dispatch:
    types: [ryanhelms-package-published]
  schedule:
    - cron: "0 7 * * *"
  workflow_dispatch:

permissions:
  contents: write
  pull-requests: write
  packages: read

concurrency:
  group: sync-ryanhelms-deps
  cancel-in-progress: false

jobs:
  sync:
    runs-on: ubuntu-latest
    env:
      HAS_APP_KEY: \${{ (github.repository_owner == 'Helms-AI' && secrets.HELMS_SITE_APP_PRIVATE_KEY != '') || (github.repository_owner == 'ryanhelms' && secrets.APP_PRIVATE_KEY != '') }}
      SYNC_DIRS: "${dirsCsv}"
      COMMIT_MODE: "${commitMode}"
    steps:
      - uses: actions/checkout@v7
        with:
          ref: main
          persist-credentials: false

      - uses: actions/setup-node@v7
        with:
          node-version: "24"

      - name: Check for newer @helms-ai/* packages
        id: check
        env:
          NODE_AUTH_TOKEN: \${{ github.token }}
        run: |
          node "${scriptPath}" --dirs "$SYNC_DIRS" --scope "@helms-ai" --github-output "$GITHUB_OUTPUT" || {
            echo "::error::Failed querying @helms-ai/* GitHub Packages. Grant this repository read access in each package’s Actions settings."
            exit 1
          }

      - name: Refresh lockfiles and verify builds
        id: verify
        if: steps.check.outputs.updated == 'true'
        continue-on-error: true
        env:
          NODE_AUTH_TOKEN: \${{ github.token }}
          TOUCHED_DIRS: \${{ steps.check.outputs.dirs }}
        run: |
          IFS=',' read -ra DIRS <<< "$TOUCHED_DIRS"
          for dir in "\${DIRS[@]}"; do
            test -f "$dir/package.json"
            echo "::group::install & verify $dir"
            (
              cd "$dir"
              npm install --no-audit --no-fund
              unset NODE_AUTH_TOKEN${checkBundle}
              npm run typecheck --if-present
              npm test --if-present
              npm run build --if-present
            )
            echo "::endgroup::"
          done

      - name: Mint GitHub App token
        id: app
        if: steps.check.outputs.updated == 'true' && env.HAS_APP_KEY == 'true' && github.event.repository.name != ''
        continue-on-error: true
        uses: actions/create-github-app-token@f418cff399f7aef4c2f0ad47e25ca7a6abbdd6fc # v3
        with:
          client-id: \${{ github.repository_owner == 'Helms-AI' && 'Iv23likTK8TV55XKzwy1' || 'Iv23li2Mun2CoUeFOX45' }}
          private-key: \${{ (github.repository_owner == 'Helms-AI' && secrets.HELMS_SITE_APP_PRIVATE_KEY) || (github.repository_owner == 'ryanhelms' && secrets.APP_PRIVATE_KEY) || '' }}
          owner: \${{ github.repository_owner }}
          repositories: \${{ github.event.repository.name }}
          permission-contents: write
          permission-pull-requests: write

      - name: Commit updated manifests and lockfiles
        if: steps.check.outputs.updated == 'true'
        env:
          SUMMARY: \${{ steps.check.outputs.summary }}
          TOUCHED_DIRS: \${{ steps.check.outputs.dirs }}
        run: |
          git config user.name "github-actions[bot]"
          git config user.email "41898282+github-actions[bot]@users.noreply.github.com"
          IFS=',' read -ra DIRS <<< "$TOUCHED_DIRS"
          FILES=()
          for dir in "\${DIRS[@]}"; do
            FILES+=("$dir/package.json")
            if [ -f "$dir/package-lock.json" ]; then FILES+=("$dir/package-lock.json"); fi
          done
          git add -- "\${FILES[@]}"
          git commit --only -m "chore(deps): sync @helms-ai packages" -m "$SUMMARY" -- "\${FILES[@]}"

      # Pushes with GITHUB_TOKEN skip downstream push workflows, including deploy-site.
      - name: Push verified App updates or open a pull request
        if: steps.check.outputs.updated == 'true'
        env:
          GH_TOKEN: \${{ steps.app.outputs.token || github.token }}
          DIRECT: \${{ env.COMMIT_MODE == 'direct' && steps.verify.outcome == 'success' && steps.app.outcome == 'success' && steps.app.outputs.token != '' }}
          SUMMARY: \${{ steps.check.outputs.summary }}
          VERIFY_OUTCOME: \${{ steps.verify.outcome }}
        run: |
          gh auth setup-git
          if [ "$DIRECT" = "true" ]; then
            git push origin HEAD:main
            exit 0
          fi
          if [ "$COMMIT_MODE" = "direct" ]; then
            echo "::warning::Direct updates require successful verification and a GitHub App token. Opening a pull request for review."
          fi
          BRANCH="chore/sync-ryanhelms-deps"
          PREVIOUS=$(git ls-remote --heads origin "refs/heads/$BRANCH" | cut -f1)
          git push --force-with-lease="refs/heads/$BRANCH:$PREVIOUS" origin "HEAD:refs/heads/$BRANCH"
          BODY=$(printf "Automatically updates @helms-ai/* packages to their latest GitHub Packages versions: %s\\n\\nVerification outcome: \\\`%s\\\`." "$SUMMARY" "$VERIFY_OUTCOME")
          OPEN_PR=$(gh pr list --head "$BRANCH" --state open --json number --jq '.[0].number // empty')
          if [ -n "$OPEN_PR" ]; then
            gh pr edit "$OPEN_PR" --body "$BODY"
            echo "Existing open PR updated on $BRANCH."
          else
            gh pr create \\
              --base main \\
              --head "$BRANCH" \\
              --title "chore(deps): sync @helms-ai packages" \\
              --body "$BODY"
          fi
`;
}

const IGNORED_MAJOR_TOOLCHAIN_DEPS = [
  'vite',
  '@vitejs/plugin-react',
  'vitest',
  'typescript',
  'jsdom',
  '@testing-library/jest-dom',
  '@types/node',
];

/**
 * @typedef {object} DependabotOptions
 * @property {string} [sitePath]
 * @property {boolean} [hasRootPackageJson]
 * @property {readonly string[]} [githubPackageDirs] Absolute Dependabot directory names.
 */

/** @param {string} repoRoot @param {string} sitePath @returns {string[]} */
function githubPackageDirectories(repoRoot, sitePath) {
  const dirs = new Set(['/', sitePath === '.' ? '/' : `/${sitePath}`, '/ui']);
  return [...dirs].filter((dir) => {
    const base = path.join(repoRoot, dir);
    const npmrc = path.join(base, '.npmrc');
    if (!fs.existsSync(path.join(base, 'package.json')) || !fs.existsSync(npmrc)) return false;
    return /^\s*@helms-ai:registry\s*=\s*https:\/\/npm\.pkg\.github\.com\/?\s*$/m.test(fs.readFileSync(npmrc, 'utf8'));
  });
}

/** @param {DependabotOptions} [options] @returns {string} */
export function renderDependabotConfig({ sitePath = '.', hasRootPackageJson = true, githubPackageDirs } = {}) {
  const siteRel = sitePath === '.' ? '.' : sitePath.replace(/^\/+|\/+$/g, '');
  const siteDir = siteRel === '.' ? '/' : `/${siteRel}`;
  const scoped = new Set(githubPackageDirs ?? [siteDir]);
  const dirs = new Set(hasRootPackageJson ? ['/', siteDir] : [siteDir]);
  if (scoped.has('/ui')) dirs.add('/ui');
  const ignoreBlock = IGNORED_MAJOR_TOOLCHAIN_DEPS.map(
    (dep) => `      - dependency-name: "${dep}"
        update-types:
          - "version-update:semver-major"`,
  ).join('\n');
  const blocks = [...dirs]
    .map(
      (dir) => `  - package-ecosystem: npm
    directory: ${dir}
    schedule:
      interval: weekly
    open-pull-requests-limit: 3
    groups:
      helms-ai-packages:
        patterns:
          - "@helms-ai/*"
      dev-toolchain:
        dependency-type: "development"
        update-types:
          - "minor"
          - "patch"
    ignore:
${ignoreBlock}
    commit-message:
      prefix: "chore(deps)"`,
    )
    .join('\n');
  return `version: 2
updates:
${blocks}
`;
}

export function configureDeploy({
  siteDir,
  repoRoot: explicitRepoRoot,
  pluginPath: explicitPluginPath,
  pluginName,
  displayName,
  repository,
  marketplace = 'ryanhelms/marketplace',
  marketplaceAlias = 'ryanhelms',
  workerName,
  customDomain,
  orgDepDirs,
  commitMode,
  dryRun = false,
} = {}) {
  const absSite = path.resolve(siteDir || path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..'));
  const existingDeploy = readJson(path.join(absSite, 'deploy.config.json')) || {};
  const existingSitePath =
    existingDeploy.sitePath && existingDeploy.sitePath !== '.'
      ? String(existingDeploy.sitePath).replace(/^\/+|\/+$/g, '')
      : '';
  const matchesExistingSitePath =
    Boolean(existingSitePath) &&
    absSite.replace(/\\/g, '/').endsWith(`/${existingSitePath}`);
  const fallbackParentManifest = path.resolve(absSite, '..', '.claude-plugin', 'plugin.json');
  const repoRoot = explicitRepoRoot
    ? path.resolve(explicitRepoRoot)
    : matchesExistingSitePath
      ? path.resolve(absSite, ...existingSitePath.split('/').map(() => '..'))
      : fs.existsSync(fallbackParentManifest)
        ? path.resolve(absSite, '..')
        : absSite;
  const sitePathRel =
    path.resolve(repoRoot) === absSite ? '.' : path.relative(repoRoot, absSite).replace(/\\/g, '/');
  const isSubdirSite = sitePathRel !== '.';
  const pluginPathRel = (explicitPluginPath || existingDeploy.pluginPath || '.').replace(/^\/+|\/+$/g, '') || '.';
  const parentManifestPath = path.resolve(repoRoot, pluginPathRel, '.claude-plugin', 'plugin.json');

  const parentManifest = fs.existsSync(parentManifestPath) ? readJson(parentManifestPath) : null;
  const existingSiteCfg = readJson(path.join(absSite, 'plugin.site.json')) || {};
  const existingPkg = readJson(path.join(absSite, 'package.json')) || {};

  const inferredName = sanitizeSlug(
    pluginName ||
      parentManifest?.name ||
      (existingSiteCfg.name && existingSiteCfg.name !== 'plugin-site-template' ? existingSiteCfg.name : '') ||
      path.basename(repoRoot),
  );
  if (!inferredName || inferredName === 'plugin-site-template') {
    throw new Error('Could not infer a repo-specific pluginName; pass --name <plugin-slug>');
  }

  const title = displayName || parentManifest?.displayName || toDisplayName(inferredName);
  const version = parentManifest?.version || existingSiteCfg.version || existingPkg.version || '0.1.0';
  const inferredRepo =
    repository ||
    (typeof parentManifest?.repository === 'string' ? parentManifest.repository : parentManifest?.repository?.url) ||
    tryGitRemote(repoRoot) ||
    `https://github.com/Helms-AI/${inferredName}`;
  const resolvedWorker = sanitizeSlug(workerName || `${inferredName}-site`);
  const resolvedDomain =
    customDomain !== undefined
      ? String(customDomain).trim()
      : existingDeploy.cloudflare?.customDomain || existingSiteCfg.customDomain || '';
  const hasRootPkg = fs.existsSync(path.join(repoRoot, 'package.json'));
  // Reconfiguring a site should keep its selected packages and review policy.
  // A copied template receives fresh defaults for its new location.
  const priorSync = existingDeploy.configured === true &&
    existingDeploy.pluginName === inferredName && existingDeploy.sitePath === sitePathRel
    ? existingDeploy.orgDeps : undefined;
  const defaults = isSubdirSite && hasRootPkg ? ['.', sitePathRel] : [sitePathRel];
  const resolvedDirs = Array.isArray(orgDepDirs) && orgDepDirs.length > 0
    ? orgDepDirs : priorSync?.dirs ?? defaults;
  const resolvedCommitMode = commitMode || priorSync?.commitMode || (isSubdirSite ? 'pr' : 'direct');
  if (!['direct', 'pr'].includes(resolvedCommitMode) || !Array.isArray(resolvedDirs) ||
      !resolvedDirs.length || !resolvedDirs.every((dir) => typeof dir === 'string' &&
        (dir === '.' || dir.split('/').every((part) => /^[\w.-]+$/.test(part) && part !== '..')))) {
    throw new Error('Expected repository-relative package directories and commit mode pr or direct.');
  }

  const joinRel = (a, b) => (!a || a === '.' ? b : `${a.replace(/\/+$/, '')}/${b}`);
  const detectDocsMounts = () => {
    if (Array.isArray(existingDeploy.docs?.mounts) && existingDeploy.docs.mounts.length > 0) {
      return existingDeploy.docs.mounts;
    }
    const mounts = [];
    const kbRel = joinRel(pluginPathRel, 'knowledge');
    if (fs.existsSync(path.resolve(repoRoot, kbRel, 'index.md'))) {
      mounts.push({ id: 'knowledge', label: 'Knowledge Base', kind: 'okf', path: kbRel });
    }
    const refsRel = joinRel(pluginPathRel, 'references');
    if (fs.existsSync(path.resolve(repoRoot, refsRel))) {
      mounts.push({ id: 'references', label: 'Plugin References', kind: 'markdown-tree', path: refsRel });
    }
    const skillsRel = joinRel(pluginPathRel, 'skills');
    const commandsRel = joinRel(pluginPathRel, 'commands');
    const agentsRel = joinRel(pluginPathRel, 'agents');
    const compMount = { id: 'components', label: 'Skills & Commands', kind: 'plugin-components' };
    if (fs.existsSync(path.resolve(repoRoot, skillsRel))) compMount.skillsPath = skillsRel;
    if (fs.existsSync(path.resolve(repoRoot, commandsRel))) compMount.commandsPath = commandsRel;
    if (fs.existsSync(path.resolve(repoRoot, agentsRel))) compMount.agentsPath = agentsRel;
    if (compMount.skillsPath || compMount.commandsPath || compMount.agentsPath) {
      mounts.push(compMount);
    }
    return mounts;
  };

  const nextDeployCfg = {
    configured: true,
    pluginName: inferredName,
    repository: inferredRepo,
    marketplace,
    marketplaceAlias,
    sitePath: sitePathRel,
    pluginPath: pluginPathRel,
    cloudflare: {
      workerName: resolvedWorker,
      customDomain: resolvedDomain,
      compatibilityDate: existingDeploy.cloudflare?.compatibilityDate || '2026-11-01',
    },
    docs: {
      format: existingDeploy.docs?.format || 'okf-0.2',
      root: existingDeploy.docs?.root || 'docs',
      mounts: detectDocsMounts(),
      checkInCi: existingDeploy.docs?.checkInCi ?? true,
      strictLooseDocs: existingDeploy.docs?.strictLooseDocs ?? true,
      ...(existingDeploy.docs?.hygieneRoot ? { hygieneRoot: existingDeploy.docs.hygieneRoot } : {}),
      ...(existingDeploy.docs?.ignorePaths ? { ignorePaths: existingDeploy.docs.ignorePaths } : {}),
    },
    rulebook: {
      hub: existingDeploy.rulebook?.hub || 'rulebook-global-hub',
      remote: existingDeploy.rulebook?.remote || 'https://github.com/ryanhelms/rulebook-global-hub.git',
      packs: existingDeploy.rulebook?.packs ?? ['plugin-full'],
      checkInCi: existingDeploy.rulebook?.checkInCi ?? true,
    },
    orgDeps: {
      scope: '@helms-ai',
      registry: 'https://npm.pkg.github.com',
      dirs: resolvedDirs,
      commitMode: resolvedCommitMode,
    },
    requiredSecrets: ['CLOUDFLARE_API_TOKEN', 'CLOUDFLARE_ACCOUNT_ID'],
  };

  const routesLine = resolvedDomain
    ? `,\n  "routes": [{ "pattern": "${resolvedDomain}", "custom_domain": true }]`
    : '';
  const nextWrangler = `{
  // Cloudflare Workers Static Assets configuration for ${inferredName}.
  // Keep account_id out of public repos: CI injects CLOUDFLARE_ACCOUNT_ID via secrets.
  "name": "${resolvedWorker}",
  "compatibility_date": "${nextDeployCfg.cloudflare.compatibilityDate}",
  "assets": {
    "directory": "./dist",
    "html_handling": "auto-trailing-slash",
    "not_found_handling": "single-page-application"
  }${routesLine},
  "observability": {
    "enabled": true
  }
}
`;

  const replaceTokens = (str) =>
    String(str ?? '')
      .replaceAll('<plugin-name>', inferredName)
      .replaceAll('__PLUGIN_NAME__', inferredName)
      .replaceAll('__WORKER_NAME__', resolvedWorker)
      .replaceAll('<worker>', resolvedWorker);

  const nextSiteCfg = {
    ...existingSiteCfg,
    name: inferredName,
    displayName: existingSiteCfg.displayName && existingSiteCfg.displayName !== 'Plugin Site Template' ? existingSiteCfg.displayName : title,
    version,
    marketplace,
    marketplaceAlias,
    repository: inferredRepo,
    license: parentManifest?.license || existingSiteCfg.license || 'MIT',
    customDomain: resolvedDomain,
    harnesses: Array.isArray(existingSiteCfg.harnesses)
      ? existingSiteCfg.harnesses.map((h) => ({
          ...h,
          command: replaceTokens(h.command),
          note: h.note ? replaceTokens(h.note) : h.note,
        }))
      : [],
  };

  const nextPkg = {
    ...existingPkg,
    name: `${inferredName}-site`,
    version,
    scripts: {
      ...(existingPkg.scripts ?? {}),
      'validate:deploy': existingPkg.scripts?.['validate:deploy'] || 'node scripts/validate-deploy-config.mjs',
      'validate:deploy:secrets':
        existingPkg.scripts?.['validate:deploy:secrets'] || 'node scripts/validate-deploy-config.mjs --check-secrets',
      'configure:deploy': existingPkg.scripts?.['configure:deploy'] || 'node scripts/configure-deploy.mjs',
      'setup:github': existingPkg.scripts?.['setup:github'] || 'node scripts/setup-github-deploy.mjs',
    },
  };

  const touched = [];
  if (!dryRun) {
    fs.writeFileSync(path.join(absSite, 'deploy.config.json'), `${JSON.stringify(nextDeployCfg, null, 2)}\n`, 'utf8');
    touched.push(path.relative(repoRoot, path.join(absSite, 'deploy.config.json')));

    fs.writeFileSync(path.join(absSite, 'wrangler.jsonc'), nextWrangler, 'utf8');
    touched.push(path.relative(repoRoot, path.join(absSite, 'wrangler.jsonc')));

    fs.writeFileSync(path.join(absSite, 'plugin.site.json'), `${JSON.stringify(nextSiteCfg, null, 2)}\n`, 'utf8');
    touched.push(path.relative(repoRoot, path.join(absSite, 'plugin.site.json')));

    fs.writeFileSync(path.join(absSite, 'package.json'), `${JSON.stringify(nextPkg, null, 2)}\n`, 'utf8');
    touched.push(path.relative(repoRoot, path.join(absSite, 'package.json')));

    const htmlPath = path.join(absSite, 'index.html');
    if (fs.existsSync(htmlPath)) {
      const html = fs.readFileSync(htmlPath, 'utf8').replace(/<title>[^<]*<\/title>/, `<title>${nextSiteCfg.displayName}</title>`);
      fs.writeFileSync(htmlPath, html, 'utf8');
      touched.push(path.relative(repoRoot, htmlPath));
    }

    const wfDir = path.join(repoRoot, '.github', 'workflows');
    fs.mkdirSync(wfDir, { recursive: true });
    fs.writeFileSync(
      path.join(wfDir, 'deploy-site.yml'),
      renderLocalDeployWorkflow({ sitePath: sitePathRel, pluginPath: pluginPathRel }),
      'utf8',
    );
    touched.push('.github/workflows/deploy-site.yml');

    fs.writeFileSync(
      path.join(wfDir, 'sync-ryanhelms-deps.yml'),
      renderLocalSyncDepsWorkflow({
        sitePath: sitePathRel,
        dirs: resolvedDirs,
        commitMode: resolvedCommitMode,
      }),
      'utf8',
    );
    touched.push('.github/workflows/sync-ryanhelms-deps.yml');

    const dependabotPath = path.join(repoRoot, '.github', 'dependabot.yml');
    fs.writeFileSync(dependabotPath, renderDependabotConfig({
      sitePath: sitePathRel,
      hasRootPackageJson: hasRootPkg,
      githubPackageDirs: githubPackageDirectories(repoRoot, sitePathRel),
    }), 'utf8');
    touched.push('.github/dependabot.yml');
  }

  const validation = dryRun
    ? { ok: true, dryRun: true }
    : validateDeployConfig({ siteDir: absSite, allowTemplate: false, checkSecrets: false });

  return {
    ok: validation.ok,
    dryRun,
    repoRoot,
    siteDir: absSite,
    config: nextDeployCfg,
    filesUpdated: touched,
    validation,
  };
}

if (process.argv[1] && path.resolve(process.argv[1]) === path.resolve(fileURLToPath(import.meta.url))) {
  const argv = process.argv.slice(2);
  const opts = {};
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a === '--dry-run') opts.dryRun = true;
    else if (a === '--site-dir' && argv[i + 1]) opts.siteDir = argv[++i];
    else if (a === '--repo-root' && argv[i + 1]) opts.repoRoot = argv[++i];
    else if (a === '--plugin-path' && argv[i + 1]) opts.pluginPath = argv[++i];
    else if (a === '--name' && argv[i + 1]) opts.pluginName = argv[++i];
    else if (a === '--display-name' && argv[i + 1]) opts.displayName = argv[++i];
    else if (a === '--repo' && argv[i + 1]) opts.repository = argv[++i];
    else if (a === '--worker' && argv[i + 1]) opts.workerName = argv[++i];
    else if (a === '--domain' && argv[i + 1]) opts.customDomain = argv[++i];
    else if (a === '--dirs' && argv[i + 1]) opts.orgDepDirs = argv[++i].split(',').map((s) => s.trim()).filter(Boolean);
    else if (a === '--commit-mode' && argv[i + 1]) opts.commitMode = argv[++i];
  }
  const result = configureDeploy(opts);
  process.stdout.write(`${JSON.stringify(result, null, 2)}\n`);
  if (!result.ok) process.exit(1);
}
