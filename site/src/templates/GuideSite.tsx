import { useEffect, useLayoutEffect, useState, type MouseEvent, type ReactElement, type ReactNode } from 'react';
import {
  DocsBrowser,
  DocsSearchModal,
  useDocsRouter,
  type DocsVirtualModule,
  type FleetPluginLink,
} from '@helms-ai/docs';
import {
  PluginSiteTemplate,
  type PluginSiteHeroAction,
  type SiteFooterLink,
  type SiteNavLink,
} from '@helms-ai/ui';
import { ProductIdentity } from '../organisms/ProductIdentity';
import { GuideSearch, type SearchEntry } from '../organisms/GuideSearch';
import type { PluginSiteConfig, PluginVersionMeta } from '../types';
import { matchesSection, Shell } from './Shell';
import { sitePages, pageMetadata } from '../pages';
import '../styles/guide-site.css';

/** Leave the local docs router and open this plugin's entry in the shared directory. */
export function openSourceLink(name: PluginSiteConfig['name']): SiteNavLink {
  const anchor = name === 'plugin-site-template' ? '' : '#' + encodeURIComponent(name);
  return { label: 'Open Source', href: 'https://helms.ai/open-source/' + anchor, reload: true };
}

export interface GuideExtension {
  navigation: readonly SiteNavLink[];
  entries: readonly SearchEntry[];
  renderPage: (path: string) => ReactNode;
  footerLinks?: readonly SiteFooterLink[];
}

export interface GuideSiteProps {
  config: PluginSiteConfig;
  meta: PluginVersionMeta;
  docs: DocsVirtualModule;
  extension?: GuideExtension | undefined;
  extraNavLinks?: readonly SiteNavLink[];
  extraFooterLinks?: readonly SiteFooterLink[];
  heroExtraAction?: PluginSiteHeroAction;
  /** Omit to use the shared docs directory. An empty list hides it. */
  fleet?: readonly FleetPluginLink[] | undefined;
}

