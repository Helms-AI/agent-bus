import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';
import { CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BusBridgeFacade } from '../server/facade';
import { busAttention, parseHashRoute } from '../src/domain/selectors';
import { ProtocolPage } from '../src/pages/ProtocolPage';
import { loadErrorSignal, loadStatusSignal, routeSignal, snapshotSignal, toastsSignal } from '../src/state/store';

interface Head {
  readonly sequence: number;
  readonly revision: string;
}

const active: Head = { sequence: 2, revision: 'new' };
const older: Head = { sequence: 1, revision: 'old' };
const builtin: Head = { sequence: 0, revision: 'builtin' };

async function bridge<T>(status: () => T, shown?: Head): Promise<BusBridgeFacade> {
  const config = loadConfig({ AGENT_BUS_UI_MODE: 'readonly' });
  const source = new CliBusSource(config);
  vi.spyOn(source, 'callTool').mockImplementation(async (name) => {
    if (name === 'protocol_show') return shown ?? null;
    if (name === 'protocol_versions') return shown === active ? [active, older] : [];
    if (name === 'protocol_status') return status();
    return [];
  });
  const facade = new BusBridgeFacade(config, source);
  await facade.refreshAll();
  return facade;
}

function display(facade: BusBridgeFacade, route = '#/protocol'): HTMLElement {
  snapshotSignal.value = facade.getSnapshot();
  loadStatusSignal.value = 'ready';
  routeSignal.value = parseHashRoute(route);
  return render(<ProtocolPage />).getByRole('region', { name: 'Fleet adoption' });
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  loadErrorSignal.value = null;
  toastsSignal.value = [];
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
});

