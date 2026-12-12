import { useEffect, useState, type ReactElement, type ReactNode } from 'react';
import { SiteFooter, SiteHeader, type SiteFooterLink, type SiteNavLink } from '@helms-ai/ui';
import type { PluginSiteConfig, PluginVersionMeta } from '../types';

export interface ShellProps {
  config: PluginSiteConfig;
  meta: PluginVersionMeta;
  onSearch: () => void;
  navigate: (href: string) => void;
  path: string;
  isDocs: boolean;
  children: ReactNode;
  sections: readonly SiteNavLink[];
  footerLinks?: readonly SiteFooterLink[] | undefined;
}

export function matchesSection(path: string, link: SiteNavLink): boolean {
  const base = link.href.replace(/\/+$/, '') || '/';
  return !link.external && !link.reload && (path === base || path.startsWith(base + '/'));
}

// Use the same navigation on guide and documentation pages. Stock landing
// anchors such as #quickstart need not exist on a consumer's home page.
export function Shell({
  config,
  meta,
  onSearch,
  navigate,
  path,
  isDocs,
  children,
  sections,
  footerLinks = [],
}: ShellProps): ReactElement {
  const [theme, setTheme] = useState<'light' | 'dark'>(() =>
    document.documentElement.dataset.theme === 'light' ? 'light' : 'dark',
  );
  const current = sections
    .filter((link) => matchesSection(path, link))
    .sort((a, b) => b.href.length - a.href.length)[0];
  const links = sections.map((link) => ({ ...link, active: !isDocs && link === current }));

  useEffect(() => {
    document.documentElement.dataset.theme = theme;
    try {
      localStorage.setItem('helms-plugin-theme', theme);
    } catch {
      // Theme changes still work when storage is disabled.
    }
  }, [theme]);

  useEffect(() => {
    document.title = isDocs
      ? `${config.displayName} Docs · ${meta.tag}`
      : [current?.label, `${config.displayName} ${meta.tag}`].filter(Boolean).join(' · ');
  }, [config.displayName, meta.tag, current?.label, isDocs]);

  return (
    <div className={isDocs ? 'guide-shell portal reading' : 'guide-shell portal'}>
      <a className="guide-skip" href="#main-content">Skip to content</a>
      <SiteHeader
        brandName={config.displayName}
        versionTag={meta.tag}
        versionTitle={meta.commit}
        navLinks={[{ label: 'Documentation', href: '/docs', active: isDocs }, ...links]}
        onNavigate={navigate}
        onSearchClick={onSearch}
        theme={theme}
        onToggleTheme={() => setTheme((value) => (value === 'dark' ? 'light' : 'dark'))}
        repositoryUrl={config.repository}
      />
      <main id="main-content">{children}</main>
      <SiteFooter
        stateLabel={meta.tag}
        statusLabel={config.displayName + ' build'}
        statusItems={[
          { id: 'commit', label: 'commit', value: meta.commit, align: 'start' },
          { id: 'license', label: 'license', value: config.license, align: 'end' },
        ]}
        links={[
          { label: 'Documentation', href: '/docs' },
          { label: 'Knowledge graph', href: '/docs/graph' },
          { label: 'llms.txt', href: '/llms.txt', reload: true },
          { label: 'Full text', href: '/llms-full.txt', reload: true },
          ...footerLinks,
          { label: 'Source repository', href: config.repository, external: true },
          { label: 'version.json', href: '/version.json', reload: true },
        ]}
        onNavigate={navigate}
      />
    </div>
  );
}
