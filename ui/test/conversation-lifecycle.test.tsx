import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { busApi, BusApiClient } from '../src/api/client';
import { operatorSnapshot } from './fixtures/operator-snapshot';
import { parseHashRoute } from '../src/domain/selectors';
import type { EnvelopeRecord, RoomRecord, UiSnapshot } from '../src/domain/types';
import { ConversationPage } from '../src/pages/ConversationPage';
import { applyTheme, detailsOpenSignal, loadStatusSignal, messageJumpSignal, paletteOpenSignal, routeSignal, snapshotSignal, themeSignal } from '../src/state/store';

const question: EnvelopeRecord = {
  id: 'question', seq: 1, ts: '2026-12-12T12:00:00Z', from: 'author', fromAlias: 'author',
  actorKind: 'agent', operator: null, signatureState: 'verified', to: 'team', room: 'team',
  thread: 'release', marker: 'QUESTION', subject: 'Release check', body: 'Can we release?',
  needs: 'answer', responders: ['reviewer'], replyTo: null, refs: [], ttl: null, expiresAt: null,
  via: ['nats'], protocol: null, fields: {}, handled: false, held: false, timedOut: false,
};

function reply(seq: number, marker: 'PROGRESS' | 'ANSWER'): EnvelopeRecord {
  return {
    ...question, seq, marker, id: `post-${seq}`, ts: `2026-12-12T12:00:0${seq}Z`,
    from: 'reviewer', fromAlias: 'reviewer', replyTo: question.id, needs: 'none', responders: [],
    body: marker === 'ANSWER' ? 'Ready for release.' : 'Still checking.',
  };
}

function publish(...replies: EnvelopeRecord[]): void {
  const snapshot: UiSnapshot = {
    ts: replies.at(-1)?.ts ?? question.ts, ready: true, connected: true, lastSyncAt: null, lastError: null,
    mode: 'readonly', actingOperator: null, sourceKind: 'mcp', wiretapConfigured: true, archivedRoomsCount: 0,
    status: { identity: null, version: null, busMode: 'nats', routes: ['nats'], endpointHost: null },
    adapters: [], service: { state: 'online', startedAt: null, uptime: null, healthy: true, supervisorId: null, failedExtensions: [] },
    updates: { currentVersion: null, latestVersion: null, updateAvailable: false },
    identities: [{
      address: 'reviewer-session', mailbox: 'reviewer', alias: 'generated-session-alias', host: 'cli', agentName: null,
      actorKind: 'agent', operator: null, repository: null, active: true, leaseUntil: null, presence: null,
      viewingRoom: null, collisionPolicy: null, sessionFingerprint: null, metadata: {},
    }],
    rooms: [], envelopes: [question, ...replies], openRequestIds: [], timeoutIds: [], records: [],
    protocol: { head: null, versions: [], adoption: [] }, extensions: [], supervisors: [],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [] }, doctor: null,
  };
  act(() => { snapshotSignal.value = snapshot; });
}

const answerLink = { name: 'Go to answer from @reviewer to Release check' };

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  messageJumpSignal.value = null;
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
  vi.restoreAllMocks();
});