describe('Fleet adoption', () => {
  it('keeps missing built-in receipts neutral without losing an explicit sequence zero', async () => {
    const facade = await bridge(() => ({
      coverage: [
        { session: 'newcomer', status: 'pending', last_revision: null },
        { session: 'confirmed', status: 'delivered', last_revision: builtin.revision },
      ],
    }), builtin);
    const snapshot = facade.getSnapshot();
    expect(snapshot.protocol.adoption).toEqual([
      { identity: 'newcomer', sequenceHeld: null, state: 'unconfirmed', lagging: false },
      { identity: 'confirmed', sequenceHeld: 0, state: 'current', lagging: false },
    ]);
    expect(busAttention(snapshot).some(({ id }) => id === 'protocol')).toBe(false);
    const region = display(facade);
    expect(within(region).getByRole('status').textContent).toBe('1 current, 0 behind, 1 unconfirmed');
    expect(region.textContent).toContain('built-in protocol uses sequence 0');
    expect(region.querySelector('[data-state="warn"]')).toBeNull();
  });

  it('links to only the confirmed older sessions and keeps full counts across filters', async () => {
    const facade = await bridge(() => ({
      coverage: [
        { session: 'first', agent: 'shared', status: 'pending', last_revision: older.revision },
        { session: 'second', agent: 'shared', status: 'pending', last_revision: null },
        { session: 'third', agent: 'shared', status: 'loaded', last_revision: active.revision },
      ],
    }), active);
    const alert = busAttention(facade.getSnapshot()).find(({ id }) => id === 'protocol');
    expect(alert?.text).toBe('1 session is behind the active protocol');
    const fleet = within(display(facade, alert?.href));
    const filters = within(fleet.getByRole('group', { name: 'Filter fleet adoption' }));
    expect(filters.getByRole('button', { name: 'Behind', pressed: true })).toBeTruthy();
    expect(fleet.getByRole('listitem').textContent).toContain('first');
    const button = filters.getByRole('button', { name: 'Unconfirmed' });
    button.focus();
    fireEvent.click(button);
    expect(document.activeElement).toBe(button);
    expect(button.getAttribute('aria-pressed')).toBe('true');
    expect(fleet.getByRole('listitem').textContent).toContain('second');
    expect(fleet.getByRole('listitem').textContent).toContain('No confirmed sequence');
    fireEvent.click(filters.getByRole('button', { name: 'Current' }));
    expect(fleet.getByRole('listitem').textContent).toContain('third');
    expect(fleet.getByRole('status').textContent).toBe('1 current, 1 behind, 1 unconfirmed');
    fireEvent.click(filters.getByRole('button', { name: 'All' }));
    expect(fleet.getAllByRole('listitem')).toHaveLength(3);
    expect(routeSignal.value.params['adoption']).toBeUndefined();
  });

  it('uses the newest signed CLI receipt per session in either order and the status head without show', async () => {
    const facade = await bridge(() => ({
      active,
      agents: [
        { data: { session: 'a', status: 'loaded', ...older } },
        { data: { session: 'b', status: 'delivered', ...active } },
        { data: { session: 'a', status: 'delivered', ...active } },
        { data: { session: 'b', status: 'loaded', ...older } },
        { data: { session: 'c', status: 'loaded', ...builtin } },
      ],
    }));
    expect(facade.getSnapshot().protocol.adoption).toEqual([
      { identity: 'a', sequenceHeld: 2, state: 'current', lagging: false },
      { identity: 'b', sequenceHeld: 2, state: 'current', lagging: false },
      { identity: 'c', sequenceHeld: 0, state: 'behind', lagging: true },
    ]);
  });

  it('checks pending coverage against session receipts when versions are missing', async () => {
    const facade = await bridge(() => ({
      active,
      coverage: [
        { session: 'a', status: 'pending', last_revision: older.revision },
        { session: 'b', status: 'pending', last_revision: 'unknown' },
        { session: 'c', status: 'pending', last_revision: older.revision },
      ],
      agents: [
        { data: { session: 'a', status: 'loaded', ...older } },
        { data: { session: 'b', status: 'loaded', ...older } },
        { data: { session: 'c', status: 'unsupported', ...older } },
        { data: { session: 'archived', status: 'loaded', ...older } },
      ],
    }));
    expect(facade.getSnapshot().protocol.adoption).toEqual([
      { identity: 'a', sequenceHeld: 1, state: 'behind', lagging: true },
      { identity: 'b', sequenceHeld: null, state: 'unconfirmed', lagging: false },
      { identity: 'c', sequenceHeld: null, state: 'unconfirmed', lagging: false },
    ]);
  });

  it('keeps direct rows neutral for missing, malformed, unsupported, conflicting, and future evidence', async () => {
    const facade = await bridge(() => [
      { identity: 'absent', sequence: null },
      { identity: 'invalid', sequence: 'not a number' },
      { identity: 'unsupported', status: 'unsupported', ...older },
      { identity: 'unknown', status: 'unrecognized', ...older },
      { identity: 'mismatch', sequence: 1, revision: active.revision },
      { identity: 'future', sequence: 3 },
    ], active);
    const snapshot = facade.getSnapshot();
    expect(snapshot.protocol.adoption.map((r) => r.state)).toEqual(Array(6).fill('unconfirmed'));
    expect(busAttention(snapshot).some(({ id }) => id === 'protocol')).toBe(false);
  });

  it('does not let a receipt override contradictory or unsupported coverage', async () => {
    const facade = await bridge(() => ({
      coverage: [
        { session: 'a', status: 'pending', last_revision: older.revision, sequence: active.sequence },
        { session: 'b', status: 'pending', last_revision: older.revision },
        { session: 'c', status: 'loaded', last_revision: active.revision },
        { session: 'd', status: 'unknown', last_revision: older.revision },
        { session: 'e', status: 'unsupported', last_revision: active.revision },
      ],
      agents: [
        { data: { session: 'a', status: 'loaded', ...older } },
        { data: { session: 'b', status: 'loaded', ...active } },
        { data: { session: 'c', status: 'loaded', ...older } },
        { data: { session: 'd', status: 'loaded', ...older } },
        { data: { session: 'e', status: 'loaded', ...active } },
      ],
    }), active);
    const snapshot = facade.getSnapshot();
    expect(snapshot.protocol.adoption.map((r) => r.state)).toEqual(Array(5).fill('unconfirmed'));
    expect(snapshot.protocol.adoption.every((r) => r.sequenceHeld === null)).toBe(true);
    expect(busAttention(snapshot).some(({ id }) => id === 'protocol')).toBe(false);
  });

  it('resolves equal sequence receipt ties by time, then supported evidence, in either order', async () => {
    const past = '2026-01-01T00:00:00Z';
    const recent = '2026-01-01T00:01:00Z';
    for (const reverse of [false, true]) {
      const agents = [
        { data: { session: 'a', status: 'unsupported', ...active, at: past } },
        { data: { session: 'a', status: 'loaded', ...active, at: recent } },
        { data: { session: 'b', status: 'unsupported', ...older, at: recent } },
        { data: { session: 'b', status: 'loaded', ...older, at: past } },
        { data: { session: 'c', status: 'unsupported', ...active } },
        { data: { session: 'c', status: 'delivered', ...active } },
      ];
      const facade = await bridge(() => ({ active, agents: reverse ? agents.reverse() : agents }));
      const { adoption } = facade.getSnapshot().protocol;
      expect(Object.fromEntries(adoption.map((row) => [row.identity, row.state]))).toEqual({
        a: 'current', b: 'unconfirmed', c: 'current',
      });
    }
  });

  it('never invents a head and drops the previous alert after a failed status refresh', async () => {
    const noHead = await bridge(() => [{ session: 'a', sequence: 0 }]);
    expect(noHead.getSnapshot().protocol.adoption[0]?.state).toBe('unconfirmed');
    let fail = false;
    const facade = await bridge(() => {
      if (fail) throw new Error('unavailable');
      return [{ session: 'a', sequence: 1 }];
    }, active);
    expect(busAttention(facade.getSnapshot()).some(({ id }) => id === 'protocol')).toBe(true);
    fail = true;
    await facade.refreshAll();
    expect(busAttention(facade.getSnapshot()).some(({ id }) => id === 'protocol')).toBe(false);
    expect(display(facade).textContent).toContain('No session adoption data is available');
  });
});

