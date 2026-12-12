import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import type { JSX } from 'preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { Feed } from '../src/organisms/Feed';

interface Thread {
  readonly id: string;
  readonly replies?: readonly string[];
}

interface ViewOptions {
  readonly room?: string;
  readonly highlight?: (key: string | null) => void;
  readonly jump?: string;
}

function row(id: string): JSX.Element {
  return (
    <li key={id} data-timeline-key={id} tabIndex={-1}>
      {id}
      <div className="ck-row-tools">
        <button type="button">Details for {id}</button>
      </div>
    </li>
  );
}

function feed(items: readonly Thread[], { room = 'test', highlight, jump }: ViewOptions = {}): JSX.Element {
  return (
    <Feed<Thread, string>
      items={items}
      getKey={(thread) => thread.id}
      getChildren={(thread) => thread.replies ?? []}
      getChildKey={(reply) => reply}
      renderRow={(thread) => row(thread.id)}
      renderChild={(reply) => row(reply)}
      label="Room messages"
      scopeKey={room}
      jumpNonce={jump ? 1 : 0}
      jumpTargetKey={jump ?? null}
      {...(highlight ? { onHighlightKey: highlight } : {})}
      status="ready"
      error={null}
      empty={{ title: 'No messages' }}
    />
  );
}

const roots: readonly Thread[] = Array.from({ length: 9 }, (_, index) => ({ id: `root-${index}` }));

interface Viewport {
  height: number;
  rowHeight: number;
  extra: number;
  rowMeasurements: number;
}

