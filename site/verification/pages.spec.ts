import { readFileSync, statSync } from 'node:fs';
import { join } from 'node:path';
import { BrowserSearchEngine } from '@helms-ai/docs';
import { compileDocsArtifacts } from '@helms-ai/docs/compiler';
import { describe, expect, it } from 'vitest';
import site from '../plugin.site.json';
import { pageMetadata, sitePages } from '../src/pages';

const compiled = await compileDocsArtifacts({
  siteDir: process.cwd(),
  pluginName: site.name,
  version: __PLUGIN_META__.tag,
  builtAt: __PLUGIN_META__.builtAt,
});
const { manifest } = compiled;
const read = (path: string): string => readFileSync(join('dist', path), 'utf8');
const parser = new DOMParser();
const pages = sitePages(site, manifest);
const documents = new Map(pages.map(({ path }) => [
  path, parser.parseFromString(read(path === '/' ? 'index.html' : path + '.html'), 'text/html'),
]));

describe('published routes without JavaScript', () => {
  it('lists every canonical page once in the sitemap', () => {
    const xml = parser.parseFromString(read('sitemap.xml'), 'application/xml');
    const urls = Array.from(xml.querySelectorAll('url > loc'), (loc) => loc.textContent);
    expect(new Set(urls).size).toBe(manifest.conceptCount + 4);
    expect(urls.sort()).toEqual(pages.map(({ url }) => url).sort());
    expect(read('robots.txt')).toContain(`Sitemap: ${manifest.siteUrl}/sitemap.xml`);
  });

  it('provides every installer and quickstart as plain text without tab controls', () => {
    const home = documents.get('/');
    const commands = Array.from(home?.querySelectorAll('main code') ?? [], (item) => item.textContent);
    for (const { command } of [...site.harnesses, ...site.quickstart]) {
      expect(commands).toContain(command);
    }
    expect(home?.querySelector('main [role="tablist"], main th button')).toBeNull();
  });

  for (const page of pages) {
    it(`serves ${page.path} with unique metadata, readable content and working links`, () => {
      const doc = documents.get(page.path);
      if (!doc) throw new Error(page.path);
      expect(doc.title).toBe(page.title);
      expect(doc.querySelectorAll('link[rel=canonical]')).toHaveLength(1);
      expect(doc.querySelector('link[rel=canonical]')?.getAttribute('href')).toBe(page.url);
      for (const [name, value] of pageMetadata(page)) {
        const tags = doc.querySelectorAll(`meta[name="${name}"], meta[property="${name}"]`);
        expect(tags).toHaveLength(1);
        expect(tags[0]?.getAttribute('content')).toBe(value);
      }
      expect(doc.querySelectorAll('main h1')).toHaveLength(1);
      if (page.concept) {
        const detail = compiled.conceptPayloads.get(page.concept);
        if (!detail) throw new Error(page.concept);
        const article = doc.querySelector('main article > div');
        const expected = parser.parseFromString(detail.html, 'text/html');
        expect(article?.innerHTML).toBe(expected.body.innerHTML);
        expect(documents.get('/docs')?.querySelector(`a[href="${page.path}"]`)).toBeTruthy();
      }
      for (const link of doc.querySelectorAll('a[href], link[href], script[src]')) {
        const href = link.getAttribute('href') ?? link.getAttribute('src') ?? '';
        const target = new URL(href, page.url);
        expect(target.protocol, href).toBe('https:');
        if (target.origin !== manifest.siteUrl) continue;
        // These two routes are served by the separate extension marketplace.
        if (['/marketplace', '/marketplace/index.json'].includes(target.pathname)) continue;
        const destination = documents.get(target.pathname);
        if (destination && target.hash) {
          expect(destination.getElementById(decodeURIComponent(target.hash.slice(1))), href).toBeTruthy();
        } else if (!destination) {
          expect(statSync(join('dist', target.pathname), { throwIfNoEntry: false })?.isFile(), href).toBe(true);
        }
      }
    });
  }
});

describe('published machine-readable content', () => {
  it('matches the source bundle, plugin mounts and search index', () => {
    expect(read('docs.json')).toBe(compiled.docsJson);
    expect(read('docs-index.json')).toBe(compiled.docsIndexJson);
    expect(compiled.searchIndex.digest).toBe(manifest.digest);
    expect(compiled.searchIndex.docs.map(([key]) => key).sort()).toEqual([...compiled.conceptPayloads.keys()].sort());
    const index = read('llms.txt');
    const corpus = read('llms-full.txt');
    for (const output of [index, corpus]) expect(output).toContain(manifest.digest);
    for (const [key, detail] of compiled.conceptPayloads) {
      expect(read(`docs-data/${key}.json`).trim()).toBe(JSON.stringify(detail));
      expect(detail.raw).toBe(readFileSync(join('..', detail.repoPath), 'utf8'));
      expect(index).toContain(`${manifest.siteUrl}/docs/${key}`);
      expect(corpus).toContain(detail.raw.trim());
    }
  });

  it('finds setup and integration guides by topic', () => {
    const engine = new BrowserSearchEngine(compiled.searchIndex);
    for (const [query, key] of [
      ['first local exchange', 'getting-started/first-exchange'],
      ['shared broker', 'getting-started/remote-connection'],
      ['WebSocket gateway', 'architecture/live-gateway'],
      ['archive closed rooms', 'backbone/room-archive'],
      ['restore backup', 'backbone/backup'],
      ['Harness SPI', 'architecture/developer-integrations'],
      ['Install the matching Agent Bus plugin', 'reference/releases'],
    ] as const) {
      const results = [...engine.score(query)].sort((a, b) => b[1] - a[1]);
      expect(results.slice(0, 5).map(([name]) => name), query).toContain(key);
    }
  });
});
