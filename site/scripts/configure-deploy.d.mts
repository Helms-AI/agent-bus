import type { DeployValidationResult } from './validate-deploy-config.mjs';

export function configureDeploy(opts?: {
  siteDir?: string;
  repoRoot?: string;
  pluginPath?: string;
  pluginName?: string;
  displayName?: string;
  repository?: string;
  marketplace?: string;
  marketplaceAlias?: string;
  workerName?: string;
  customDomain?: string;
  orgDepDirs?: string[];
  commitMode?: string;
  dryRun?: boolean;
}): {
  ok: boolean;
  dryRun: boolean;
  repoRoot: string;
  siteDir: string;
  config: {
    configured: boolean;
    pluginName: string;
    repository: string;
    marketplace: string;
    cloudflare: { workerName: string; customDomain: string; compatibilityDate: string };
    vault: { repository: string; file: string; workflow: string };
    requiredSecrets: string[];
    requiredDependabotSecrets: string[];
  };
  filesUpdated: string[];
  validation: DeployValidationResult | { ok: boolean; dryRun: boolean };
};

export function renderLocalDeployWorkflow(opts?: { sitePath?: string; pluginPath?: string }): string;
export function renderLocalSyncDepsWorkflow(opts?: {
  sitePath?: string;
  dirs?: string[];
  commitMode?: string;
}): string;
export interface DependabotOptions {
  sitePath?: string;
  hasRootPackageJson?: boolean;
  githubPackageDirs?: readonly string[];
}
export function renderDependabotConfig(opts?: DependabotOptions): string;
