import { readFileSync } from 'node:fs';
import { createRequire } from 'node:module';
import { dirname, resolve } from 'node:path';
import { createElement } from 'react';
import { render, screen, within } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import site from '../package.json';
import config from '../plugin.site.json';
import { App } from './App';

const packages = createRequire(import.meta.url);
const entry = readFileSync(resolve(import.meta.dirname, 'main.tsx'), 'utf8');
const styles = readFileSync(resolve(import.meta.dirname, 'styles/site.css'), 'utf8');
const cascade = [
  '@helms-ai/ui/css/fonts.css',
  '@helms-ai/tokens/index.css',
  '@helms-ai/ui/css/index.css',
  '@helms-ai/docs/styles.css',
  './styles/site.css',
];

describe('Helms site design system', () => {
  it.each(['/', '/docs'])('links the primary header to the Open Source directory on %s', (path) => {
    window.history.replaceState(null, '', path);
    render(createElement(App));
    const nav = within(screen.getByRole('navigation', { name: 'Primary' }));
    const link = nav.getByRole('link', { name: 'Open Source' });
    const hash = config.name === 'plugin-site-template' ? '' : '#' + config.name;
    expect(link).toHaveAttribute('href', 'https://helms.ai/open-source/' + hash);
    expect(link).not.toHaveAttribute('target');
    expect(link).not.toHaveAttribute('aria-current');
    expect(nav.getByRole('link', { name: 'Documentation' })).toHaveAttribute('href', '/docs');
  });

  it('loads the published styles in cascade order before local additions', () => {
    const imports = Array.from(entry.matchAll(/^import\s+['"]([^'"]+\.css)['"]/gm), (hit) => hit[1]);
    expect(imports.slice(0, cascade.length)).toEqual(cascade);
    for (const name of ['@helms-ai/tokens', '@helms-ai/ui', '@helms-ai/docs']) {
      expect(Object.hasOwn(site.dependencies, name), name).toBe(true);
    }
    for (const sheet of cascade.filter((name) => name.startsWith('@'))) {
      expect(readFileSync(packages.resolve(sheet), 'utf8').trim(), sheet).not.toBe('');
    }
  });

  it('uses theme tokens, public hooks and motion-safe keyboard feedback', () => {
    const css = styles.replace(/\/\*[\s\S]*?\*\//g, '');
    expect(css).not.toMatch(/#[\da-f]{3,8}\b|(?:rgba?|hsla?|oklch)\s*\(|transition:\s*all\b/i);
    expect(css).not.toMatch(/font-family:\s*(?!\s*var\(|\s*inherit\b)\S|\[class[*^$]=/i);
    for (const token of [
      'bg-100', 'text-100', 'accent', 'on-accent', 'signal-node', 'focus-ring',
      'size-touch', 'font-sans', 'font-mono', 'font-display',
    ]) {
      expect(css).toContain('var(--' + token + ')');
    }
    expect(css).toMatch(/:focus-visible\s*\{[^}]*outline:[^}]*var\(--focus-ring\)[^}]*transition:\s*none/);
    expect(css).toContain('prefers-reduced-motion: reduce');
    expect(css).toContain('animation-timeline: scroll(root block)');
    expect(css).toContain('[aria-current="page"]');
  });

  it('resolves local WOFF2 assets and includes their open font licenses', () => {
    const sheet = packages.resolve('@helms-ai/ui/css/fonts.css');
    const fonts = readFileSync(sheet, 'utf8').replace(/\/\*[\s\S]*?\*\//g, '');
    expect(fonts).not.toMatch(/@import|https?:|url\(\s*['"]?\/\//i);
    const files = Array.from(fonts.matchAll(/url\(\s*['"]?([^'")\s]+)['"]?\s*\)/g), (hit) => hit[1]);
    expect(files.length).toBeGreaterThanOrEqual(3);
    for (const file of files) {
      if (!file) throw new Error('Missing font URL');
      expect(file).toMatch(/\.woff2$/);
      expect(readFileSync(resolve(dirname(sheet), file)).toString('ascii', 0, 4)).toBe('wOF2');
    }
    for (const family of ['geist', 'geist-mono', 'space-grotesk']) {
      expect(files.some((file) => file?.includes(family + '-latin.woff2'))).toBe(true);
      const license = '@helms-ai/ui/css/fonts/OFL-' + family + '.txt';
      expect(readFileSync(packages.resolve(license), 'utf8')).toMatch(/SIL OPEN FONT LICENSE/i);
      expect(entry).toContain(license);
    }
  });
});
