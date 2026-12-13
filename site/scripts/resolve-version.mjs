// Resolves the canonical plugin version and build metadata for Vite injection and dist/version.json.
// Resolution priority:
//   1. VITE_PLUGIN_VERSION env var (set by CI)
//   2. ../.claude-plugin/plugin.json (when hosted at <plugin-repo>/site/)
//   3. ./plugin.site.json ("version")
//   4. ./package.json ("version")
import { execSync } from 'node:child_process';
import fs from 'node:fs';
import path from 'node:path';

function readJsonIfExists(filePath) {
  if (!fs.existsSync(filePath)) return null;
  try {
    return JSON.parse(fs.readFileSync(filePath, 'utf8'));
  } catch {
    return null;
  }
}

function tryGit(cmd, cwd) {
  try {
    return execSync(cmd, { cwd, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }).trim();
  } catch {
    return '';
  }
}

export function resolveVersionMeta(siteRoot = process.cwd(), env = process.env) {
  const deployCfg = readJsonIfExists(path.resolve(siteRoot, 'deploy.config.json'));
  const sitePathRel = deployCfg?.sitePath && deployCfg.sitePath !== '.' ? String(deployCfg.sitePath).replace(/^\/+|\/+$/g, '') : '';
  const repoRoot = sitePathRel
    ? path.resolve(siteRoot, ...sitePathRel.split('/').map(() => '..'))
    : path.resolve(siteRoot, '..');
  const pluginPathRel = deployCfg?.pluginPath || '.';
  const parentPluginManifest =
    readJsonIfExists(path.resolve(repoRoot, pluginPathRel, '.claude-plugin', 'plugin.json')) ||
    readJsonIfExists(path.resolve(siteRoot, '..', '.claude-plugin', 'plugin.json'));
  const siteConfig = readJsonIfExists(path.resolve(siteRoot, 'plugin.site.json'));
  const sitePkg = readJsonIfExists(path.resolve(siteRoot, 'package.json'));

  const name =
    env.VITE_PLUGIN_NAME ||
    parentPluginManifest?.name ||
    siteConfig?.name ||
    sitePkg?.name ||
    'plugin-site';

  let version = '0.0.0';
  let source = 'fallback';
  if (env.VITE_PLUGIN_VERSION) {
    version = env.VITE_PLUGIN_VERSION.replace(/^v/, '');
    source = 'env';
  } else if (parentPluginManifest?.version) {
    version = String(parentPluginManifest.version).replace(/^v/, '');
    source = 'plugin.json';
  } else if (siteConfig?.version) {
    version = String(siteConfig.version).replace(/^v/, '');
    source = 'plugin.site.json';
  } else if (sitePkg?.version) {
    version = String(sitePkg.version).replace(/^v/, '');
    source = 'package.json';
  }

  const commit = (env.VITE_GIT_SHA || env.GITHUB_SHA || tryGit('git rev-parse --short HEAD', siteRoot) || 'dev').slice(0, 7);
  const builtAt = env.VITE_BUILD_DATE || tryGit('git log -1 --format=%cI', siteRoot) || new Date().toISOString();
  const tag = env.VITE_RELEASE_TAG || `v${version}`;
  const marketplace = siteConfig?.marketplace || 'Helms-AI/marketplace';

  return {
    name,
    version,
    tag,
    commit,
    builtAt,
    marketplace,
    source,
  };
}