describe('live question threads', () => {
  it('attaches an answer hidden by the sender filter and navigates in both directions', async () => {
    routeSignal.value = parseHashRoute('#/room/team?from=author');
    loadStatusSignal.value = 'ready';
    publish();
    const view = render(<ConversationPage />);
    const pending = (): string | undefined => view.container.querySelector('.ab-waiting-line')?.textContent ?? undefined;
    expect(pending()).toContain('@reviewer');
    expect(pending()).not.toContain('generated-session-alias');
    expect(view.getByRole('button', { name: 'Waiting 1' })).toBeTruthy();

    const progress = reply(2, 'PROGRESS');
    publish(progress);
    expect(pending()).toContain('@reviewer');
    expect(view.queryByRole('button', answerLink)).toBeNull();

    const answer = reply(3, 'ANSWER');
    publish(progress, answer);
    expect(pending()).toBeUndefined();
    expect(view.queryByRole('button', { name: 'Waiting 1' })).toBeNull();
    expect(view.container.querySelector('[data-timeline-key="post-3"]')).toBeNull();
    const link = view.getByRole('button', answerLink);
    expect(link.closest('[data-timeline-key]')?.getAttribute('data-timeline-key')).toBe(question.id);
    expect(link.textContent).toContain(answer.body);
    fireEvent.click(link);
    await waitFor(() => expect(routeSignal.value.params['thread']).toBe(question.thread));
    expect(routeSignal.value.params['from']).toBeUndefined();
    const linked = view.container.querySelector('[data-timeline-key="post-3"][data-answer-for="question"]');
    expect(linked).toBeTruthy();
    expect(view.container.querySelector('[data-timeline-key="post-2"]')?.hasAttribute('data-answer-for')).toBe(false);
    await waitFor(() => expect(linked?.contains(document.activeElement)).toBe(true));
    const backlink = view.getByRole('button', { name: 'Answer to Release check' });
    expect(linked?.contains(backlink)).toBe(true);
    fireEvent.click(backlink);
    await waitFor(() => expect(view.container.querySelector('[data-timeline-key="question"]')?.contains(document.activeElement)).toBe(true));
  });

  it('removes the question from Waiting only on a valid reply to that question', () => {
    routeSignal.value = parseHashRoute('#/room/team?filter=needs');
    loadStatusSignal.value = 'ready';
    const unrelated = { ...reply(2, 'ANSWER'), replyTo: null };
    publish(unrelated);
    const view = render(<ConversationPage />);
    expect(view.getByRole('button', { name: 'Waiting 1', pressed: true })).toBeTruthy();
    expect(view.getByText(question.body)).toBeTruthy();
    publish(unrelated, reply(3, 'ANSWER'));
    expect(view.getByRole('button', { name: 'Waiting 0', pressed: true })).toBeTruthy();
    expect(view.queryByText(question.body)).toBeNull();
    expect(view.getByText('Nothing waits for an answer here')).toBeTruthy();
  });

  it('keeps a follow-up question separate from its thread root', () => {
    routeSignal.value = parseHashRoute('#/room/team?order=threads');
    loadStatusSignal.value = 'ready';
    const followUp: EnvelopeRecord = {
      ...question, id: 'follow-up', seq: 2, ts: '2026-12-12T12:00:02Z',
      subject: 'Build check', body: 'Which build passed?', replyTo: question.id,
    };
    publish(followUp, { ...reply(3, 'ANSWER'), replyTo: followUp.id, body: 'The latest build.' });
    const view = render(<ConversationPage />);
    expect(view.getByRole('button', { name: 'Waiting 1' })).toBeTruthy();
    expect(view.queryByRole('button', answerLink)).toBeNull();
    const link = view.getByRole('button', { name: 'Go to answer from @reviewer to Build check' });
    expect(link.closest('[data-timeline-key]')?.getAttribute('data-timeline-key')).toBe(followUp.id);
    expect(view.getByRole('button', { name: 'Answer to Build check' }).closest('[data-answer-for]')
      ?.getAttribute('data-answer-for')).toBe(followUp.id);
  });

  it('reveals the matching answer even when newer progress has collapsed it in Threads', async () => {
    routeSignal.value = parseHashRoute('#/room/team?order=threads');
    loadStatusSignal.value = 'ready';
    publish(reply(2, 'ANSWER'), reply(3, 'PROGRESS'), reply(4, 'PROGRESS'), reply(5, 'PROGRESS'));
    const view = render(<ConversationPage />);
    expect(view.container.querySelector('[data-timeline-key="post-2"]')).toBeNull();
    fireEvent.click(view.getByRole('button', answerLink));
    await waitFor(() => expect(view.container.querySelector('[data-answer-for="question"]')?.contains(document.activeElement)).toBe(true));
    expect(view.container.querySelectorAll('[data-answer-for]')).toHaveLength(1);
  });
});

