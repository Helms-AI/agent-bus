import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { beforeEach, describe, expect, it } from 'vitest';
import siteConfig from '../plugin.site.json';
import { App } from './App';
import type { GuideExtension } from './templates/GuideSite';
import { resolveVersionMeta } from '../scripts/resolve-version.mjs';

const TEST_META = {
  name: 'demo-plugin',
  version: '1.4.2',
  tag: 'v1.4.2',
  commit: 'abc1234',
  builtAt: '2026-12-10T18:00:00Z',
  marketplace: 'Helms-AI/marketplace',
  source: 'plugin.json',
};

describe('Plugin site template', () => {
  beforeEach(() => {
    window.history.replaceState(null, '', '/');
  });

  it('displays the live plugin version across header, build facts, and status bar', () => {
    render(<App meta={TEST_META} />);
    const versionMatches = screen.getAllByText('v1.4.2');
    expect(versionMatches.length).toBeGreaterThanOrEqual(3);
    expect(screen.getAllByText('abc1234').length).toBeGreaterThanOrEqual(2);
  });

  it('exposes the Documentation link in the header and renders the OKF /docs browser', () => {
    render(<App meta={TEST_META} />);
    const nav = within(screen.getByRole('navigation', { name: 'Primary' }));
    fireEvent.click(nav.getByRole('link', { name: 'Documentation' }));
    expect(window.location.pathname).toBe('/docs');
    expect(screen.getByRole('heading', { level: 1, name: /documentation/i })).toBeInTheDocument();
    expect(nav.getByRole('link', { name: 'Marketplace' })).toHaveAttribute('href', '/marketplace');
  });

  it('links the first exchange from the hero and preserves native marketplace links', () => {
    render(<App />);
    const nav = within(screen.getByRole('navigation', { name: 'Primary' }));
    const hero = within(screen.getByRole('region', { name: siteConfig.headline }));
    const footer = within(screen.getByRole('contentinfo'));
    expect(hero.getByRole('link', { name: 'Try a local exchange' })).toHaveAttribute(
      'href', '/docs/getting-started/first-exchange',
    );
    const links = [
      nav.getByRole('link', { name: 'Marketplace' }),
      footer.getByRole('link', { name: 'Extension Marketplace' }),
    ];
    const index = footer.getByRole('link', { name: 'Signed Extension Index' });
    expect(index).toHaveAttribute('href', '/marketplace/index.json');
    for (const link of links) expect(link).toHaveAttribute('href', '/marketplace');
    for (const link of [...links, index]) {
      expect(link).not.toHaveAttribute('target');
      // Cancel native navigation after React has had the chance to route the click.
      document.addEventListener('click', (event) => event.preventDefault(), { once: true });
      fireEvent.click(link);
      expect(window.location.pathname).toBe('/');
    }
  });

  it('routes an opt-in local guide alongside documentation and marketplace links', () => {
    const extension: GuideExtension = {
      navigation: [{ label: 'Room guide', href: '/rooms' }],
      footerLinks: [{ label: 'Room setup', href: '/rooms/setup' }],
      entries: [],
      renderPage: (path) => <h1>Guide at {path}</h1>,
    };
    render(<App extension={extension} />);
    const nav = within(screen.getByRole('navigation', { name: 'Primary' }));
    const footer = within(screen.getByRole('contentinfo'));
    fireEvent.click(footer.getByRole('link', { name: 'Room setup' }));
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Guide at /rooms/setup');
    expect(nav.getByRole('link', { name: 'Room guide' })).toHaveAttribute('aria-current', 'page');
    expect(nav.getByRole('link', { name: 'Marketplace' })).toHaveAttribute('href', '/marketplace');
    expect(footer.getByRole('link', { name: 'Signed Extension Index' })).toHaveAttribute(
      'href', '/marketplace/index.json',
    );
    fireEvent.click(nav.getByRole('link', { name: 'Documentation' }));
    expect(screen.getByRole('heading', { level: 1, name: /documentation/i })).toBeInTheDocument();
    fireEvent.click(nav.getByRole('link', { name: 'Room guide' }));
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Guide at /rooms');
  });

  it('keeps the indexed URL and page title after search and theme changes', async () => {
    window.history.replaceState(null, '', '/');
    const canonical = document.createElement('link');
    canonical.rel = 'canonical';
    document.head.append(canonical);
    try {
      render(<App />);
      fireEvent.keyDown(window, { ctrlKey: true, key: 'k' });
      const query = screen.getByRole('textbox', { name: 'Search documentation' });
      fireEvent.change(query, { target: { value: 'first local exchange' } });
      fireEvent.keyDown(query, { key: 'Enter' });
      expect(canonical.href).toBe('https://agent-bus.helms.ai/docs/getting-started/first-exchange');
      const toggle = screen.getByRole('button', { name: /toggle color theme/i });
      fireEvent.click(toggle);
      await waitFor(() => {
        expect(document.title).toBe('Your first local exchange · Agent Bus');
        expect(toggle.getAttribute('aria-label')).toContain(toggle.textContent);
      });
    } finally {
      canonical.remove();
    }
  });

  it('switches harness install commands when selecting another tab', () => {
    render(<App meta={TEST_META} />);
    const codexTab = screen.getByRole('tab', { name: 'OpenAI Codex' });
    fireEvent.click(codexTab);
    expect(codexTab).toHaveAttribute('aria-selected', 'true');
    expect(screen.getByText(/codex plugin marketplace add/i)).toBeInTheDocument();
  });

  it('toggles between dark and light themes on documentElement', () => {
    document.documentElement.dataset.theme = 'dark';
    render(<App meta={TEST_META} />);
    const toggle = screen.getByRole('button', { name: /toggle color theme/i });
    fireEvent.click(toggle);
    expect(document.documentElement.dataset.theme).toBe('light');
  });

  it('resolves version from VITE_PLUGIN_VERSION env override first', () => {
    const resolved = resolveVersionMeta(process.cwd(), {
      VITE_PLUGIN_NAME: 'override-plugin',
      VITE_PLUGIN_VERSION: '2.3.4',
      VITE_GIT_SHA: 'deadbeef1234',
      VITE_BUILD_DATE: '2026-12-10T12:00:00Z',
    });
    expect(resolved.name).toBe('override-plugin');
    expect(resolved.version).toBe('2.3.4');
    expect(resolved.tag).toBe('v2.3.4');
    expect(resolved.commit).toBe('deadbee');
    expect(resolved.source).toBe('env');
  });
});
