import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import type { UiSnapshot } from '../src/domain/types';
import {
  connectionSignal,
  loadErrorSignal,
  loadStatusSignal,
  refreshSnapshot,
  routeSignal,
  snapshotSignal,
  startStoreLifecycle,
} from '../src/state/store';

function snapshot(overrides: Partial<UiSnapshot> = {}): UiSnapshot {
  return {
    ts: '2026-12-12T15:00:00Z', ready: true, connected: true, lastSyncAt: null, lastError: null,
    mode: 'readonly', actingOperator: null, sourceKind: 'cli', wiretapConfigured: false, archivedRoomsCount: 0,
    status: { identity: null, version: null, busMode: 'local', routes: ['local'], endpointHost: null },
    adapters: [], service: { state: 'online', startedAt: null, uptime: null, healthy: true, supervisorId: null, failedExtensions: [] },
    updates: { currentVersion: null, latestVersion: null, updateAvailable: false },
    identities: [], rooms: [], envelopes: [], openRequestIds: [], timeoutIds: [], records: [],
    protocol: { head: null, versions: [], adoption: [] }, extensions: [], supervisors: [],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [] }, doctor: null,
    ...overrides,
  };
}

const streams: TestStream[] = [];

// Closed sockets can still have events queued for dispatch.
class TestStream extends EventTarget {
  readonly url: string;
  closed = false;

  constructor(url: string) {
    super();
    this.url = url;
    streams.push(this);
  }

  close(): void { this.closed = true; }

  send(id: number, overrides: Partial<UiSnapshot> = {}): void {
    this.dispatchEvent(new MessageEvent('snapshot', { lastEventId: String(id), data: JSON.stringify(snapshot(overrides)) }));
  }

  heartbeat(seq: number): void {
    this.dispatchEvent(new MessageEvent('heartbeat', { data: JSON.stringify({ seq }) }));
  }
}

function current(): TestStream {
  const stream = streams.at(-1);
  if (!stream) throw new Error('Missing test stream');
  return stream;
}

let stop: () => void;

beforeEach(() => {
  vi.useFakeTimers();
  vi.stubGlobal('EventSource', TestStream);
  vi.stubGlobal('fetch', vi.fn<typeof fetch>().mockRejectedValue(new Error('Unexpected request')));
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  stop = startStoreLifecycle();
});

