import { act, cleanup, fireEvent, render, screen, within } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import docs from 'virtual:plugin-docs';
import config from '../../plugin.site.json';
import { GuideSite, openSourceLink, type GuideExtension, type GuideSiteProps } from './GuideSite';
import { matchesSection } from './Shell';

const site: GuideSiteProps = {
  config,
  meta: __PLUGIN_META__,
  docs: {
    ...docs,
    searchIndex: docs.searchIndex ?? { format: 'bm25', digest: docs.manifest.digest, docs: [], terms: {} },
  },
  fleet: [],
};
const emptyDocs = {
  ...site.docs,
  manifest: { ...docs.manifest, conceptCount: 0, concepts: [] },
};
const guide: GuideExtension = {
  navigation: [
    { label: 'Rooms', href: '/rooms/' },
    { label: 'Room setup', href: '/rooms/setup' },
    { label: 'Downloads', href: '/package', reload: true },
  ],
  entries: [{ title: 'Room setup', detail: 'Create a shared room', href: '/rooms/setup' }],
  renderPage: (path) => <h1>Guide at {path}</h1>,
};
const fontProperty = Object.getOwnPropertyDescriptor(document, 'fonts');
const originalTitle = document.title;
const nativeDialog = HTMLDialogElement.prototype;
const needsShow = !nativeDialog.showModal;
const needsClose = !nativeDialog.close;

function visit(path: string): void {
  window.history.replaceState(null, '', path);
}

beforeEach(() => {
  // jsdom exposes the element but omits its two native visibility methods.
  if (needsShow) nativeDialog.showModal = function (): void { this.open = true; };
  if (needsClose) nativeDialog.close = function (): void { this.open = false; };
  visit('/');
  document.documentElement.dataset.theme = 'dark';
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
  if (needsShow) Reflect.deleteProperty(nativeDialog, 'showModal');
  if (needsClose) Reflect.deleteProperty(nativeDialog, 'close');
  if (fontProperty) Object.defineProperty(document, 'fonts', fontProperty);
  else Reflect.deleteProperty(document, 'fonts');
  document.title = originalTitle;
  delete document.documentElement.dataset.theme;
  localStorage.removeItem('helms-plugin-theme');
  visit('/');
});

