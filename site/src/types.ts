import type { SiteNavLink } from '@helms-ai/ui';

export interface HarnessInstall {
  id: string;
  label: string;
  command: string;
  note?: string;
}

export interface PluginCapability {
  kind: string;
  name: string;
  summary: string;
}

export interface QuickstartStep {
  title: string;
  command: string;
}

export interface ReleaseNote {
  version: string;
  date: string;
  summary: string;
}

export type GuideNavigation = SiteNavLink;

export interface GuideConfig {
  navigation: readonly GuideNavigation[];
}

export interface PluginSiteConfig {
  guide?: GuideConfig;
  name: string;
  displayName: string;
  version: string;
  headline: string;
  summary: string;
  marketplace: string;
  marketplaceAlias: string;
  repository: string;
  license: string;
  customDomain?: string;
  harnesses: HarnessInstall[];
  capabilities: PluginCapability[];
  quickstart: QuickstartStep[];
  releases: ReleaseNote[];
}

export interface PluginVersionMeta {
  name: string;
  version: string;
  tag: string;
  commit: string;
  builtAt: string;
  marketplace: string;
  source: string;
}