afterEach(() => {
  stop();
  streams.length = 0;
  snapshotSignal.value = null;
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

describe('live browser connection', () => {
  it('disconnects on offline and resumes once from the last applied event', () => {
    const old = current();
    old.send(12, { mode: 'operator' });
    const retained = snapshotSignal.value;
    window.dispatchEvent(new Event('offline'));
    expect(connectionSignal.value).toMatchObject({ status: 'disconnected', reason: 'browser offline' });
    expect(old.closed).toBe(true);
    old.send(13, { lastError: 'late event' });
    old.dispatchEvent(new Event('error'));
    document.dispatchEvent(new Event('visibilitychange'));
    vi.advanceTimersByTime(60_000);
    expect(fetch).not.toHaveBeenCalled();
    expect(snapshotSignal.value).toBe(retained);
    expect(streams).toHaveLength(1);
    window.dispatchEvent(new Event('online'));
    window.dispatchEvent(new Event('online'));
    expect(streams).toHaveLength(2);
    expect(current().url).toBe('./api/events?lastEventId=12');
    expect(connectionSignal.value.status).toBe('connecting');
    document.dispatchEvent(new Event('visibilitychange'));
    expect(fetch).not.toHaveBeenCalled();
    current().send(1);
    expect(connectionSignal.value.status).toBe('connected');
  });

  it('cancels a pending reconnect and waits for visibility if the network returns in the background', () => {
    current().send(9);
    current().dispatchEvent(new Event('error'));
    window.dispatchEvent(new Event('offline'));
    vi.advanceTimersByTime(5000);
    expect(streams).toHaveLength(1);
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    window.dispatchEvent(new Event('online'));
    expect(streams).toHaveLength(1);
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    expect(current().url).toBe('./api/events?lastEventId=9');
    expect(streams).toHaveLength(2);
    stop();
    window.dispatchEvent(new Event('offline'));
    window.dispatchEvent(new Event('online'));
    expect(connectionSignal.value.reason).toBe('closed');
    expect(vi.getTimerCount()).toBe(0);
  });

  it('keeps the requested mailbox until the first ready frame resolves the operator', () => {
    const route = routeSignal.value;
    const stream = current();
    stream.send(0, {
      mode: 'operator', ready: false, connected: false,
      rooms: [{
        name: 'preview', owner: 'sender', purpose: null, isPrivate: true, state: 'open',
        archivedAt: null, refs: [], membersKnown: false, members: [], viewers: [],
      }],
    });
    stream.send(1, { mode: 'operator', connected: false, lastError: 'Inbox unavailable', rooms: snapshotSignal.value?.rooms ?? [] });
    stream.send(2, { mode: 'operator', status: { ...snapshot().status, identity: 'viewer' } });
    expect(routeSignal.value).toBe(route);
    expect(routeSignal.value.trace.kind).toBe('inbox');
  });

  it('waits for a healthy source, skips duplicate frames and keeps an idle stream alive without another fetch', () => {
    const stream = current();
    stream.dispatchEvent(new Event('open'));
    expect(connectionSignal.value.status).toBe('connecting');
    stream.send(1, { ready: false });
    expect(connectionSignal.value.status).toBe('connecting');
    stream.send(2, { connected: false });
    expect(connectionSignal.value.status).toBe('disconnected');
    stream.send(3, { lastError: 'source offline' });
    expect(connectionSignal.value).toMatchObject({ status: 'disconnected', reason: 'source offline' });
    expect(loadStatusSignal.value).toBe('ready');
    stream.send(4);
    const live = connectionSignal.value;
    const first = snapshotSignal.value;
    expect(live.status).toBe('connected');
    stream.send(4);
    stream.send(3);
    expect(snapshotSignal.value).toBe(first);
    stream.send(5, { archivedRoomsCount: 2 });
    for (let n = 0; n < 6; n++) {
      vi.advanceTimersByTime(4000);
      stream.heartbeat(5);
    }
    expect(connectionSignal.value).toBe(live);
    expect(snapshotSignal.value?.archivedRoomsCount).toBe(2);
    expect(stream.closed).toBe(false);
    expect(fetch).not.toHaveBeenCalled();
  });

  it('gives a retry its own deadline and accepts a new bridge sequence without replaying stale events', () => {
    const old = current();
    old.send(50);
    vi.advanceTimersByTime(15_000);
    expect(old.closed).toBe(true);
    expect(connectionSignal.value).toMatchObject({ status: 'reconnecting', attempt: 1 });
    vi.advanceTimersByTime(600);
    const next = current();
    expect(next.url).toBe('./api/events?lastEventId=50');
    old.dispatchEvent(new Event('error'));
    old.send(51, { lastError: 'stale error' });
    vi.advanceTimersByTime(9_000);
    expect(streams).toHaveLength(2);
    expect(next.closed).toBe(false);
    next.send(1);
    expect(connectionSignal.value.status).toBe('connected');
    next.heartbeat(2);
    expect(next.closed).toBe(true);
    vi.advanceTimersByTime(600);
    expect(current().url).toBe('./api/events?lastEventId=1');
  });

  it('never advances the cursor on an invalid snapshot or treats open and heartbeat alone as recovery', () => {
    const stream = current();
    stream.send(10);
    const retained = snapshotSignal.value;
    stream.dispatchEvent(new MessageEvent('snapshot', { data: '{}', lastEventId: '11' }));
    vi.advanceTimersByTime(600);
    expect(current().url).toBe('./api/events?lastEventId=10');
    current().dispatchEvent(new Event('open'));
    for (let n = 0; n < 5; n++) {
      current().heartbeat(11);
      vi.advanceTimersByTime(3000);
    }
    expect(snapshotSignal.value).toBe(retained);
    expect(connectionSignal.value).toMatchObject({ status: 'reconnecting', attempt: 2 });
    expect(current().closed).toBe(true);
  });

  it('rechecks a suspended tab, resumes a cached page once, and cleans up listeners and retries', () => {
    current().send(7);
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    vi.advanceTimersByTime(45_000);
    expect(current().closed).toBe(false);
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    expect(streams).toHaveLength(2);
    current().send(8);
    window.dispatchEvent(new Event('pagehide'));
    expect(current().closed).toBe(true);
    window.dispatchEvent(new Event('pageshow'));
    window.dispatchEvent(new Event('pageshow'));
    expect(streams).toHaveLength(3);
    expect(current().url).toBe('./api/events?lastEventId=8');
    current().dispatchEvent(new Event('error'));
    window.dispatchEvent(new Event('online'));
    vi.advanceTimersByTime(1000);
    expect(streams).toHaveLength(4);
    current().dispatchEvent(new Event('error'));
    stop();
    current().send(9);
    window.dispatchEvent(new Event('online'));
    window.dispatchEvent(new Event('pageshow'));
    document.dispatchEvent(new Event('visibilitychange'));
    vi.advanceTimersByTime(60_000);
    expect(streams).toHaveLength(4);
    expect(vi.getTimerCount()).toBe(0);
    expect(connectionSignal.value.status).toBe('disconnected');
  });

  it('defers a failed hidden stream until the console becomes visible', () => {
    current().send(4);
    const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(true);
    current().dispatchEvent(new Event('error'));
    vi.advanceTimersByTime(60_000);
    expect(streams).toHaveLength(1);
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    expect(streams).toHaveLength(2);
    expect(current().url).toBe('./api/events?lastEventId=4');
  });
});

describe('snapshot refresh races', () => {
  it('cancels an in-flight HTTP fallback offline and re-arms it on a fresh connection', async () => {
    let finish = (_value: UiSnapshot): void => {};
    const pending = new Promise<UiSnapshot>(resolve => { finish = resolve; });
    const request = vi.spyOn(busApi, 'getSnapshot').mockReturnValueOnce(pending).mockResolvedValueOnce(snapshot());
    vi.advanceTimersByTime(1500);
    window.dispatchEvent(new Event('offline'));
    expect(request.mock.calls[0]?.[0]?.aborted).toBe(true);
    finish(snapshot({ archivedRoomsCount: 2 }));
    await vi.advanceTimersByTimeAsync(20_000);
    expect(request).toHaveBeenCalledOnce();
    expect(snapshotSignal.value).toBeNull();
    window.dispatchEvent(new Event('online'));
    await vi.advanceTimersByTimeAsync(1500);
    expect(request).toHaveBeenCalledTimes(2);
    expect(snapshotSignal.value?.archivedRoomsCount).toBe(0);
    expect(connectionSignal.value.status).toBe('connecting');
    current().send(2);
    expect(connectionSignal.value.status).toBe('connected');
  });

  it('bounds a stalled fallback and recovers automatically on a healthy frame', async () => {
    vi.mocked(fetch).mockImplementationOnce((_input, init) => new Promise<Response>((_resolve, reject) => {
      init?.signal?.addEventListener('abort', () => reject(new Error('aborted')), { once: true });
    }));
    await vi.advanceTimersByTimeAsync(16_500);
    expect(loadStatusSignal.value).toBe('error');
    expect(loadErrorSignal.value).toBe('Snapshot request timed out');
    current().send(2);
    expect(loadStatusSignal.value).toBe('ready');
    expect(loadErrorSignal.value).toBeNull();
    expect(connectionSignal.value.status).toBe('connected');
  });

  it('falls back to HTTP for a delayed stream and ignores a late bootstrap response', async () => {
    let finish = (_value: UiSnapshot): void => {};
    const pending = new Promise<UiSnapshot>(resolve => { finish = resolve; });
    const request = vi.spyOn(busApi, 'getSnapshot').mockReturnValue(pending);
    vi.advanceTimersByTime(1500);
    expect(request).toHaveBeenCalledOnce();
    current().send(1, { archivedRoomsCount: 2 });
    expect(request.mock.calls[0]?.[0]?.aborted).toBe(true);
    finish(snapshot({ archivedRoomsCount: 1 }));
    await pending;
    expect(snapshotSignal.value?.archivedRoomsCount).toBe(2);
  });

  it('ignores an obsolete failure and cancels a refresh on teardown even if a response is already queued', async () => {
    current().send(1);
    const request = vi.spyOn(busApi, 'getSnapshot')
      .mockRejectedValueOnce(new Error('stale failure'))
      .mockResolvedValueOnce(snapshot({ archivedRoomsCount: 1 }))
      .mockResolvedValueOnce(snapshot({ archivedRoomsCount: 3 }));
    const obsolete = refreshSnapshot();
    const fresh = refreshSnapshot();
    await Promise.all([obsolete, fresh]);
    expect(request.mock.calls[0]?.[0]?.aborted).toBe(true);
    expect(loadStatusSignal.value).toBe('ready');
    expect(loadErrorSignal.value).toBeNull();
    const late = refreshSnapshot();
    stop();
    await late;
    expect(request.mock.calls[2]?.[0]?.aborted).toBe(true);
    expect(snapshotSignal.value?.archivedRoomsCount).toBe(1);
    expect(vi.getTimerCount()).toBe(0);
  });
});