describe('Console protocol revision', () => {
  it('renders the active rules and revision history after retrying a failed snapshot', async () => {
    const snapshot = operatorSnapshot({
      protocol: {
        head: {
          ...active, id: 'review-protocol', title: 'Review room protocol', activatedAt: fixtureTime,
          source: 'signed', markers: ['QUESTION'], rules: [{ marker: 'QUESTION', summary: 'Reply to the request' }],
        },
        versions: [
          { ...active, state: 'active', publishedBy: 'review-author', at: fixtureTime },
          { ...older, state: 'superseded', publishedBy: null, at: null },
        ],
        adoption: [],
      },
    });
    const load = vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(snapshot);
    loadStatusSignal.value = 'error';
    loadErrorSignal.value = 'Snapshot unavailable';
    routeSignal.value = parseHashRoute('#/protocol');
    const view = render(<ProtocolPage />);
    expect(view.getAllByText('Snapshot unavailable').length).toBeGreaterThan(0);
    fireEvent.click(view.getAllByRole('button', { name: 'Try again' })[0]!);
    await waitFor(() => expect(view.getByText('review-protocol')).toBeTruthy());
    expect(load).toHaveBeenCalledOnce();
    const history = within(view.getByRole('table', { name: 'Protocol versions' }));
    expect(history.getByText('review-author')).toBeTruthy();
    expect(history.getByText('active')).toBeTruthy();
    expect(history.getByText('superseded')).toBeTruthy();
    expect(view.getByRole('button', { name: 'Copy the full revision digest' })).toBeTruthy();
    fireEvent.click(view.getByText('Rules and markers (1)'));
    expect(view.getByText('Reply to the request')).toBeTruthy();
  });

  it('reports reload failures and success and hides the action in read-only mode', async () => {
    const action = vi.spyOn(busApi, 'executeAction')
      .mockRejectedValueOnce(new Error('No current protocol'))
      .mockResolvedValueOnce({});
    snapshotSignal.value = operatorSnapshot();
    loadStatusSignal.value = 'ready';
    routeSignal.value = parseHashRoute('#/protocol');
    const view = render(<ProtocolPage />);
    expect(view.getByText('No active protocol')).toBeTruthy();
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Reload' })); });
    expect(toastsSignal.value.at(-1)).toMatchObject({ tone: 'error', text: 'Could not reload the protocol: No current protocol' });
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Reload' })); });
    expect(action.mock.calls).toEqual([['protocol_reload', {}], ['protocol_reload', {}]]);
    expect(toastsSignal.value.at(-1)).toMatchObject({ text: 'Protocol reloaded.' });
    act(() => { snapshotSignal.value = operatorSnapshot({ mode: 'readonly' }); });
    expect(view.queryByRole('button', { name: 'Reload' })).toBeNull();
  });
});
