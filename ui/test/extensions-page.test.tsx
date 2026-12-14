import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { parseHashRoute } from '../src/domain/selectors';
import type { ExtensionRecord } from '../src/domain/types';
import { ExtensionsPage } from '../src/pages/ExtensionsPage';
import { loadErrorSignal, loadStatusSignal, routeSignal, snapshotSignal } from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

function extension(name: string, overrides: Partial<ExtensionRecord> = {}): ExtensionRecord {
  return {
    name, type: 'sink', runtime: 'node', driver: null, mode: 'supervised', state: 'ready',
    supervised: true, installed: true, enabled: true, version: '1.0.0', releaseTag: null,
    repository: null, supervisorId: 'primary', rooms: [], markers: [],
    restartsTotal: 0, consecutiveFailures: 0, nextRetryAt: null, lastError: null,
    checkpoint: 17, lag: 0, dlqCount: 0, ...overrides,
  };
}

const ready = extension('event-log');
const paused = extension('muted', { state: 'paused', runtime: null, lag: null });
const failing = extension('bridge', { state: 'failing', lag: 5, dlqCount: 3 });

function card(root: Element, name: string): HTMLElement {
  const article = Array.from(root.querySelectorAll('article')).find(item => within(item).queryByRole('heading', { name }));
  if (!article) throw new Error('Extension card not found');
  return article;
}

beforeEach(() => {
  routeSignal.value = parseHashRoute('#/extensions');
  loadStatusSignal.value = 'ready';
  snapshotSignal.value = operatorSnapshot({
    extensions: [ready, paused, failing],
    supervisors: [
      { supervisorId: 'primary', version: '2.14.0', runtimes: ['node', 'process'], activeLeases: ['event-log'], updatedAt: fixtureTime },
      { supervisorId: 'spare', version: '', runtimes: [], activeLeases: [], updatedAt: null },
    ],
  });
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  snapshotSignal.value = null;
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
});

describe('Console extension inventory', () => {
  it('filters by state, reports checkpoints and dead letters, and exposes supervisor leases', () => {
    const view = render(<ExtensionsPage />);
    expect(view.getByText('3 configured · 1 ready')).toBeTruthy();
    expect(within(card(view.container, 'bridge')).getByText('3')).toBeTruthy();
    expect(within(card(view.container, 'bridge')).getByText('5')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Paused or stopped 1' }));
    expect(view.queryByRole('heading', { name: 'event-log' })).toBeNull();
    expect(view.getByRole('heading', { name: 'muted' })).toBeTruthy();
    expect(routeSignal.value.params['state']).toBe('paused');
    fireEvent.click(view.getByRole('button', { name: 'All states' }));
    expect(view.getAllByRole('article')).toHaveLength(3);

    const disclosure = view.getByText('Supervisors (2)').closest('details');
    if (!disclosure) throw new Error('Supervisor disclosure not found');
    disclosure.open = true;
    const supervisors = within(view.getByRole('table', { name: 'Supervisors' }));
    expect(supervisors.getByText('node, process')).toBeTruthy();
    expect(supervisors.getByText('event-log')).toBeTruthy();
    expect(supervisors.getByText('spare')).toBeTruthy();
  });

  it('requires confirmation for restart and refreshes only the selected extension detail', async () => {
    const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
    const detail = vi.spyOn(busApi, 'getExtensionDetail').mockResolvedValue({ name: ready.name, health: {}, dlq: [] });
    const view = render(<ExtensionsPage />);
    fireEvent.click(view.getByRole('button', { name: 'Details for event-log' }));
    expect(routeSignal.value.selection).toEqual({ kind: 'extension', name: ready.name });
    expect(view.getByRole('button', { name: 'Details for event-log' }).getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(within(card(view.container, 'event-log')).getByRole('button', { name: 'Restart' }));
    expect(action).not.toHaveBeenCalled();
    const confirm = within(view.getByRole('group', { name: 'Restart event-log?' }));
    fireEvent.click(confirm.getByRole('button', { name: 'Restart' }));
    await waitFor(() => expect(detail).toHaveBeenCalledWith(ready.name));
    expect(action).toHaveBeenCalledWith('extension_restart', { name: ready.name });

    detail.mockClear();
    fireEvent.click(within(card(view.container, 'muted')).getByRole('button', { name: 'Resume' }));
    await waitFor(() => expect(action).toHaveBeenCalledWith('extension_resume', { name: 'muted' }));
    expect(detail).not.toHaveBeenCalled();
  });

  it('lets a viewer open details without showing mutation controls', () => {
    snapshotSignal.value = operatorSnapshot({ mode: 'readonly', actingOperator: null, extensions: [ready, paused] });
    const view = render(<ExtensionsPage />);
    expect(view.queryByRole('button', { name: 'Resume' })).toBeNull();
    expect(view.queryByRole('button', { name: 'Restart' })).toBeNull();
    expect(view.queryByRole('button', { name: 'Pause' })).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Details for muted' }));
    expect(routeSignal.value.selection).toEqual({ kind: 'extension', name: 'muted' });
    act(() => {
      snapshotSignal.value = operatorSnapshot({ mode: 'readonly', actingOperator: null });
    });
    expect(view.getByText('No extensions configured')).toBeTruthy();
  });
});
