import { act, cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { parseHashRoute } from '../src/domain/selectors';
import type { IdentityRecord, UiMode, UiSnapshot } from '../src/domain/types';
import { AgentsPage } from '../src/pages/AgentsPage';
import { loadErrorSignal, loadStatusSignal, routeSignal, snapshotSignal } from '../src/state/store';

function session(address: string, overrides: Partial<IdentityRecord> = {}): IdentityRecord {
  return {
    address, alias: address, host: 'cli', agentName: null, actorKind: 'agent', operator: null,
    repository: null, active: true, leaseUntil: null, presence: null, viewingRoom: null,
    collisionPolicy: null, sessionFingerprint: null, metadata: {}, ...overrides,
  };
}

const operator = { handle: 'alex', name: 'Alex' };
const alex = session('alex', { actorKind: 'operator', operator, host: 'operator' });

function snapshot(identities: readonly IdentityRecord[], mode: UiMode = 'readonly'): UiSnapshot {
  return {
    identities, mode, actingOperator: mode === 'operator' ? operator : null,
    ts: '2026-12-12T15:00:00Z', ready: true, connected: true, lastSyncAt: null, lastError: null,
    sourceKind: 'cli', wiretapConfigured: false, archivedRoomsCount: 0,
    status: { identity: mode === 'operator' ? 'alex' : null, version: null, busMode: 'nats', routes: ['nats'], endpointHost: null },
    adapters: [], service: { state: 'online', startedAt: null, uptime: null, healthy: true, supervisorId: null, failedExtensions: [] },
    updates: { currentVersion: null, latestVersion: null, updateAvailable: false },
    rooms: [], envelopes: [], openRequestIds: [], timeoutIds: [], records: [],
    protocol: { head: null, versions: [], adoption: [] }, extensions: [], supervisors: [],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [] }, doctor: null,
  };
}

beforeEach(() => {
  routeSignal.value = parseHashRoute('#/agents');
  loadStatusSignal.value = 'ready';
});

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  window.history.replaceState(null, '', '#/inbox');
});

describe('agent and operator roster', () => {
  it('shows live sessions first and orders expired leases by the actual timestamp, leaving unknown times last', () => {
    snapshotSignal.value = snapshot([
      session('older', { active: false, leaseUntil: '2026-12-12T16:00:00+02:00' }),
      session('unknown-time', { active: false }),
      session('reviewer', { leaseUntil: '2026-12-12T15:11:00Z' }),
      session('recent', { active: false, leaseUntil: '2026-12-12T14:55:00Z', viewingRoom: 'previous' }),
    ]);
    const view = render(<AgentsPage />);
    expect(view.getAllByRole('heading', { level: 2 }).map((h) => h.textContent)).toEqual(['Active sessions', 'Inactive sessions']);
    const expired = within(view.getByRole('table', { name: 'Inactive sessions' }));
    expect(expired.getAllByRole('button').map((b) => b.querySelector('b')?.textContent)).toEqual(['recent', 'older', 'unknown-time']);
    expect(expired.getByRole('columnheader', { name: 'Lease ended' })).toBeTruthy();
    expect(view.queryByRole('group', { name: 'Show sessions' })).toBeNull();
    expect(view.queryByRole('columnheader', { name: /Host|Viewing|Actions|Role/ })).toBeNull();
    expect(view.queryByRole('link')).toBeNull();
  });

  it('keeps room links and session selection available for observers without offering a message action', () => {
    snapshotSignal.value = snapshot([session('reviewer', { viewingRoom: 'team' }), alex]);
    const view = render(<AgentsPage />);
    expect(view.queryByRole('link', { name: /Message/ })).toBeNull();
    expect(view.getByRole('columnheader', { name: 'Role' })).toBeTruthy();
    expect(view.getByRole('columnheader', { name: 'Host' })).toBeTruthy();
    expect(view.queryByRole('columnheader', { name: 'Lease ends' })).toBeNull();
    const actor = view.getByRole('button', { name: 'reviewer' });
    actor.focus();
    fireEvent.click(actor);
    expect(document.activeElement).toBe(actor);
    expect(actor.getAttribute('aria-pressed')).toBe('true');
    expect(routeSignal.value.selection).toEqual({ kind: 'peer', address: 'reviewer' });
    fireEvent.click(view.getByRole('link', { name: '#team' }));
    expect(routeSignal.value.trace).toEqual({ kind: 'room', name: 'team' });
    expect(routeSignal.value.selection).toBeNull();
  });

  it('keeps operator messaging scoped to other agents and uses distinct labels for equal aliases', () => {
    snapshotSignal.value = snapshot([
      alex, session('alex-agent', { agentName: 'alex' }),
      session('peer-abcd', { alias: 'review' }), session('peer-efgh', { alias: 'review' }),
    ], 'operator');
    const view = render(<AgentsPage />);
    expect(view.getAllByRole('link')).toHaveLength(2);
    const message = view.getByRole('link', { name: 'Message review abcd' });
    expect(message.getAttribute('href')).toBe('#/direct/peer-abcd');
    fireEvent.click(message);
    expect(routeSignal.value.trace).toEqual({ kind: 'direct', peer: 'peer-abcd' });
    expect(routeSignal.value.selection).toBeNull();
  });

  it('filters counts by role and shows a single empty state when filters exclude all records', () => {
    routeSignal.value = parseHashRoute('#/peers?kind=operator&active=1');
    snapshotSignal.value = snapshot([session('reviewer'), { ...alex, active: false }]);
    const view = render(<AgentsPage />);
    expect(view.queryByRole('table')).toBeNull();
    expect(view.getByRole('heading', { level: 2 }).textContent).toBe('No matching sessions');
    expect(view.getByRole('button', { name: 'Active 0' }).getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(view.getByRole('button', { name: 'Inactive 1' }));
    expect(routeSignal.value.params).toEqual({ kind: 'operator', active: 'inactive' });
    expect(view.getByRole('button', { name: '@alex' })).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Everyone' }));
    fireEvent.click(view.getByRole('button', { name: 'All 2' }));
    expect(routeSignal.value.params).toEqual({});
    expect(view.getAllByRole('table')).toHaveLength(2);
  });

  it('renders loading, errors and an empty directory once for the page', () => {
    loadStatusSignal.value = 'loading';
    const view = render(<AgentsPage />);
    expect(view.getByRole('status', { name: 'Loading' })).toBeTruthy();
    act(() => {
      loadErrorSignal.value = 'Service unavailable';
      loadStatusSignal.value = 'error';
    });
    expect(view.getByRole('alert').textContent).toContain('Service unavailable');
    expect(view.getByRole('button', { name: 'Try again' })).toBeTruthy();
    act(() => {
      loadStatusSignal.value = 'ready';
      snapshotSignal.value = snapshot([]);
    });
    expect(view.getByRole('heading', { level: 2 }).textContent).toBe('No sessions yet');
    expect(view.queryByRole('table')).toBeNull();
    expect(view.queryByRole('group')).toBeNull();
  });
});