describe('room access and read receipts', () => {
  it('records only a visible verified room post and permits retry after a failed read', async () => {
    const seen = vi.spyOn(BusApiClient.prototype, 'seen')
      .mockRejectedValueOnce(new Error('Route temporarily unavailable'))
      .mockResolvedValue(undefined);
    vi.spyOn(BusApiClient.prototype, 'getConfigExplain').mockResolvedValue([]);
    const visibility = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
    const rejected: EnvelopeRecord[] = [
      { ...question, id: 'own', from: 'reviewer' },
      { ...question, id: 'held', held: true },
      { ...question, id: 'handled', handled: true },
      { ...question, id: 'unverified', signatureState: 'signed' },
      { ...question, id: 'direct', room: null, to: 'reviewer' },
    ];
    const base = operatorSnapshot({ envelopes: [question, ...rejected] });
    const snapshot: UiSnapshot = { ...base, status: { ...base.status, connectionId: 'review', identity: 'reviewer' } };
    snapshotSignal.value = snapshot;
    loadStatusSignal.value = 'ready';
    routeSignal.value = parseHashRoute('#/namespace/review/room/team');
    render(<ConversationPage />);
    const select = async (id: string): Promise<void> => {
      await act(async () => {
        routeSignal.value = { ...routeSignal.value, selection: { kind: 'env', id } };
      });
    };
    for (const entry of rejected) await select(entry.id);
    expect(seen).not.toHaveBeenCalled();

    visibility.mockReturnValue('hidden');
    await select(question.id);
    expect(seen).not.toHaveBeenCalled();
    visibility.mockReturnValue('visible');
    await select('held');
    await select(question.id);
    expect(seen).toHaveBeenCalledExactlyOnceWith(question.id);
    await select('held');
    await select(question.id);
    expect(seen.mock.calls).toEqual([[question.id], [question.id]]);

    await act(async () => {
      snapshotSignal.value = { ...snapshot, ts: '2026-12-12T12:00:05Z' };
    });
    expect(seen).toHaveBeenCalledTimes(2);
  });

  it('links invitations to the active namespace and removes the invitation link after archive', () => {
    const room: RoomRecord = {
      name: 'team', owner: 'reviewer', purpose: 'Release review', isPrivate: true, state: 'open',
      archivedAt: null, refs: [], membersKnown: true, members: [], viewers: [],
    };
    snapshotSignal.value = operatorSnapshot({ mode: 'readonly', rooms: [room], envelopes: [question] });
    loadStatusSignal.value = 'ready';
    routeSignal.value = parseHashRoute('#/namespace/review/room/team');
    const view = render(<ConversationPage />);
    expect(view.getByRole('link', { name: 'Invite' }).getAttribute('href')).toBe('#/namespace/review/enrollment?room=team');
    fireEvent.click(view.getByRole('button', { name: '0 members' }));
    expect(routeSignal.value.selection).toEqual({ kind: 'room', name: 'team' });
    act(() => {
      snapshotSignal.value = operatorSnapshot({
        mode: 'readonly', rooms: [{ ...room, state: 'archived', archivedAt: question.ts }], envelopes: [question],
      });
    });
    expect(view.queryByRole('link', { name: 'Invite' })).toBeNull();
    expect(view.getByText(/Archived room/)).toBeTruthy();
  });
});

describe('Console shell navigation', () => {
  it('opens messages and bus views through the palette and returns to the operator mailbox', async () => {
    vi.spyOn(busApi, 'connectStream').mockReturnValue(() => {});
    vi.spyOn(busApi, 'getNamespaces').mockResolvedValue({
      defaultId: 'default',
      namespaces: [{ id: 'default', namespace: null, busMode: 'local', identity: 'reviewer', connected: true, mentions: [] }],
    });
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
    const previousTheme = themeSignal.value;
    detailsOpenSignal.value = true;
    paletteOpenSignal.value = false;
    snapshotSignal.value = operatorSnapshot({ envelopes: [question] });
    loadStatusSignal.value = 'ready';
    const view = render(<App />);
    try {
      const palette = (match: string): HTMLElement => {
        fireEvent.click(view.getByRole('button', { name: 'Search messages, rooms, agents and commands' }));
        const input = within(view.getByRole('dialog', { name: 'Search messages, rooms, agents and commands' })).getByRole('combobox');
        fireEvent.input(input, { target: { value: match } });
        return input;
      };
      let input = palette('Release check');
      fireEvent.keyDown(input, { key: 'Enter' });
      expect(routeSignal.value.trace).toEqual({ kind: 'room', name: 'team' });
      expect(view.queryByRole('dialog', { name: 'Search messages, rooms, agents and commands' })).toBeNull();
      await waitFor(() => expect(view.getByText('Can we release?')).toBeTruthy());

      input = palette('Theme: light');
      fireEvent.keyDown(input, { key: 'Enter' });
      expect(document.documentElement.getAttribute('data-theme')).toBe('light');
      input = palette('Records');
      fireEvent.keyDown(input, { key: 'Enter' });
      expect(routeSignal.value.tab).toBe('records');

      fireEvent.click(view.getByRole('link', { name: 'Agent Bus, home' }));
      expect(routeSignal.value).toMatchObject({ tab: 'rooms', trace: { kind: 'inbox' } });
      fireEvent.click(view.getByTitle('Toggle details'));
      expect(detailsOpenSignal.value).toBe(false);
    } finally {
      applyTheme(previousTheme);
    }
  });
});

