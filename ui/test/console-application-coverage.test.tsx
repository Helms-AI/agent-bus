import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import { render as mount } from 'preact';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { App } from '../src/App';
import { busApi, BusApiClient } from '../src/api/client';
import * as store from '../src/state/store';
import { parseHashRoute } from '../src/domain/selectors';
import { directorySignal } from '../src/state/namespaceDirectory';
import { operatorSnapshot } from './fixtures/operator-snapshot';
import { identity, message, room } from './fixtures/console-events';

const snapshot = operatorSnapshot({
  identities: [identity(), identity({ address: 'reviewer', actorKind: 'operator', operator: { handle: 'reviewer', name: 'Reviewer' } })],
  rooms: [room('review'), room('previous', { state: 'archived' })],
  envelopes: [
    message('mention', { mentioned: true, mentions: ['reviewer'] }),
    message('comment', { from: 'peer', fromAlias: 'Peer' }),
    message('out', { room: null, from: 'reviewer', to: 'other', subject: 'Outgoing note' }),
    message('in', { room: null, to: 'reviewer', subject: 'Incoming note' }),
  ],
  adapters: [{ adapter: 'nats', paused: true, pausedSince: null, pausedBy: null, pausedViaAll: false, reason: null }],
});

beforeEach(() => {
  window.sessionStorage.clear();
  window.history.replaceState(null, '', '#/inbox');
  store.routeSignal.value = parseHashRoute('#/inbox');
  store.detailsOpenSignal.value = true;
  store.sideOpenSignal.value = false;
  store.paletteOpenSignal.value = false;
  store.snapshotSignal.value = snapshot;
  store.loadStatusSignal.value = 'ready';
  store.themeSignal.value = 'dark';
  directorySignal.value = {
    defaultId: 'default',
    namespaces: [{ id: 'alternate', namespace: null, busMode: 'local', identity: null, connected: true, mentions: [] }],
  };
  vi.spyOn(BusApiClient.prototype, 'connectStream').mockReturnValue(() => {});
  vi.spyOn(busApi, 'getNamespaces').mockResolvedValue(directorySignal.value);
  vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(snapshot);
  vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  window.sessionStorage.clear();
  window.history.replaceState(null, '', '#/inbox');
  directorySignal.value = null;
  store.toastsSignal.value = [];
});

it('boots the actual browser entry point and responds to narrow-screen drawer controls', async () => {
  vi.stubGlobal('matchMedia', (query: string) => Object.assign(new EventTarget(), { matches: query.includes('max-width') }));
  const root = document.createElement('div');
  root.id = 'app';
  document.body.append(root);
  try {
    await act(async () => { await import('../src/main'); });
    const ui = within(root);
    expect(document.documentElement.dataset.theme).toBe('dark');
    fireEvent.click(ui.getByTitle('Switch to light'));
    expect(store.themeSignal.value).toBe('light');
    fireEvent.click(ui.getByTitle('Switch to dark'));
    expect(store.themeSignal.value).toBe('dark');
    fireEvent.click(ui.getByLabelText('Close details'));
    expect(store.detailsOpenSignal.value).toBe(false);
    fireEvent.click(ui.getByTitle('Toggle details'));
    expect(store.detailsOpenSignal.value).toBe(true);
    fireEvent.click(ui.getByRole('button', { name: 'Rooms and bus views' }));
    expect(store.sideOpenSignal.value).toBe(true);
    const scrim = root.querySelector<HTMLElement>('.ck-scrim');
    if (!scrim) throw new Error('No drawer backdrop');
    expect(scrim.hidden).toBe(false);
    fireEvent.click(scrim);
    expect(store.sideOpenSignal.value).toBe(false);
    expect(store.detailsOpenSignal.value).toBe(false);
  } finally {
    act(() => mount(null, root));
    root.remove();
  }
});

it('routes palette results to the correct mailbox, room, peer, direct recipient and namespace', () => {
  const ui = render(<App />);
  const choose = (label: string): void => {
    fireEvent.keyDown(window, { key: 'k', metaKey: true });
    const dialog = within(ui.getByRole('dialog', { name: 'Search messages, rooms, agents and commands' }));
    const search = dialog.getByRole('combobox');
    fireEvent.input(search, { target: { value: label } });
    fireEvent.keyDown(search, { key: 'Enter' });
    expect(store.paletteOpenSignal.value).toBe(false);
  };
  choose('Open requests');
  expect(store.routeSignal.value.trace.kind).toBe('requests');
  choose('Timeouts');
  expect(store.routeSignal.value.trace.kind).toBe('timeouts');
  choose('Inbox');
  expect(store.routeSignal.value.trace.kind).toBe('inbox');
  choose('#previous');
  expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'previous' });
  choose('Outgoing note');
  expect(store.routeSignal.value.trace).toEqual({ kind: 'direct', peer: 'other' });
  choose('Incoming note');
  expect(store.routeSignal.value.trace).toEqual({ kind: 'direct', peer: 'builder' });
  choose('builder codex');
  expect(store.routeSignal.value.selection).toEqual({ kind: 'peer', address: 'builder' });
  expect(store.detailsOpenSignal.value).toBe(true);
  choose('alternate');
  expect(store.routeSignal.value.connectionId).toBe('alternate');
  expect(store.snapshotSignal.value).toBeNull();
});

it('jumps to a mention, narrows the room by sender and only enters a new room on success', async () => {
  const ui = render(<App />);
  const sidebar = within(ui.getByRole('navigation', { name: 'Rooms and bus views' }));
  fireEvent.click(sidebar.getByText('Mentions'));
  expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'review' });
  fireEvent.click(within(sidebar.getByRole('region', { name: 'Senders' })).getByText('Peer'));
  expect(store.routeSignal.value.params.from).toBe('peer');
  fireEvent.click(ui.getByText('Resume'));
  expect(busApi.executeAction).toHaveBeenCalledWith('adapter_resume', { adapter: 'nats' });
  fireEvent.click(sidebar.getByText('New'));
  fireEvent.input(sidebar.getByLabelText('Room name'), { target: { value: 'planning' } });
  vi.mocked(busApi.executeAction).mockRejectedValueOnce(new Error('Room unavailable'));
  fireEvent.click(sidebar.getByText('Create room'));
  await waitFor(() => expect(store.toastsSignal.value.some((toast) => toast.text.includes('Room unavailable'))).toBe(true));
  expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'review' });
  fireEvent.click(sidebar.getByText('Create room'));
  await waitFor(() => expect(store.routeSignal.value.trace).toEqual({ kind: 'room', name: 'planning' }));
});
