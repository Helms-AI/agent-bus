import type { ReactElement } from 'react';
import docsBundle from 'virtual:plugin-docs';
import siteConfig from '../plugin.site.json';
import { GuideSite, type GuideExtension, type GuideSiteProps } from './templates/GuideSite';
import type { PluginVersionMeta } from './types';

const FALLBACK_META: PluginVersionMeta = {
  name: siteConfig.name,
  version: siteConfig.version,
  tag: `v${siteConfig.version}`,
  commit: 'dev',
  builtAt: '2026-12-10T00:00:00Z',
  marketplace: siteConfig.marketplace,
  source: 'plugin.site.json',
};

const MARKETPLACE_ACTION = { label: 'Extension Marketplace', href: '/marketplace' };
export const SITE_LINKS = {
  extraNavLinks: [{ label: 'Marketplace', href: MARKETPLACE_ACTION.href, reload: true }],
  extraFooterLinks: [
    { label: 'First local exchange', href: '/docs/getting-started/first-exchange' },
    { label: 'Connect remotely', href: '/docs/getting-started/remote-connection' },
    { label: 'Developer integrations', href: '/docs/architecture/developer-integrations' },
    { label: 'Releases and migration', href: '/docs/reference/releases' },
    { label: 'llms-full.txt', href: '/llms-full.txt', reload: true },
    { label: 'docs.json', href: '/docs.json', reload: true },
    { ...MARKETPLACE_ACTION, reload: true },
    { label: 'Signed Extension Index', href: '/marketplace/index.json', reload: true },
  ],
  heroExtraAction: { label: 'Try a local exchange', href: '/docs/getting-started/first-exchange' },
} satisfies Pick<GuideSiteProps, 'extraNavLinks' | 'extraFooterLinks' | 'heroExtraAction'>;

// The optional guide shell takes its links from the extension.
function withMarketplace(extension: GuideExtension): GuideExtension {
  return {
    ...extension,
    navigation: [...extension.navigation, ...SITE_LINKS.extraNavLinks],
    footerLinks: [...(extension.footerLinks ?? []), ...SITE_LINKS.extraFooterLinks],
  };
}

export type AppProps = Partial<Pick<GuideSiteProps, 'config' | 'meta' | 'docs' | 'extension' | 'fleet'>>;

export function App({
  config = siteConfig,
  meta = typeof __PLUGIN_META__ !== 'undefined' ? __PLUGIN_META__ : FALLBACK_META,
  docs = docsBundle,
  extension,
  fleet,
}: AppProps = {}): ReactElement {
  return (
    <GuideSite
      config={config}
      meta={meta}
      docs={docs}
      extension={extension && withMarketplace(extension)}
      fleet={fleet}
      {...SITE_LINKS}
    />
  );
}
