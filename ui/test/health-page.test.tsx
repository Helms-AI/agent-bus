import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import type { AdapterState, UiSnapshot } from '../src/domain/types';
import { HealthPage } from '../src/pages/HealthPage';
import {
  applyTheme,
  configStateSignal,
  doctorStateSignal,
  loadErrorSignal,
  loadStatusSignal,
  snapshotSignal,
  themeSignal,
  topologyStateSignal,
} from '../src/state/store';

const time = '2026-12-14T12:00:00Z';

function adapter(name: string, overrides: Partial<AdapterState> = {}): AdapterState {
  return { adapter: name, paused: false, pausedViaAll: false, pausedSince: null, pausedBy: null, reason: null, ...overrides };
}

function snapshot(overrides: Partial<UiSnapshot> = {}): UiSnapshot {
  return {
    ts: time, ready: true, connected: true, lastSyncAt: time, lastError: null,
    mode: 'operator', actingOperator: { handle: 'reviewer', name: 'Reviewer' },
    sourceKind: 'mcp', wiretapConfigured: false, archivedRoomsCount: 0,
    status: { identity: 'reviewer', version: '2.14.0', busMode: 'nats', routes: ['nats'], endpointHost: null },
    adapters: [],
    service: { state: '', startedAt: time, uptime: 'one hour', healthy: false, supervisorId: 'primary',
      failedExtensions: [{ name: 'wiretap', reason: 'Retry scheduled' }] },
    updates: { currentVersion: '2.14.0', latestVersion: '2.15.0', updateAvailable: true },
    identities: [], rooms: [], envelopes: [], openRequestIds: [], timeoutIds: [], records: [],
    protocol: { head: null, versions: [], adoption: [] }, extensions: [], supervisors: [],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [] }, doctor: null,
    ...overrides,
  };
}

function tableRow(table: HTMLElement, label: string): HTMLElement {
  const row = within(table).getByText(label).closest('tr');
  if (!row) throw new Error('Adapter row missing');
  return row;
}

beforeEach(() => {
  loadStatusSignal.value = 'ready';
  snapshotSignal.value = snapshot();
});

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  loadErrorSignal.value = null;
  doctorStateSignal.value = { status: 'ready', data: null, error: null };
  configStateSignal.value = { status: 'loading', data: [], error: null };
  topologyStateSignal.value = { status: 'ready', data: null, error: null };
  applyTheme('system');
  vi.restoreAllMocks();
});

describe('Console health and operator controls', () => {
  it('shows service failures and hides successful checks until the operator expands the results', async () => {
    const doctor = vi.spyOn(busApi, 'getDoctor').mockResolvedValue({
      ranAt: time, ok: 1, warn: 1, fail: 1,
      checks: [
        { id: 'mailbox', level: 'ok', detail: 'Mailbox opened', fix: null },
        { id: 'clock', level: 'warn', detail: 'Minor clock drift', fix: null },
        { id: 'broker', level: 'fail', detail: 'Broker unavailable', fix: null },
      ],
    });
    const view = render(<HealthPage />);
    expect(view.getByText('unhealthy')).toBeTruthy();
    expect(view.getByText('Retry scheduled')).toBeTruthy();
    expect(view.getByText('update available')).toBeTruthy();
    expect(view.getByText('Doctor has not run yet')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Run doctor' }));
    await waitFor(() => expect(view.getByText('Broker unavailable')).toBeTruthy());
    expect(doctor).toHaveBeenCalledWith(false);
    expect(view.getByText('Minor clock drift')).toBeTruthy();
    expect(view.queryByText('Mailbox opened')).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Show all (3)' }));
    expect(view.getByText('Mailbox opened')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Show issues only' }));
    expect(view.queryByText('Mailbox opened')).toBeNull();
  });

  it('confirms global pauses and scopes adapter controls to the current operator', async () => {
    snapshotSignal.value = snapshot({ adapters: [
      adapter('ALL'),
      adapter('local', { paused: true, pausedSince: time, pausedBy: 'reviewer', reason: 'Maintenance' }),
      adapter('nats', { paused: true, pausedViaAll: true }),
      adapter('slack'),
    ] });
    const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
    const view = render(<HealthPage />);
    const table = view.getByRole('table', { name: 'Adapters' });
    expect(within(tableRow(table, 'local')).getByText('Maintenance')).toBeTruthy();
    expect(within(tableRow(table, 'nats')).getByText('paused by ALL')).toBeTruthy();
    expect(within(tableRow(table, 'nats')).queryByRole('button')).toBeNull();

    fireEvent.click(within(tableRow(table, 'ALL')).getByRole('button', { name: 'Pause all' }));
    const prompt = view.getByRole('group', { name: /Pause every adapter/ });
    expect(action).not.toHaveBeenCalled();
    fireEvent.click(within(prompt).getByRole('button', { name: 'Pause all' }));
    await waitFor(() => expect(action).toHaveBeenCalledWith('adapter_pause', { adapter: 'ALL' }));
    fireEvent.click(within(tableRow(table, 'local')).getByRole('button', { name: 'Resume' }));
    await waitFor(() => expect(action).toHaveBeenCalledWith('adapter_resume', { adapter: 'local' }));

    act(() => {
      snapshotSignal.value = snapshot({ mode: 'readonly', actingOperator: null, adapters: [adapter('ALL')] });
    });
    expect(within(view.getByRole('table', { name: 'Adapters' })).queryByRole('button')).toBeNull();
  });

  it('loads configuration provenance on demand and reports NATS grants with explicit permissions', async () => {
    const config = vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([
      { key: 'namespace', value: 'review', source: 'profile' },
    ]);
    const topology = vi.spyOn(busApi, 'getNatsTopology').mockResolvedValue({
      stream: 'review-stream',
      buckets: [{ name: 'members', kind: 'kv' }],
      grants: [{ subject: 'review.events', publish: false, subscribe: true, broad: true }],
    });
    const view = render(<HealthPage />);
    expect(config).not.toHaveBeenCalled();
    const disclosure = view.getByText('Show configuration keys').closest('details');
    if (!disclosure) throw new Error('Configuration disclosure is missing');
    disclosure.open = true;
    fireEvent(disclosure, new Event('toggle'));
    await waitFor(() => expect(view.getByText('review-stream')).toBeTruthy());
    expect(view.getByRole('table', { name: 'Configuration keys' }).textContent).toContain('profile');
    expect(view.getByRole('table', { name: 'KV buckets' }).textContent).toContain('members');
    const grants = within(view.getByRole('table', { name: 'Subject grants' }));
    expect(grants.getByText('broad')).toBeTruthy();
    expect(grants.getByText('no')).toBeTruthy();
    expect(grants.getByText('yes')).toBeTruthy();
    expect(config).toHaveBeenCalledTimes(1);
    expect(topology).toHaveBeenCalledTimes(1);

    fireEvent.click(view.getByRole('button', { name: 'Light' }));
    expect(themeSignal.value).toBe('light');
    expect(document.documentElement.getAttribute('data-theme')).toBe('light');
  });
});
