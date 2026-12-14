import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { compileDocsArtifacts } from '@helms-ai/docs/compiler';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { renderSite } from '../scripts/prerender';
import site from '../plugin.site.json';

const docs = await compileDocsArtifacts({ siteDir: process.cwd(), inlineConcepts: true });

describe('static website build', () => {
  let directory: string;
  const read = (file: string): string => readFileSync(join(directory, file), 'utf8');

  beforeEach(() => {
    directory = mkdtempSync(join(tmpdir(), 'bus-docs-'));
    writeFileSync(join(directory, 'index.html'), readFileSync('index.html'));
  });

  afterEach(() => rmSync(directory, { force: true, recursive: true }));

  it('renders the full guide, native installers and machine-readable discovery files', () => {
    expect(renderSite({ directory, docs })).toBe(docs.manifest.conceptCount + 4);
    const home = new DOMParser().parseFromString(read('index.html'), 'text/html');
    const installers = Array.from(home.querySelectorAll('details'), (item) => item.textContent);
    for (const { command, harnessPrompt } of site.harnesses) {
      expect(installers.some((text) => text?.includes(command) && text.includes(harnessPrompt))).toBe(true);
    }
    expect(read('docs/getting-started/first-exchange.html')).toContain('demo_bin=$(mktemp -d)');
    expect(read('docs/graph.html')).toContain('/docs/reference/releases');
    expect(read('docs/changelog.html')).toContain(docs.manifest.bundles[0]?.changelog[0]?.date);
    expect(read('sitemap.xml')).toContain(docs.manifest.siteUrl + '/docs/getting-started/first-exchange');
    expect(read('robots.txt')).toContain(docs.manifest.siteUrl + '/sitemap.xml');
    expect(() => renderSite({ directory, docs })).toThrow('fresh Vite build');
  });

  it('fails before publishing if a template update removes the installer slot', async () => {
    vi.resetModules();
    vi.doMock('@helms-ai/ui', async (original) => ({
      ...await original<typeof import('@helms-ai/ui')>(),
      PluginSiteTemplate: () => null,
    }));
    try {
      const renderer = await import('../scripts/prerender');
      expect(() => renderer.renderSite({ directory, docs })).toThrow('Missing homepage capability explorer');
    } finally {
      vi.doUnmock('@helms-ai/ui');
      vi.resetModules();
    }
  });

  it('renders the built index when called as the build entry point', async () => {
    const cwd = process.cwd();
    const argv = process.argv;
    const script = join(cwd, 'scripts', 'prerender.tsx');
    mkdirSync(join(directory, 'dist'));
    writeFileSync(join(directory, 'dist', 'index.html'), read('index.html'));
    vi.resetModules();
    vi.doMock('virtual:plugin-docs', () => ({ default: docs }));
    try {
      process.chdir(directory);
      process.argv = [process.execPath, script];
      await import('../scripts/prerender');
      expect(read('dist/sitemap.xml')).toContain(docs.manifest.siteUrl + '/docs/reference/releases');
      expect(read('dist/index.html')).toContain(site.headline);
    } finally {
      process.argv = argv;
      process.chdir(cwd);
      vi.doUnmock('virtual:plugin-docs');
      vi.resetModules();
    }
  });

  it('rejects a bundle missing the article bodies', () => {
    expect(() => renderSite({ directory, docs: { ...docs, inlineConcepts: null } })).toThrow('Missing compiled article');
  });
});
