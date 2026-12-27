// Run only at build time. Keep the full OKF corpus out of the client bundle.
import { mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { JSDOM } from 'jsdom';
import type { ReactElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { docsHref, type DocsVirtualModule } from '@helms-ai/docs';
import { PluginSiteTemplate } from '@helms-ai/ui';
import bundle from 'virtual:plugin-docs';
import site from '../plugin.site.json';
import { openSourceLink } from '../src/templates/GuideSite';
import { SITE_LINKS } from '../src/App';
import { pageMetadata, sitePages, type Page } from '../src/pages';

interface PageProps {
  page: Page;
}

function Metadata({ page }: PageProps): ReactElement {
  return <>
    <title>{page.title}</title>
    <link rel="canonical" href={page.url} />
    {Array.from(pageMetadata(page), ([key, content]) => key.startsWith('og:')
      ? <meta key={key} property={key} content={content} />
      : <meta key={key} name={key} content={content} />)}
  </>;
}

// The same compiler-rendered HTML powers DocsBrowser and /docs-data/*.json.
// Static navigation exposes every entry, including collapsed rails and long lists.
interface ReadingProps extends PageProps {
  readonly docs: DocsVirtualModule;
}

function ReadingView({ page, docs }: ReadingProps): ReactElement {
  const { inlineConcepts, manifest } = docs;
  if (page.concept) {
    const detail = inlineConcepts?.[page.concept];
    if (!detail) throw new Error(`Missing compiled article: ${page.concept}`);
    return <article>
      {!/<h1[ >]/.test(detail.html) && <h1>{detail.title}</h1>}
      <div dangerouslySetInnerHTML={{ __html: detail.html }} />
      <a href={`/docs-data/${detail.key}.json`}>Read this article as JSON</a>
    </article>;
  }
  if (page.path === '/docs/changelog') {
    return <>
      <h1>Documentation log</h1>
      {manifest.bundles.flatMap((bundle) => bundle.changelog.map((entry) =>
        <section key={bundle.id + entry.date}>
          <h2>{entry.date}</h2>
          <div dangerouslySetInnerHTML={{ __html: entry.html }} />
        </section>))}
    </>;
  }
  const graph = page.path === '/docs/graph';
  const concepts = new Map(manifest.concepts.map((item) => [item.key, item]));
  return <>
    <h1>{graph ? 'Knowledge graph' : 'Agent Bus documentation'}</h1>
    <p>{page.description}</p>
    {manifest.bundles.flatMap((bundle) => bundle.sections.map((section) =>
      <section key={bundle.id + section.id}>
        <h2>{section.title}</h2>
        <ul>{section.items.map((item) => {
          const detail = concepts.get(item.key);
          return <li key={item.key}>
            <a href={docsHref(item.key)}>{item.title}</a>
            {graph ? detail?.links.map((to) =>
              <span key={to}> → <a href={docsHref(to)}>{concepts.get(to)?.title}</a></span>
            ) : <p>{detail?.description}</p>}
          </li>;
        })}</ul>
      </section>))}
  </>;
}

// Native disclosures replace the client-only tabs and capability explorer.
// Keep the shared template's full capability table, with plain column labels.
function staticHome(html: string): string {
  const { document } = new JSDOM(html).window;
  const explorer = document.querySelector('[aria-label="Explore capabilities"]');
  if (!explorer) throw new Error('Missing homepage capability explorer');
  explorer.outerHTML = renderToStaticMarkup(
    <section className="static-installs" aria-label="Install Agent Bus">
      {site.harnesses.map(({ id, label, command, note, harnessPrompt }, index) =>
        <details key={id} open={index === 0}>
          <summary>{label}</summary>
          <p>Ask your harness</p>
          <blockquote>{harnessPrompt}</blockquote>
          <p>CLI</p>
          <pre><code>{command}</code></pre>
          <p>{note}</p>
        </details>)}
    </section>,
  );
  for (const button of document.querySelectorAll('th button')) {
    button.querySelector('[aria-hidden]')?.remove();
    button.replaceWith(button.textContent);
  }
  return document.body.innerHTML;
}

const staticConfig = {
  ...site,
  harnesses: [],
  quickstart: site.quickstart.map(({ title, command }) => ({ title, command })),
};
interface RenderOptions {
  readonly directory: string;
  readonly docs: DocsVirtualModule;
}

export function renderSite({ directory, docs }: RenderOptions): number {
  const { manifest } = docs;
  const pages = sitePages(site, manifest);
  const base = readFileSync(join(directory, 'index.html'), 'utf8');
  if (!base.includes('<title>Agent Bus</title>') || !base.includes('<div id="root"></div>')) {
    throw new Error('Expected a fresh Vite build with a page title and empty root');
  }
  for (const page of pages) {
    const template = renderToStaticMarkup(
      <PluginSiteTemplate
        config={staticConfig}
        meta={__PLUGIN_META__}
        docsConceptCount={manifest.conceptCount}
        isDocsView={page.path !== '/'}
        docsView={<div className="static-docs hd-prose"><ReadingView page={page} docs={docs} /></div>}
        {...SITE_LINKS}
        extraNavLinks={[openSourceLink(site.name), ...SITE_LINKS.extraNavLinks]}
      />,
    );
    const body = page.path === '/' ? staticHome(template) : template;
    // Use replacement functions so shell snippets containing dollar signs stay literal.
    const html = base
      .replace('<title>Agent Bus</title>', () => renderToStaticMarkup(<Metadata page={page} />))
      .replace('<div id="root"></div>', () => `<div id="root"><div data-static>${body}</div></div>`);
    const file = join(directory, page.path === '/' ? 'index.html' : page.path + '.html');
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, html);
  }

  const locations = pages.map(({ url }) => `  <url><loc>${url}</loc></url>`).join('\n');
  writeFileSync(join(directory, 'sitemap.xml'), `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
${locations}
</urlset>
`);
  writeFileSync(join(directory, 'robots.txt'), `User-agent: *\nAllow: /\nSitemap: ${manifest.siteUrl}/sitemap.xml\n`);
  return pages.length;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const count = renderSite({ directory: 'dist', docs: bundle });
  console.log(`Rendered ${count} static pages for ${bundle.manifest.siteUrl}`);
}