describe('guide shell', () => {
  it('matches local sections on path boundaries and uses a direct directory link', () => {
    expect(matchesSection('/', { label: 'Home', href: '/' })).toBe(true);
    expect(matchesSection('/rooms/setup', { label: 'Rooms', href: '/rooms/' })).toBe(true);
    expect(matchesSection('/roomservice', { label: 'Rooms', href: '/rooms' })).toBe(false);
    expect(matchesSection('/rooms', { label: 'Rooms', href: '/rooms', external: true })).toBe(false);
    expect(matchesSection('/rooms', { label: 'Rooms', href: '/rooms', reload: true })).toBe(false);
    expect(openSourceLink('plugin-site-template').href).toBe('https://helms.ai/open-source/');
    expect(openSourceLink('room/guide')).toEqual({
      label: 'Open Source', href: 'https://helms.ai/open-source/#room%2Fguide', reload: true,
    });
  });

  it('selects the deepest matching guide, then updates the active link and title on docs navigation', () => {
    visit('/rooms/setup/options///');
    render(<GuideSite {...site} extension={guide} />);
    const nav = within(screen.getByRole('navigation', { name: 'Primary' }));
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Guide at /rooms/setup/options');
    expect(document.title).toBe('Room setup · ' + config.displayName + ' ' + site.meta.tag);
    expect(nav.getByRole('link', { name: 'Room setup' })).toHaveAttribute('aria-current', 'page');
    expect(nav.getByRole('link', { name: 'Rooms' })).not.toHaveAttribute('aria-current');
    expect(screen.getByRole('link', { name: 'Skip to content' })).toHaveAttribute('href', '#main-content');
    fireEvent.click(nav.getByRole('link', { name: 'Documentation' }));
    expect(document.title).toBe(config.displayName + ' Docs · ' + site.meta.tag);
    expect(nav.getByRole('link', { name: 'Documentation' })).toHaveAttribute('aria-current', 'page');
    expect(nav.getByRole('link', { name: 'Room setup' })).not.toHaveAttribute('aria-current');
    expect(screen.getByRole('main').querySelector('.hd-shell')).toBeInTheDocument();
  });

  it('persists theme choices and still changes theme when the browser rejects storage', () => {
    document.documentElement.dataset.theme = 'light';
    render(<GuideSite {...site} extension={guide} />);
    expect(document.title).toBe(config.displayName + ' ' + site.meta.tag);
    expect(localStorage.getItem('helms-plugin-theme')).toBe('light');
    const toggle = screen.getByRole('button', { name: 'Toggle color theme' });
    fireEvent.click(toggle);
    expect(localStorage.getItem('helms-plugin-theme')).toBe('dark');
    vi.spyOn(Storage.prototype, 'setItem').mockImplementation(() => {
      throw new DOMException('Storage disabled', 'SecurityError');
    });
    fireEvent.click(toggle);
    expect(document.documentElement.dataset.theme).toBe('light');
    expect(localStorage.getItem('helms-plugin-theme')).toBe('dark');
  });

  it('opens stock search by button and shortcut, and releases its shortcut on unmount', () => {
    const { unmount } = render(<GuideSite {...site} />);
    expect(screen.getByRole('region', { name: 'Explore capabilities' })).toBeInTheDocument();
    const button = screen.getByRole('button', { name: /Search documentation$/ });
    expect(button.getAttribute('aria-label')).toContain(button.textContent);
    expect(fireEvent.keyDown(window, { key: 'k' })).toBe(true);
    expect(fireEvent.keyDown(window, { ctrlKey: true, key: 'p' })).toBe(true);
    expect(screen.queryByRole('dialog')).toBeNull();
    fireEvent.click(button);
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    fireEvent(screen.getByRole('dialog'), new Event('cancel', { cancelable: true }));
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(fireEvent.keyDown(window, { metaKey: true, key: 'K' })).toBe(false);
    expect(screen.getByRole('dialog')).toBeInTheDocument();
    unmount();
    expect(fireEvent.keyDown(window, { metaKey: true, key: 'k' })).toBe(true);
  });

  it('offers search without docs only when the extension provides the guide', () => {
    const { rerender } = render(<GuideSite {...site} docs={emptyDocs} />);
    expect(screen.queryByRole('button', { name: /Search documentation$/ })).toBeNull();
    expect(fireEvent.keyDown(window, { ctrlKey: true, key: 'k' })).toBe(true);
    rerender(<GuideSite {...site} docs={emptyDocs} extension={guide} />);
    expect(screen.queryByRole('region', { name: 'Explore capabilities' })).toBeNull();
    expect(fireEvent.keyDown(window, { ctrlKey: true, key: 'k' })).toBe(false);
    fireEvent.keyDown(screen.getByRole('textbox'), { key: 'Enter' });
    expect(window.location.pathname).toBe('/rooms/setup');
    expect(screen.queryByRole('dialog')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Search documentation' }));
    expect(screen.getByRole('dialog')).toBeInTheDocument();
  });
});

describe('links in published documentation', () => {
  it('keeps local guide links in the preview, including query and fragment', () => {
    visit('/docs');
    render(<GuideSite {...site} extension={guide} />);
    const main = screen.getByRole('main');
    const article = main.querySelector('.hd-shell');
    if (!article) throw new Error('Missing documentation shell');
    const link = document.createElement('a');
    const text = document.createElement('strong');
    text.textContent = 'Configure a room';
    link.append(text);
    article.append(link);
    const destination = '/rooms/setup?tab=local#step';
    link.href = docs.manifest.siteUrl + destination;

    // Inspect the React handler's decision before cancelling native navigation in jsdom.
    function expectNativeClick(target: Element, options: MouseEventInit = {}): void {
      let prevented: boolean | undefined;
      const seen = (event: Event): void => {
        prevented = event.defaultPrevented;
        event.preventDefault();
      };
      document.addEventListener('click', seen, { once: true });
      fireEvent.click(target, options);
      expect(prevented).toBe(false);
      expect(window.location.pathname).toBe('/docs');
    }

    expectNativeClick(article);
    for (const options of [
      { button: 1 }, { metaKey: true }, { ctrlKey: true }, { shiftKey: true }, { altKey: true },
    ]) expectNativeClick(text, options);
    link.download = 'guide';
    expectNativeClick(text);
    link.removeAttribute('download');
    link.href = 'https://example.org/rooms/setup';
    expectNativeClick(text);
    link.href = docs.manifest.siteUrl + '/package';
    expectNativeClick(text);
    link.href = docs.manifest.siteUrl + destination;
    text.addEventListener('click', (event) => event.preventDefault(), { once: true });
    fireEvent.click(text);
    expect(window.location.pathname).toBe('/docs');
    expect(fireEvent.click(text)).toBe(false);
    expect(window.location.pathname + window.location.search + window.location.hash).toBe(destination);
    expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Guide at /rooms/setup');
  });
});

describe('documentation headings', () => {
  function heading(): HTMLHeadingElement {
    const target = document.createElement('h2');
    target.id = 'room setup';
    target.textContent = 'Room setup';
    target.scrollIntoView = vi.fn();
    return target;
  }

  function openArticle(): HTMLElement {
    visit('/docs#room%20setup');
    render(<GuideSite {...site} />);
    expect(screen.queryByRole('region', { name: 'Explore capabilities' })).toBeNull();
    return screen.getByRole('main');
  }

  function trackFonts(ready: Promise<void>): void {
    Object.defineProperty(document, 'fonts', { configurable: true, value: { ready } });
    vi.useFakeTimers({ toFake: ['requestAnimationFrame', 'cancelAnimationFrame'] });
  }

  it('measures the sticky workspace bar again when breadcrumbs wrap and disconnects on unmount', () => {
    const observers = new Map<Element, ResizeObserver>();
    class TestObserver implements ResizeObserver {
      readonly callback: ResizeObserverCallback;
      constructor(callback: ResizeObserverCallback) { this.callback = callback; }
      observe(target: Element): void { observers.set(target, this); }
      unobserve(target: Element): void { observers.delete(target); }
      disconnect(): void {
        for (const [target, owner] of observers) {
          if (owner === this) this.unobserve(target);
        }
      }
    }
    vi.stubGlobal('ResizeObserver', TestObserver);
    visit('/docs');
    const { unmount } = render(<GuideSite {...site} />);
    const shell = document.querySelector<HTMLElement>('.hd-shell');
    const bar = shell?.querySelector<HTMLElement>('.hd-workspace-bar');
    if (!bar) throw new Error('Missing workspace bar');
    const observer = observers.get(bar);
    if (!(observer instanceof TestObserver)) throw new Error('Missing bar observer');
    expect(shell?.style.getPropertyValue('--site-docs-bar-height')).toBe('0px');
    Object.defineProperty(bar, 'offsetHeight', { value: 74 });
    observer.callback([], observer);
    expect(shell?.style.getPropertyValue('--site-docs-bar-height')).toBe('74px');
    unmount();
    expect(observers.has(bar)).toBe(false);
  });

  it('finds a decoded lazy target and corrects the initial scroll exactly once after two layout frames', async () => {
    trackFonts(Promise.resolve());
    const main = openArticle();
    const target = heading();
    await act(async () => { main.append(target); });
    expect(target.scrollIntoView).toHaveBeenCalledWith({ block: 'start', behavior: 'instant' });
    vi.advanceTimersToNextFrame();
    expect(target.scrollIntoView).toHaveBeenCalledTimes(1);
    vi.advanceTimersToNextFrame();
    expect(target.scrollIntoView).toHaveBeenCalledTimes(2);
    fireEvent.resize(window);
    vi.advanceTimersToNextFrame();
    expect(target.scrollIntoView).toHaveBeenCalledTimes(2);
  });

  it.each(['user scroll', 'changed URL', 'detached heading'])('skips the second jump after a %s', async (cause) => {
    trackFonts(Promise.resolve());
    const main = openArticle();
    const target = heading();
    await act(async () => { main.append(target); });
    vi.advanceTimersToNextFrame();
    if (cause === 'user scroll') fireEvent.wheel(window);
    if (cause === 'changed URL') visit('/docs#another');
    if (cause === 'detached heading') target.remove();
    vi.advanceTimersToNextFrame();
    expect(target.scrollIntoView).toHaveBeenCalledTimes(1);
  });

  it('drops the pending font correction on user input before fonts settle', async () => {
    let ready!: () => void;
    trackFonts(new Promise<void>((resolve) => { ready = resolve; }));
    const main = openArticle();
    const target = heading();
    await act(async () => { main.append(target); });
    fireEvent.keyDown(window, { key: 'ArrowDown' });
    await act(async () => { ready(); });
    vi.advanceTimersToNextFrame();
    vi.advanceTimersToNextFrame();
    expect(target.scrollIntoView).toHaveBeenCalledTimes(1);
  });

  it('falls back to the document while a detached reader mounts, even without font or resize APIs', async () => {
    visit('/docs#room%20setup');
    vi.stubGlobal('ResizeObserver', undefined);
    Object.defineProperty(document, 'fonts', { configurable: true, value: undefined });
    const reader = document.createElement('div');
    render(<GuideSite {...site} />, { container: reader });
    const target = heading();
    reader.append(target);
    await act(async () => { document.body.append(reader); });
    expect(target.scrollIntoView).toHaveBeenCalledTimes(1);
  });

  it('does not jump to a late heading after the visitor has already moved to a new URL', async () => {
    const main = openArticle();
    visit('/docs#another');
    const target = heading();
    await act(async () => { main.append(target); });
    expect(target.scrollIntoView).not.toHaveBeenCalled();
  });

  it('leaves malformed fragments alone instead of throwing or scrolling', async () => {
    visit('/docs#%zz');
    render(<GuideSite {...site} />);
    const target = heading();
    target.id = '%zz';
    await act(async () => { screen.getByRole('main').append(target); });
    expect(target.scrollIntoView).not.toHaveBeenCalled();
  });
});
