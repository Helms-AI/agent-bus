import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import type { DoctorReport, ExtensionLogsPayload, NatsTopology, RoomRecord } from '../src/domain/types';
import {
  configStateSignal,
  doctorStateSignal,
  extensionLogsSignal,
  loadArchivedRooms,
  loadConfigAndTopology,
  loadDoctor,
  loadExtensionLogs,
  resetExtensionLogs,
  sentenceLimitSignal,
  snapshotSignal,
  startStoreLifecycle,
  switchNamespace,
  toastsSignal,
  topologyStateSignal,
} from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

function room(name: string, state: RoomRecord['state']): RoomRecord {
  return {
    name, state, owner: 'reviewer', purpose: null, isPrivate: false,
    archivedAt: state === 'archived' ? fixtureTime : null,
    refs: [], membersKnown: false, members: [], viewers: [],
  };
}

function logs(name: string): ExtensionLogsPayload {
  return { name, source: 'worker', supervisorId: 'primary', fsmState: 'running', lines: ['Tap ready'] };
}

function pending<T>(): { readonly result: Promise<T>; readonly resolve: (value: T) => void } {
  let resolve!: (value: T) => void;
  const result = new Promise<T>((complete) => { resolve = complete; });
  return { result, resolve };
}

describe('Console data requests', () => {
  let stop: () => void;

  beforeEach(() => {
    window.history.replaceState(null, '', '#/inbox');
    vi.stubGlobal('EventSource', class extends EventTarget {
      close(): void {}
    });
    stop = startStoreLifecycle();
    snapshotSignal.value = operatorSnapshot();
    toastsSignal.value = [];
  });

  afterEach(() => {
    stop();
    snapshotSignal.value = null;
    window.history.replaceState(null, '', '#/inbox');
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('retries archived-room failures and coalesces concurrent reads before merging the room list', async () => {
    snapshotSignal.value = operatorSnapshot({
      rooms: [room('current', 'open'), room('former', 'open')], archivedRoomsCount: 1,
    });
    const response = pending<readonly RoomRecord[]>();
    const read = vi.spyOn(busApi, 'getArchivedRooms')
      .mockRejectedValueOnce(new Error('Archive temporarily unavailable'))
      .mockReturnValueOnce(response.result);

    await loadArchivedRooms();
    expect(toastsSignal.value.at(-1)).toMatchObject({
      text: 'Could not load archived rooms: Archive temporarily unavailable', tone: 'error',
    });
    const first = loadArchivedRooms();
    const second = loadArchivedRooms();
    expect(read).toHaveBeenCalledTimes(2);
    response.resolve([room('former', 'archived'), room('earlier', 'archived')]);
    await Promise.all([first, second]);
    expect(snapshotSignal.value?.rooms.map(({ name, state }) => [name, state])).toEqual([
      ['current', 'open'], ['earlier', 'archived'], ['former', 'archived'],
    ]);
    expect(snapshotSignal.value?.archivedRoomsCount).toBe(2);
    await loadArchivedRooms();
    expect(read).toHaveBeenCalledTimes(2);
  });

  it('discards archived rooms and logs when the operator switches namespace mid-request', async () => {
    const archives = pending<readonly RoomRecord[]>();
    const oldLogs = pending<ExtensionLogsPayload>();
    vi.spyOn(busApi, 'getArchivedRooms').mockReturnValue(archives.result);
    vi.spyOn(busApi, 'getExtensionLogs').mockReturnValue(oldLogs.result);
    vi.spyOn(busApi, 'executeAction').mockResolvedValue(undefined);
    const loadingArchives = loadArchivedRooms();
    const loadingLogs = loadExtensionLogs('old-tap');

    switchNamespace('west');
    const west = operatorSnapshot({ rooms: [room('west-room', 'open')] });
    snapshotSignal.value = west;
    archives.resolve([room('other-namespace', 'archived')]);
    oldLogs.resolve(logs('old-tap'));
    await Promise.all([loadingArchives, loadingLogs]);

    expect(snapshotSignal.value).toBe(west);
    expect(extensionLogsSignal.value).toEqual({ name: null, status: 'ready', data: null, error: null });
    expect(toastsSignal.value).toEqual([]);
  });

  it('loads extension logs, displays a read failure, and ignores a response after closing the view', async () => {
    const outstanding = pending<ExtensionLogsPayload>();
    const read = vi.spyOn(busApi, 'getExtensionLogs')
      .mockResolvedValueOnce(logs('tap'))
      .mockRejectedValueOnce(new Error('Supervisor unavailable'))
      .mockReturnValueOnce(outstanding.result);
    await loadExtensionLogs('tap');
    expect(extensionLogsSignal.value).toEqual({ name: 'tap', status: 'ready', data: logs('tap'), error: null });
    await loadExtensionLogs('another-tap');
    expect(extensionLogsSignal.value).toEqual({
      name: 'another-tap', status: 'error', data: null, error: 'Supervisor unavailable',
    });
    const loading = loadExtensionLogs('closed-tap');
    expect(extensionLogsSignal.value).toMatchObject({ name: 'closed-tap', status: 'loading' });
    resetExtensionLogs();
    outstanding.resolve(logs('closed-tap'));
    await loading;
    expect(extensionLogsSignal.value).toEqual({ name: null, status: 'ready', data: null, error: null });
    expect(read.mock.calls).toEqual([['tap'], ['another-tap'], ['closed-tap']]);
  });

  it('keeps configuration and topology outcomes independent and reports diagnostic failures', async () => {
    const rows = [{ key: 'protocol.max_sentence_words', value: '18', source: 'config' }];
    const topology: NatsTopology = { stream: 'fixture', buckets: [], grants: [] };
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValueOnce(rows).mockRejectedValueOnce(new Error('No config'));
    vi.spyOn(busApi, 'getNatsTopology').mockRejectedValueOnce(new Error('No broker')).mockResolvedValueOnce(topology);
    await loadConfigAndTopology();
    expect(configStateSignal.value).toEqual({ status: 'ready', data: rows, error: null });
    expect(sentenceLimitSignal.value).toBe(18);
    expect(topologyStateSignal.value).toEqual({ status: 'error', data: null, error: 'No broker' });
    await loadConfigAndTopology();
    expect(configStateSignal.value).toEqual({ status: 'error', data: [], error: 'No config' });
    expect(topologyStateSignal.value).toEqual({ status: 'ready', data: topology, error: null });

    const report: DoctorReport = { ranAt: fixtureTime, ok: 1, warn: 0, fail: 0, checks: [] };
    const read = vi.spyOn(busApi, 'getDoctor').mockResolvedValueOnce(report).mockRejectedValueOnce(new Error('Probe failed'));
    await loadDoctor(true);
    expect(read).toHaveBeenCalledWith(true);
    expect(doctorStateSignal.value).toEqual({ status: 'ready', data: report, error: null });
    await loadDoctor();
    expect(doctorStateSignal.value).toEqual({ status: 'error', data: report, error: 'Probe failed' });
  });
});
