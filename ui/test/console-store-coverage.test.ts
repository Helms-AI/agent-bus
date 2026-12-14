import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { busApi, BusApiClient } from '../src/api/client';
import { MentionReadStore } from '../src/state/mentionReads';
import { directorySignal, namespaceRows, startNamespaceDirectory } from '../src/state/namespaceDirectory';
import * as store from '../src/state/store';
import { parseHashRoute } from '../src/domain/selectors';
import { message, room } from './fixtures/console-events';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

const notice = { id: 'event', room: 'review', from: 'builder', ts: fixtureTime, requested: false };
const snap = operatorSnapshot({
  rooms: [room('review')],
  envelopes: [message(notice.id, { mentioned: true, mentions: ['reviewer'] })],
});
const directory = { defaultId: 'default', namespaces: namespaceRows(null, snap) };

beforeEach(() => {
  vi.useFakeTimers();
  window.history.replaceState(null, '', '#/inbox');
  store.routeSignal.value = parseHashRoute('#/inbox');
  store.snapshotSignal.value = snap;
  store.toastsSignal.value = [];
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  directorySignal.value = null;
  window.history.replaceState(null, '', '#/inbox');
});

it('retains in-memory mention reads and visual preferences when storage is unavailable', () => {
  const denied = (): never => { throw new Error('Storage unavailable'); };
  vi.spyOn(Storage.prototype, 'getItem').mockImplementation(denied);
  vi.spyOn(Storage.prototype, 'setItem').mockImplementation(denied);
  const reads = new MentionReadStore();
  expect(reads.unread(snap).map((row) => row.id)).toEqual([notice.id]);
  reads.read(snap, notice.id);
  expect(reads.unread(snap)).toEqual([]);
  store.applyTheme('light');
  expect(document.documentElement.dataset.theme).toBe('light');
});

it('clears stale directory activity on failure, skips background refresh and aborts pending work on close', async () => {
  const hidden = vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  const get = vi.spyOn(busApi, 'getNamespaces').mockResolvedValueOnce(directory)
    .mockRejectedValueOnce(new Error('No connection'))
    .mockImplementation(() => new Promise(() => {}));
  const stop = startNamespaceDirectory();
  try {
    window.dispatchEvent(new Event('online'));
    expect(get).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(0);
    expect(namespaceRows(directorySignal.value, null)[0]?.mentions[0]?.id).toBe(notice.id);
    hidden.mockReturnValue(true);
    await vi.advanceTimersByTimeAsync(5000);
    expect(get).toHaveBeenCalledTimes(1);
    hidden.mockReturnValue(false);
    document.dispatchEvent(new Event('visibilitychange'));
    await vi.advanceTimersByTimeAsync(0);
    expect(directorySignal.value?.namespaces[0]).toMatchObject({ connected: false, mentions: [] });
    await vi.advanceTimersByTimeAsync(15000);
    expect(get.mock.calls[2]?.[0].aborted).toBe(true);
  } finally {
    stop();
  }
  window.dispatchEvent(new Event('online'));
  expect(get).toHaveBeenCalledTimes(3);
});

it('keeps the last snapshot through refresh failures and expires errors later than ordinary notices', async () => {
  vi.spyOn(busApi, 'getSnapshot').mockRejectedValueOnce('disconnected');
  await store.refreshSnapshot();
  expect(store.snapshotSignal.value).toBe(snap);
  expect(store.toastsSignal.value[0]?.text).toBe('Could not refresh: disconnected');
  store.pushToast('Retrying');
  store.pushToast('Queued');
  const queued = store.toastsSignal.value.find((t) => t.text === 'Queued');
  if (!queued) throw new Error('Missing queued toast');
  store.dismissToast(queued.id);
  await vi.advanceTimersByTimeAsync(5200);
  expect(store.toastsSignal.value.map((t) => t.tone)).toEqual(['error']);
  await vi.advanceTimersByTimeAsync(5200);
  expect(store.toastsSignal.value).toEqual([]);
});

it('reports a bootstrap timeout and routes a recovered passive bridge to its first room', async () => {
  store.snapshotSignal.value = null;
  vi.spyOn(busApi, 'getSnapshot').mockImplementationOnce((signal) => new Promise((_, reject) => {
    signal?.addEventListener('abort', () => reject(new Error('aborted')));
  })).mockResolvedValueOnce({ ...snap, mode: 'readonly', actingOperator: null });
  const loading = store.refreshSnapshot();
  await vi.advanceTimersByTimeAsync(15000);
  await loading;
  expect(store.loadErrorSignal.value).toBe('Snapshot request timed out');
  await store.refreshSnapshot();
  expect(store.loadStatusSignal.value).toBe('ready');
  expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'review' });
});