// Wrapped breadcrumbs form a second sticky row above article headings.
function useDocsAnchor(path: string, isDocs: boolean): void {
  useLayoutEffect(() => {
    if (!isDocs) return;
    const bar = document.querySelector<HTMLElement>('.hd-workspace-bar');
    const shell = bar?.closest<HTMLElement>('.hd-shell');
    if (!bar || !shell) return;
    const measure = (): void => {
      shell.style.setProperty('--site-docs-bar-height', `${bar.offsetHeight}px`);
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(bar);
    return () => observer.disconnect();
  }, [path, isDocs]);

  useEffect(() => {
    if (!isDocs || !window.location.hash) return;
    const href = window.location.href;
    let id: string;
    try {
      id = decodeURIComponent(window.location.hash.slice(1));
    } catch {
      return;
    }
    // Wait for lazy article insertion, then correct the initial jump once
    // after the final font metrics settle. Never follow resizes or user input.
    const controller = new AbortController();
    const { signal } = controller;
    let frame: number | undefined;
    const observer = new MutationObserver(findHeading);
    const stop = (): void => {
      observer.disconnect();
      if (frame !== undefined) cancelAnimationFrame(frame);
      controller.abort();
    };
    function findHeading(): void {
      if (window.location.href !== href) return stop();
      const target = document.getElementById(id);
      if (!target) return;
      observer.disconnect();
      target.scrollIntoView?.({ block: 'start', behavior: 'instant' });
      if (!document.fonts) return stop();
      void document.fonts.ready.then(() => {
        if (signal.aborted) return;
        // ResizeObserver delivers the wrapped bar heights after layout in
        // the first frame. Apply the final offsets in the following frame.
        frame = requestAnimationFrame(() => {
          frame = requestAnimationFrame(() => {
            if (window.location.href === href && target.isConnected) {
              target.scrollIntoView?.({ block: 'start', behavior: 'instant' });
            }
            stop();
          });
        });
      });
    }
    for (const event of ['wheel', 'touchstart', 'pointerdown', 'keydown', 'hashchange']) {
      window.addEventListener(event, stop, { signal, passive: true, capture: true });
    }
    observer.observe(document.getElementById('main-content') ?? document.body, {
      subtree: true,
      childList: true,
    });
    findHeading();
    return stop;
  }, [path, isDocs]);
}

export function GuideSite({
  config,
  meta,
  docs,
  extension,
  fleet,
  extraNavLinks,
  extraFooterLinks,
  heroExtraAction,
}: GuideSiteProps): ReactElement {
  const { pathname, route, isDocs, navigate } = useDocsRouter();
  const path = pathname.replace(/\/+$/, '') || '/';
  const hasDocs = docs.manifest.conceptCount > 0;
  const [searchOpen, setSearchOpen] = useState(false);
  const showSearch = (): void => setSearchOpen(true);
  const hideSearch = (): void => setSearchOpen(false);
  const canSearch = hasDocs || Boolean(extension);

  useDocsAnchor(path, isDocs);
  useEffect(() => {
    const page = sitePages(config, docs.manifest).find((item) => item.path === path);
    if (!page || extension) return;
    // The shared template resets its generic title when the theme changes.
    const header = document.querySelector('nav[aria-label="Primary"]')?.closest('header');
    const search = header?.querySelector('button[aria-label$="Search documentation"]');
    const toggle = header?.querySelector('button[aria-label$="Toggle color theme"]');
    // Include the template's visible button text in its accessible names.
    const syncHeader = (): void => {
      document.title = page.title;
      if (search) search.setAttribute('aria-label', search.textContent + ' — Search documentation');
      if (toggle) toggle.setAttribute('aria-label', toggle.textContent + ' — Toggle color theme');
    };
    syncHeader();
    const theme = new MutationObserver(syncHeader);
    theme.observe(document.documentElement, { attributes: true, attributeFilter: ['data-theme'] });
    document.querySelector('link[rel="canonical"]')?.setAttribute('href', page.url);
    for (const [name, value] of pageMetadata(page)) {
      document.querySelector(`meta[name="${name}"], meta[property="${name}"]`)?.setAttribute('content', value);
    }
    return () => theme.disconnect();
  }, [config, docs.manifest, path, extension]);

  useEffect(() => {
    // DocsBrowser handles its own shortcuts on /docs and its descendants.
    if (isDocs || !canSearch) return;
    const handleKey = (event: KeyboardEvent): void => {
      if ((event.metaKey || event.ctrlKey) && event.key.toLowerCase() === 'k') {
        event.preventDefault();
        setSearchOpen(true);
      }
    };
    window.addEventListener('keydown', handleKey);
    return () => window.removeEventListener('keydown', handleKey);
  }, [isDocs, canSearch]);

  const browser = (
    <DocsBrowser
      key={docs.manifest.digest}
      manifest={docs.manifest}
      route={route}
      onNavigate={navigate}
      fleet={fleet}
      inlineConcepts={docs.inlineConcepts}
      initialSearchIndex={docs.searchIndex}
      searchOpen={!extension && searchOpen}
      onSearchOpenChange={setSearchOpen}
    />
  );

  if (!extension) {
    return (
      <>
        <PluginSiteTemplate
          config={config}
          meta={meta}
          hasDocs={hasDocs}
          docsConceptCount={docs.manifest.conceptCount}
          isDocsView={isDocs}
          docsView={browser}
          onNavigate={navigate}
          onSearchClick={hasDocs ? showSearch : undefined}
          extraNavLinks={[openSourceLink(config.name), ...(extraNavLinks ?? [])]}
          extraFooterLinks={extraFooterLinks}
          heroExtraAction={heroExtraAction}
        />
        {!isDocs && <ProductIdentity tag={meta.tag} />}
        {!isDocs && hasDocs && (
          <DocsSearchModal
            open={searchOpen}
            onClose={hideSearch}
            manifest={docs.manifest}
            initialSearchIndex={docs.searchIndex}
            onNavigate={navigate}
          />
        )}
      </>
    );
  }

  // Absolute guide links in published OKF prose should stay in the current
  // preview. Leave modified clicks, downloads and unrelated origins alone.
  const followGuideLink = (event: MouseEvent<HTMLDivElement>): void => {
    if (event.defaultPrevented || event.button !== 0 || event.metaKey || event.ctrlKey ||
        event.shiftKey || event.altKey || !(event.target instanceof Element)) return;
    const link = event.target.closest('a');
    if (!link || link.hasAttribute('download') || link.origin !== docs.manifest.siteUrl) return;
    if (!extension.navigation.some((section) => matchesSection(link.pathname, section))) return;
    event.preventDefault();
    navigate(link.pathname + link.search + link.hash);
  };

  return (
    <>
      <Shell
        config={config}
        meta={meta}
        navigate={navigate}
        path={path}
        isDocs={isDocs}
        onSearch={showSearch}
        sections={[openSourceLink(config.name), ...extension.navigation]}
        footerLinks={extension.footerLinks}
      >
        {isDocs ? <div onClick={followGuideLink}>{browser}</div> : extension.renderPage(path)}
      </Shell>
      {searchOpen && (
        <GuideSearch docs={docs} entries={extension.entries} onClose={hideSearch} navigate={navigate} />
      )}
    </>
  );
}