describe('Console room sidebar', () => {
  it('loads archives once on expansion and opens a newly created room only after the action succeeds', async () => {
    vi.spyOn(busApi, 'connectStream').mockReturnValue(() => {});
    vi.spyOn(busApi, 'getNamespaces').mockResolvedValue({
      defaultId: 'default',
      namespaces: [{ id: 'default', namespace: null, busMode: 'local', identity: 'reviewer', connected: true, mentions: [] }],
    });
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
    const archived: RoomRecord = {
      name: 'previous-room', owner: 'reviewer', purpose: 'Prior review', isPrivate: false,
      state: 'archived', archivedAt: question.ts, refs: [], membersKnown: true, members: [], viewers: [],
    };
    const load = vi.spyOn(busApi, 'getArchivedRooms').mockResolvedValue([archived]);
    const create = vi.spyOn(busApi, 'executeAction')
      .mockRejectedValueOnce(new Error('Room creation is temporarily unavailable'))
      .mockResolvedValue({});
    snapshotSignal.value = operatorSnapshot({ archivedRoomsCount: 1 });
    loadStatusSignal.value = 'ready';
    const view = render(<App />);
    const rooms = within(view.getByRole('region', { name: 'Rooms' }));
    expect(rooms.getByText('No open rooms.')).toBeTruthy();
    expect(load).not.toHaveBeenCalled();
    const archiveToggle = rooms.getByText('Archived (1)');
    fireEvent.click(archiveToggle);
    const archivedLink = await rooms.findByRole('link', { name: /previous-room/ });
    expect(load).toHaveBeenCalledOnce();
    fireEvent.click(archivedLink);
    expect(routeSignal.value.trace).toEqual({ kind: 'room', name: archived.name });
    fireEvent.click(archiveToggle);
    fireEvent.click(archiveToggle);
    await waitFor(() => expect(rooms.getByRole('link', { name: /previous-room/ })).toBeTruthy());
    expect(load).toHaveBeenCalledOnce();

    fireEvent.click(rooms.getByRole('button', { name: 'New' }));
    const submit = rooms.getByRole('button', { name: 'Create room' });
    expect(submit).toHaveProperty('disabled', true);
    const name = rooms.getByRole('textbox', { name: 'Room name' });
    fireEvent.input(name, { target: { value: ' current-room ' } });
    fireEvent.input(rooms.getByRole('textbox', { name: 'Purpose' }), { target: { value: ' Release checks ' } });
    await act(async () => { fireEvent.click(submit); });
    expect(create).toHaveBeenNthCalledWith(1, 'room_create', { name: 'current-room', purpose: 'Release checks' });
    expect(routeSignal.value.trace).toEqual({ kind: 'room', name: archived.name });
    expect(name).toHaveProperty('value', ' current-room ');

    await act(async () => { fireEvent.click(submit); });
    expect(create).toHaveBeenNthCalledWith(2, 'room_create', { name: 'current-room', purpose: 'Release checks' });
    await waitFor(() => expect(rooms.queryByRole('textbox', { name: 'Room name' })).toBeNull());
    expect(routeSignal.value.trace).toEqual({ kind: 'room', name: 'current-room' });
  });
});