it('reports non-Error details and ignores failures belonging to a previous extension selection', async () => {
  vi.spyOn(busApi, 'getExtensionDetail').mockRejectedValueOnce('old detail').mockRejectedValueOnce('new detail');
  vi.spyOn(busApi, 'getExtensionLogs').mockRejectedValueOnce('old logs').mockRejectedValueOnce('new logs');
  vi.spyOn(busApi, 'getDoctor').mockRejectedValue('offline');
  vi.spyOn(busApi, 'getArchivedRooms').mockRejectedValue('archive offline');
  await Promise.all(['old', 'new'].flatMap((name) => [store.loadExtensionDetail(name), store.loadExtensionLogs(name)]));
  expect(store.extensionDetailSignal.value).toMatchObject({ name: 'new', error: 'new detail' });
  expect(store.extensionLogsSignal.value).toMatchObject({ name: 'new', error: 'new logs' });
  await store.loadDoctor();
  await store.loadArchivedRooms();
  expect(store.doctorStateSignal.value.error).toBe('offline');
  expect(store.toastsSignal.value[0]?.text).toContain('archive offline');
});

it('responds to system theme and drawer breakpoints, and retires listeners on unmount', () => {
  const light = Object.assign(new EventTarget(), { matches: false });
  const narrow = Object.assign(new EventTarget(), { matches: false });
  const side = Object.assign(new EventTarget(), { matches: false });
  vi.stubGlobal('matchMedia', (query: string) => query.includes('scheme') ? light : query.includes('1179') ? narrow : side);
  vi.spyOn(busApi, 'connectStream').mockReturnValue(() => {});
  store.themeSignal.value = 'system';
  store.paletteOpenSignal.value = false;
  const stop = store.startStoreLifecycle();
  const key = (value: string, mods: KeyboardEventInit = {}): void => {
    window.dispatchEvent(new KeyboardEvent('keydown', { key: value, ...mods }));
  };
  try {
    light.matches = true;
    light.dispatchEvent(new Event('change'));
    expect(document.documentElement.dataset.theme).toBe('light');
    store.applyTheme('dark');
    light.dispatchEvent(new Event('change'));
    expect(document.documentElement.dataset.theme).toBe('dark');
    narrow.matches = side.matches = true;
    store.sideOpenSignal.value = store.detailsOpenSignal.value = true;
    narrow.dispatchEvent(new Event('change'));
    side.dispatchEvent(new Event('change'));
    expect(store.sideOpenSignal.value).toBe(false);
    expect(store.detailsOpenSignal.value).toBe(false);
    key('k', { ctrlKey: true });
    expect(store.paletteOpenSignal.value).toBe(true);
    key('Escape');
    expect(store.paletteOpenSignal.value).toBe(false);
    store.sideOpenSignal.value = true;
    key('Escape');
    expect(store.sideOpenSignal.value).toBe(false);
    store.selectItem({ kind: 'env', id: notice.id });
    key('Escape');
    expect(store.routeSignal.value.selection).toBeNull();
    key('Escape');
    expect(store.detailsOpenSignal.value).toBe(false);
    store.detailsOpenSignal.value = true;
    store.openMessageThread(notice.id);
    expect(store.detailsOpenSignal.value).toBe(false);
    expect(store.routeSignal.value.params.thread).toBe('changes');
  } finally {
    stop();
  }
  narrow.matches = false;
  narrow.dispatchEvent(new Event('change'));
  key('k', { metaKey: true });
  expect(store.detailsOpenSignal.value).toBe(false);
  expect(store.paletteOpenSignal.value).toBe(false);
});

it('rejects invalid connections and retires pending loads when jumping to another namespace mention', async () => {
  const connect = vi.spyOn(BusApiClient.prototype, 'connectStream').mockReturnValue(() => {});
  vi.spyOn(busApi, 'getArchivedRooms').mockResolvedValue([room('stale')]);
  vi.spyOn(busApi, 'getDoctor').mockRejectedValue(new Error('old failure'));
  const stop = store.startStoreLifecycle();
  try {
    store.switchNamespace('invalid path');
    expect(connect).toHaveBeenCalledTimes(1);
    const pending = Promise.all([store.loadArchivedRooms(), store.loadDoctor()]);
    store.switchNamespace('second', notice);
    store.switchNamespace('second');
    await pending;
    expect(connect).toHaveBeenCalledTimes(2);
    expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'review' });
    expect(store.messageJumpSignal.value).toBe(notice.id);
    expect(store.snapshotSignal.value).toBeNull();
    expect(store.doctorStateSignal.value.error).toBeNull();
  } finally {
    stop();
  }
});
