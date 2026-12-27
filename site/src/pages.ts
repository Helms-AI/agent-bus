import { docsHref, type DocsManifest } from '@helms-ai/docs';
import type { PluginSiteConfig } from './types';

export interface Page {
  path: string;
  title: string;
  description: string;
  url: string;
  concept?: string;
}

// Use the same paths as the shared docs router and the generated agent index.
export function sitePages(site: PluginSiteConfig, docs: DocsManifest): Page[] {
  const page = (path: string, title: string, description: string): Page => ({
    path,
    title: path === '/' ? `${site.displayName} · ${title}` : `${title} · ${site.displayName}`,
    description,
    url: new URL(path, docs.siteUrl).href,
  });
  return [
    page('/', site.headline, site.summary),
    page('/docs', 'Documentation', 'Send your first local message, connect to a shared broker and integrate the CLI, MCP, SDK and extensions.'),
    page('/docs/graph', 'Knowledge graph', 'Explore connections between guides, protocol specifications, commands and skills.'),
    page('/docs/changelog', 'Documentation log', 'Review changes to the Agent Bus guides, examples and reference material.'),
    ...docs.concepts.map((item) => ({
      ...page(docsHref(item.key), item.title, item.description),
      concept: item.key,
    })),
  ];
}

export function pageMetadata(page: Page): ReadonlyMap<string, string> {
  return new Map([
    ['description', page.description],
    ['og:title', page.title],
    ['og:description', page.description],
    ['og:url', page.url],
    ['og:type', page.concept ? 'article' : 'website'],
    ['twitter:card', 'summary_large_image'],
  ]);
}
