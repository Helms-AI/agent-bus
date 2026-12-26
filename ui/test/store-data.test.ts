import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import type { DoctorReport, EnvelopeRecord, ExtensionLogsPayload, IdentityRecord, NatsTopology, RoomRecord, UiDeltaEvent } from '../src/domain/types';
import { EMPTY_DRAFT } from '../src/organisms/Composer';
import {
  applyUiDelta,
  busyKeysSignal,
  clearDraft,
  composerNoticesSignal,
  configStateSignal,
  detailsOpenSignal,
  draftsSignal,
  doctorStateSignal,
  extensionLogsSignal,
  ensureSentenceLimit,
  loadArchivedRooms,
  loadConfigAndTopology,
  loadDoctor,
  loadExtensionLogs,
  messageJumpSignal,
  navigateTab,
  navigateTrace,
  openMessageThread,
  replyTargetIdSignal,
  resetExtensionLogs,
  routeSignal,
  runOperatorAction,
  saveDraft,
  selectItem,
  setQueryParam,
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
    window.sessionStorage.clear();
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
    window.sessionStorage.clear();
    window.history.replaceState(null, '', '#/inbox');
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('opens a message in its conversation and resets only the relevant filters and composer state', () => {
    const post: EnvelopeRecord = {
      id: 'question', seq: 1, ts: fixtureTime, from: 'reviewer', fromAlias: 'reviewer',
      actorKind: 'operator', operator: { handle: 'reviewer', name: 'Reviewer' }, signatureState: 'verified',
      to: 'peer', room: null, thread: 'delivery', marker: 'QUESTION', subject: 'Review', body: 'Ready?',
      needs: 'answer', replyTo: null, refs: [], ttl: null, expiresAt: null,
      via: [], protocol: null, fields: {}, handled: true, held: false, timedOut: false,
    };
    snapshotSignal.value = operatorSnapshot({ envelopes: [post, { ...post, id: 'room-post', to: 'ops', room: 'ops', thread: '' }] });
    navigateTrace({ kind: 'requests' });
    setQueryParam('filter', 'unanswered');
    selectItem({ kind: 'env', id: 'question' });
    expect(detailsOpenSignal.value).toBe(true);
    replyTargetIdSignal.value = 'old-reply';
    openMessageThread('unknown');
    expect(routeSignal.value.selection).toEqual({ kind: 'env', id: 'question' });

    openMessageThread('question');
    expect(routeSignal.value).toMatchObject({ trace: { kind: 'direct', peer: 'peer' }, selection: null, params: { thread: 'delivery' } });
    expect(messageJumpSignal.value).toBe('question');
    expect(replyTargetIdSignal.value).toBeNull();

    replyTargetIdSignal.value = 'question';
    composerNoticesSignal.value = ['Previous submission notice'];
    setQueryParam('thread', '');
    expect(routeSignal.value.params).toEqual({});
    expect(composerNoticesSignal.value).toEqual([]);
    expect(replyTargetIdSignal.value).toBe('question');

    openMessageThread('room-post');
    expect(routeSignal.value).toMatchObject({ trace: { kind: 'room', name: 'ops' }, selection: null, params: {} });
    expect(messageJumpSignal.value).toBe('room-post');
    expect(replyTargetIdSignal.value).toBeNull();
  });

  it('keeps independent drafts and selects an open room for a readonly viewer without a mailbox', () => {
    draftsSignal.value = {};
    const first = { ...EMPTY_DRAFT, body: 'Draft for the room' };
    const second = { ...EMPTY_DRAFT, body: 'Draft for the direct message' };
    saveDraft('room:ops', first);
    saveDraft('direct:peer', second);
    clearDraft('room:unknown');
    expect(draftsSignal.value).toEqual({ 'room:ops': first, 'direct:peer': second });
    clearDraft('room:ops');
    expect(draftsSignal.value).toEqual({ 'direct:peer': second });
    clearDraft('direct:peer');

    snapshotSignal.value = operatorSnapshot({
      mode: 'readonly', rooms: [room('archived', 'archived'), room('live', 'open')],
    });
    navigateTrace({ kind: 'inbox' });
    selectItem({ kind: 'room', name: 'archived' });
    setQueryParam('filter', 'former');
    navigateTab('records');
    navigateTab('rooms');
    expect(routeSignal.value).toMatchObject({ trace: { kind: 'room', name: 'live' }, selection: null, params: {} });
    expect(window.location.hash).toBe('#/room/live');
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

  it('clears pending action state on a namespace switch and drops the old receipt', async () => {
    const old = pending<{ notices: string[] }>();
    vi.spyOn(busApi, 'executeAction').mockReturnValueOnce(old.result).mockResolvedValue(undefined);

    const sending = runOperatorAction('send', { room: 'east-room' }, { success: 'Delivered to East' });
    expect(busyKeysSignal.value.size).toBe(1);
    switchNamespace('west');
    old.resolve({ notices: ['East delivery detail'] });

    await expect(sending).resolves.toEqual({
      ok: false, error: 'The connection changed. Check the original namespace before retrying.',
    });
    expect(busyKeysSignal.value.size).toBe(0);
    expect(toastsSignal.value).toEqual([]);
    expect(composerNoticesSignal.value).toEqual([]);
  });

  it('preserves actionable delivery notices and reports rejected operator actions', async () => {
    vi.spyOn(busApi, 'executeAction')
      .mockResolvedValueOnce({ notices: ['Queued for delivery', '', '   ', null] })
      .mockRejectedValueOnce('Mailbox unavailable')
      .mockRejectedValueOnce(new Error('Unknown extension'));

    await expect(runOperatorAction('reply', { id: 'post' }, { success: 'Reply sent' }))
      .resolves.toEqual({ ok: true, error: null });
    expect(composerNoticesSignal.value).toEqual(['Queued for delivery']);
    expect(toastsSignal.value.at(-1)).toMatchObject({ text: 'Reply sent' });
    await expect(runOperatorAction('send')).resolves.toEqual({ ok: false, error: 'Mailbox unavailable' });
    expect(composerNoticesSignal.value).toEqual([]);
    expect(toastsSignal.value.at(-1)).toMatchObject({ text: 'Could not run send: Mailbox unavailable', tone: 'error' });
    await expect(runOperatorAction('extension_restart', { adapter: 'relay' }, { failure: 'Could not restart relay' }))
      .resolves.toEqual({ ok: false, error: 'Unknown extension' });
    expect(toastsSignal.value.at(-1)).toMatchObject({
      text: 'Could not restart relay: Unknown extension', tone: 'error',
    });
    expect(busyKeysSignal.value.size).toBe(0);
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

  it('retries the composer limit after a failed read and ignores a previous namespace limit', async () => {
    const rows = [{ key: 'protocol.max_sentence_words', value: '18', source: 'config' }];
    const old = pending<typeof rows>();
    const read = vi.spyOn(busApi, 'getConfigExplain')
      .mockRejectedValueOnce(new Error('No config'))
      .mockReturnValueOnce(old.result);
    ensureSentenceLimit();
    ensureSentenceLimit();
    expect(read).toHaveBeenCalledTimes(1);
    await Promise.resolve();
    ensureSentenceLimit();
    expect(read).toHaveBeenCalledTimes(2);

    switchNamespace('west');
    old.resolve(rows);
    await old.result;
    expect(sentenceLimitSignal.value).toBeNull();
  });

  it('discards health diagnostics that finish after switching namespaces', async () => {
    const report: DoctorReport = { ranAt: fixtureTime, ok: 1, warn: 0, fail: 0, checks: [] };
    const topology: NatsTopology = { stream: 'east', buckets: [], grants: [] };
    const oldReport = pending<DoctorReport>();
    const oldTopology = pending<NatsTopology>();
    vi.spyOn(busApi, 'getDoctor').mockReturnValueOnce(oldReport.result);
    vi.spyOn(busApi, 'getNatsTopology').mockReturnValueOnce(oldTopology.result);
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValueOnce([
      { key: 'protocol.max_sentence_words', value: '18', source: 'config' },
    ]);

    const doctor = loadDoctor();
    const diagnostics = loadConfigAndTopology();
    switchNamespace('west');
    oldReport.resolve(report);
    oldTopology.resolve(topology);
    await Promise.all([doctor, diagnostics]);

    expect(doctorStateSignal.value).toEqual({ status: 'ready', data: null, error: null });
    expect(configStateSignal.value).toEqual({ status: 'loading', data: [], error: null });
    expect(topologyStateSignal.value).toEqual({ status: 'loading', data: null, error: null });
    expect(sentenceLimitSignal.value).toBeNull();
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

  it('applyUiDelta merges envelope_upsert, reaction_set, presence_delta, room_upsert, and status_patch identically to full snapshot', () => {
    const base = operatorSnapshot({
      rooms: [room('ops', 'open')],
      envelopes: [],
      identities: [],
    });

    const env: EnvelopeRecord = {
      id: 'm1', seq: 1, ts: fixtureTime, from: 'worker', fromAlias: 'worker',
      actorKind: 'agent', operator: null, signatureState: 'verified',
      to: 'ops', room: 'ops', thread: null, marker: 'PROGRESS', subject: 'Build', body: 'Green',
      needs: 'none', replyTo: null, refs: [], ttl: null, expiresAt: null,
      via: [], protocol: null, fields: {}, handled: false, held: false, timedOut: false,
    };

    let state = applyUiDelta(base, { kind: 'envelope_upsert', envelope: env });
    expect(state.envelopes).toEqual([env]);

    const reactionDelta: UiDeltaEvent = {
      kind: 'reaction_set',
      envelopeId: 'm1',
      reactions: [{ emoji: 'eyes', actors: [{ address: 'reviewer', at: fixtureTime }] }],
    };
    state = applyUiDelta(state, reactionDelta);
    expect(state.envelopes[0]?.seenBy).toEqual([{ address: 'reviewer', at: fixtureTime }]);

    const identity: IdentityRecord = {
      address: 'reviewer', agentName: 'reviewer', alias: 'reviewer', host: 'laptop',
      actorKind: 'operator', operator: { handle: 'reviewer', name: 'Reviewer' },
      repository: null, active: true, leaseUntil: fixtureTime, presence: 'viewing',
      viewingRoom: 'ops', collisionPolicy: null, sessionFingerprint: null, metadata: {},
    };
    state = applyUiDelta(state, { kind: 'presence_delta', identity });
    expect(state.identities).toEqual([identity]);
    expect(state.rooms[0]?.viewers).toEqual([
      {
        address: 'reviewer',
        alias: 'reviewer',
        actorKind: 'operator',
        operator: { handle: 'reviewer', name: 'Reviewer' },
        presence: 'viewing',
        since: fixtureTime,
      },
    ]);

    const newRoom = room('alpha', 'archived');
    state = applyUiDelta(state, { kind: 'room_upsert', room: newRoom });
    expect(state.rooms.map((r) => r.name)).toEqual(['alpha', 'ops']);
    expect(state.archivedRoomsCount).toBe(1);

    state = applyUiDelta(state, {
      kind: 'status_patch',
      connected: false,
      status: { ...state.status, busMode: 'nats', namespace: 'prod' },
    });
    expect(state.connected).toBe(false);
    expect(state.status.busMode).toBe('nats');
    expect(state.status.namespace).toBe('prod');
  });

  it('TestPresenceDeltaUpdatesRoomViewerBadgesWithoutMutatingMembers', () => {
    const initialMembers = [
      { address: 'worker-a', actorKind: 'agent' as const, status: 'member', at: fixtureTime },
    ];
    const opsRoom: RoomRecord = {
      ...room('ops', 'open'),
      membersKnown: true,
      members: initialMembers,
    };
    const otherRoom: RoomRecord = {
      ...room('design', 'open'),
      membersKnown: true,
      members: initialMembers,
    };
    const base = operatorSnapshot({
      rooms: [opsRoom, otherRoom],
      identities: [],
    });

    const viewerIdentity: IdentityRecord = {
      address: 'alice-viewer',
      agentName: null,
      alias: 'alice',
      host: 'operator',
      actorKind: 'operator',
      operator: { handle: 'alice', name: 'Alice' },
      repository: null,
      active: true,
      leaseUntil: fixtureTime,
      presence: 'viewing',
      viewingRoom: 'ops',
      collisionPolicy: null,
      sessionFingerprint: null,
      metadata: {},
    };

    // 1. Ephemeral viewing presence adds viewer badge to ops without touching ops.members.
    let next = applyUiDelta(base, { kind: 'presence_delta', identity: viewerIdentity });
    const opsAfterView = next.rooms.find((r) => r.name === 'ops');
    const designAfterView = next.rooms.find((r) => r.name === 'design');
    expect(opsAfterView?.viewers).toEqual([
      {
        address: 'alice-viewer',
        alias: 'alice',
        actorKind: 'operator',
        operator: { handle: 'alice', name: 'Alice' },
        presence: 'viewing',
        since: fixtureTime,
      },
    ]);
    expect(opsAfterView?.members).toEqual(initialMembers);
    expect(designAfterView?.viewers).toEqual([]);

    // 2. Transitioning to composing updates viewer badge state without mutating room.members.
    next = applyUiDelta(next, {
      kind: 'presence_delta',
      identity: { ...viewerIdentity, presence: 'composing' },
    });
    expect(next.rooms.find((r) => r.name === 'ops')?.viewers[0]?.presence).toBe('composing');
    expect(next.rooms.find((r) => r.name === 'ops')?.members).toEqual(initialMembers);

    // 3. Clearing presence to active removes the viewer badge without mutating room.members.
    next = applyUiDelta(next, {
      kind: 'presence_delta',
      identity: { ...viewerIdentity, presence: 'active', viewingRoom: null },
    });
    expect(next.rooms.find((r) => r.name === 'ops')?.viewers).toEqual([]);
    expect(next.rooms.find((r) => r.name === 'ops')?.members).toEqual(initialMembers);
  });
});