// jsdom has no layout. Model a three-row viewport where keyed rows can move
// as earlier replies arrive, and clamp scrollTop the same way the browser does.
function setViewport(log: HTMLElement, initialTop: number): Viewport {
  const viewport: Viewport = { height: 300, rowHeight: 100, extra: 0, rowMeasurements: 0 };
  const list = log.querySelector('ol');
  if (!list) throw new Error('Missing message list');
  let top = initialTop;
  Object.defineProperties(log, {
    clientHeight: { get: () => viewport.height, configurable: true },
    scrollHeight: { get: () => list.childElementCount * viewport.rowHeight + viewport.extra },
    scrollTop: {
      get: () => top,
      set: (value: number) => { top = Math.max(0, Math.min(value, log.scrollHeight - log.clientHeight)); },
    },
  });
  vi.spyOn(list, 'getBoundingClientRect').mockImplementation(() => new DOMRect(0, -top, 300, log.scrollHeight));
  for (const entry of list.children) {
    vi.spyOn(entry, 'getBoundingClientRect').mockImplementation(() => {
      viewport.rowMeasurements++;
      const index = Array.prototype.indexOf.call(list.children, entry);
      return new DOMRect(0, index * viewport.rowHeight - top, 300, viewport.rowHeight);
    });
  }
  fireEvent.scroll(log);
  return viewport;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

describe('live room messages', () => {
  it('follows a whole batch of roots and their replies when pinned', () => {
    const view = render(feed(roots));
    const log = view.getByRole('log');
    setViewport(log, 600);
    log.focus();
    view.rerender(feed([...roots, { id: 'next' }, { id: 'last', replies: ['one', 'two'] }]));
    expect(log.scrollTop).toBe(1000);
    expect(view.queryByRole('button', { name: /Latest|Back to live/ })).toBeNull();
    expect(document.activeElement).toBe(log);
  });

  it('lets a reader stay put through several batches and resume following with one click', () => {
    const view = render(feed(roots));
    const log = view.getByRole('log');
    setViewport(log, 120);
    const next = [...roots, { id: 'first' }, { id: 'second' }];
    view.rerender(feed(next));
    view.rerender(feed([...next, { id: 'third' }]));
    expect(log.scrollTop).toBe(120);
    fireEvent.click(view.getByRole('button', { name: 'Latest (3 new)' }));
    expect(log.scrollTop).toBe(900);
    expect(document.activeElement).toBe(log);
    view.rerender(feed([...next, { id: 'third' }, { id: 'fourth' }]));
    expect(log.scrollTop).toBe(1000);
  });

  it('anchors the visible row when a new reply inserts above it, then jumps on request', () => {
    const highlight = vi.fn<(key: string | null) => void>();
    const view = render(feed(roots, { highlight }));
    const log = view.getByRole('log');
    setViewport(log, 320);
    const before = view.getByText('root-3').getBoundingClientRect().top;
    view.rerender(feed([{ id: 'root-0', replies: ['late'] }, ...roots.slice(1)], { highlight }));
    expect(view.getByText('root-3').getBoundingClientRect().top).toBe(before);
    expect(highlight).not.toHaveBeenCalled();
    const target = view.getByText('late');
    const scroll = vi.fn(() => { log.scrollTop = 0; });
    Object.defineProperty(target, 'scrollIntoView', { value: scroll });
    const latest = view.getByRole('button', { name: 'Latest (1 new)' });
    latest.focus();
    fireEvent.click(latest);
    expect(scroll).toHaveBeenCalledExactlyOnceWith({ block: 'center', behavior: 'auto' });
    expect(highlight).toHaveBeenCalledWith('late');
    expect(document.activeElement).toBe(view.getByRole('button', { name: 'Details for late' }));
    fireEvent.click(view.getByRole('button', { name: 'Back to live' }));
    expect(log.scrollTop).toBe(700);
    expect(document.activeElement).toBe(log);
  });

  it('jumps to the beginning of a reply taller than the feed and holds it through arrivals', () => {
    const threads = [{ id: 'root', replies: ['long'] }, ...roots];
    const view = render(feed(threads));
    const log = view.getByRole('log');
    const viewport = setViewport(log, 0);
    viewport.rowHeight = 600;
    log.scrollTop = log.scrollHeight;
    fireEvent.scroll(log);
    const target = view.getByText('long');
    const scroll = vi.fn(() => { log.scrollTop = viewport.rowHeight; });
    Object.defineProperty(target, 'scrollIntoView', { value: scroll });

    view.rerender(feed(threads, { jump: 'long' }));
    expect(scroll).toHaveBeenCalledExactlyOnceWith({ block: 'start', behavior: 'auto' });
    expect(document.activeElement).toBe(target);
    view.rerender(feed([...threads, { id: 'next' }], { jump: 'long' }));
    expect(target.getBoundingClientRect().top).toBe(0);
    expect(view.getByRole('button', { name: 'Latest (1 new)' })).toBeTruthy();
  });

  it('keeps an earlier reply reachable as live batches continue to arrive', () => {
    const highlight = vi.fn<(key: string | null) => void>();
    const view = render(feed(roots, { highlight }));
    const log = view.getByRole('log');
    setViewport(log, 600);
    const mixed = [{ id: 'root-0', replies: ['late'] }, ...roots.slice(1), { id: 'fresh' }];
    view.rerender(feed(mixed, { highlight }));
    expect(log.scrollTop).toBe(800);
    view.rerender(feed([...mixed, { id: 'next' }], { highlight }));
    fireEvent.scroll(log);
    expect(log.scrollTop).toBe(900);
    fireEvent.click(view.getByRole('button', { name: 'Latest (1 new)' }));
    expect(highlight).toHaveBeenCalledWith('late');
  });

  it('stays pinned when an earlier reply shortens the viewport before a queued scroll event', () => {
    const view = render(feed(roots));
    const log = view.getByRole('log');
    setViewport(log, 600);
    Object.defineProperty(log, 'clientHeight', {
      get: () => view.container.querySelector('.ab-latest') ? 260 : 300,
    });
    const mixed = [{ id: 'root-0', replies: ['late'] }, ...roots.slice(1), { id: 'fresh' }];
    view.rerender(feed(mixed));
    fireEvent.scroll(log);
    view.rerender(feed([...mixed, { id: 'next' }]));
    expect(log.scrollTop).toBe(940);
    log.scrollTop -= 2;
    fireEvent.scroll(log);
    view.rerender(feed([...mixed, { id: 'next' }, { id: 'more' }]));
    expect(log.scrollTop).toBe(938);
  });

  it('avoids querying the whole log while scrolling a full 500-message window', () => {
    const busy = Array.from({ length: 500 }, (_, i) => ({ id: `message-${i}` }));
    const view = render(feed(busy));
    const log = view.getByRole('log');
    const viewport = setViewport(log, 23030);
    const queryAll = vi.spyOn(log, 'querySelectorAll');
    viewport.rowMeasurements = 0;
    for (let i = 0; i < 20; i++) {
      log.scrollTop -= 1;
      fireEvent.scroll(log);
    }
    expect(viewport.rowMeasurements).toBe(20);
    viewport.rowMeasurements = 0;
    log.scrollTop = 32010;
    fireEvent.scroll(log);
    expect(viewport.rowMeasurements).toBeLessThanOrEqual(1 + Math.ceil(Math.log2(busy.length)));
    expect(queryAll).not.toHaveBeenCalled();

    const next = [...busy.slice(25), ...Array.from({ length: 25 }, (_, i) => ({ id: `new-${i}` }))];
    view.rerender(feed(next));
    expect(log.scrollTop).toBe(29510);
    expect(view.getByText('message-320').getBoundingClientRect().top).toBe(-10);
    fireEvent.click(view.getByText('Latest (25 new)'));
    expect(log.scrollTop).toBe(49700);
  });

  it('holds at the oldest available message if a batch evicts the visible row', () => {
    const view = render(feed(roots));
    const log = view.getByRole('log');
    setViewport(log, 140);
    const next = [...roots.slice(2), { id: 'first' }, { id: 'second' }];
    view.rerender(feed(next));
    expect(log.scrollTop).toBe(0);
    expect(view.getByText('root-2').getBoundingClientRect().top).toBe(0);
    view.rerender(feed([...next.slice(1), { id: 'third' }]));
    expect(log.scrollTop).toBe(0);
    fireEvent.click(view.getByRole('button', { name: 'Latest (3 new)' }));
    expect(log.scrollTop).toBe(600);
  });

  it('reaches live messages in one click while preserving an earlier reply link', () => {
    const highlight = vi.fn<(key: string | null) => void>();
    const view = render(feed(roots, { highlight }));
    const log = view.getByRole('log');
    setViewport(log, 350);
    view.rerender(feed([{ id: 'root-0', replies: ['late'] }, ...roots.slice(1), { id: 'fresh' }], { highlight }));
    expect(log.scrollTop).toBe(450);
    fireEvent.click(view.getByRole('button', { name: 'Latest (2 new)' }));
    expect(log.scrollTop).toBe(800);
    expect(highlight).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Latest (1 new)' }));
    expect(highlight).toHaveBeenCalledWith('late');
  });

  it('follows growing content and a resizing viewport until even a small upward scroll', () => {
    const observers: TestObserver[] = [];
    class TestObserver implements ResizeObserver {
      readonly targets = new Set<Element>();
      private readonly callback: ResizeObserverCallback;
      constructor(callback: ResizeObserverCallback) {
        this.callback = callback;
        observers.push(this);
      }
      observe(target: Element): void { this.targets.add(target); }
      unobserve(target: Element): void { this.targets.delete(target); }
      disconnect(): void { this.targets.clear(); }
      resize(): void { this.callback([], this); }
    }
    vi.stubGlobal('ResizeObserver', TestObserver);
    const view = render(feed(roots));
    const log = view.getByRole('log');
    const viewport = setViewport(log, 600);
    const observer = observers[0];
    if (!observer) throw new Error('Missing feed observer');
    expect(observer.targets).toEqual(new Set([log, log.firstElementChild]));

    viewport.extra = 140;
    act(() => observer.resize());
    expect(log.scrollTop).toBe(740);
    viewport.height = 250;
    act(() => observer.resize());
    expect(log.scrollTop).toBe(790);

    log.scrollTop -= 2.5;
    fireEvent.scroll(log);
    viewport.extra = 180;
    act(() => observer.resize());
    view.rerender(feed([...roots, { id: 'streaming' }]));
    expect(log.scrollTop).toBe(787.5);

    // A late font swap can rewrap rows above the reader without changing IDs.
    const anchor = view.getByText('root-7');
    const before = anchor.getBoundingClientRect().top;
    viewport.rowHeight = 130;
    act(() => observer.resize());
    expect(anchor.getBoundingClientRect().top).toBe(before);

    log.scrollTop = log.scrollHeight - log.clientHeight - 0.5;
    fireEvent.scroll(log);
    viewport.extra = 200;
    act(() => observer.resize());
    expect(log.scrollTop).toBe(1250);
    expect(view.queryByRole('button', { name: /Latest|Back to live/ })).toBeNull();
    view.unmount();
    expect(observer.targets.size).toBe(0);
  });

  it('expands a hidden reply, focuses it and clears alerts on room change', () => {
    const view = render(feed(roots));
    const log = view.getByRole('log');
    setViewport(log, 100);
    const first = { id: 'root-0', replies: ['hidden', 'one', 'two', 'three'] };
    view.rerender(feed([first, ...roots.slice(1)], { jump: 'hidden' }));
    expect(document.activeElement).toBe(view.getByRole('button', { name: 'Details for hidden' }));
    view.rerender(feed(roots, { room: 'next' }));
    expect(log.scrollTop).toBe(600);
    expect(view.queryByRole('button', { name: /Latest|Back to live/ })).toBeNull();
  });
});
