import { act, cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { BusApiClient, busApi } from '../src/api/client';
import type { AdapterState } from '../src/domain/types';
import { HealthPage } from '../src/pages/HealthPage';
import {
  configStateSignal, doctorStateSignal, loadErrorSignal, loadStatusSignal,
  sentenceLimitSignal, snapshotSignal, topologyStateSignal,
} from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  loadErrorSignal.value = null;
  doctorStateSignal.value = { status: 'ready', data: null, error: null };
  configStateSignal.value = { status: 'loading', data: [], error: null };
  topologyStateSignal.value = { status: 'ready', data: null, error: null };
  sentenceLimitSignal.value = null;
  vi.restoreAllMocks();
});

it('recovers from a missing snapshot and a failed doctor run independently', async () => {
  const initial = operatorSnapshot();
  loadStatusSignal.value = 'error';
  loadErrorSignal.value = 'Snapshot unavailable';
  const snapshot = vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot({
    status: { ...initial.status, identity: null, routes: [], endpointHost: 'bus.example.test', busMode: 'local' },
    service: { ...initial.service, healthy: true, startedAt: null, failedExtensions: [] },
    updates: { currentVersion: null, latestVersion: null, updateAvailable: false },
  }));
  const doctor = vi.spyOn(busApi, 'getDoctor').mockResolvedValue({
    ranAt: fixtureTime, ok: 1, warn: 0, fail: 0, checks: [{ id: 'mailbox', level: 'ok', detail: 'Ready', fix: null }],
  });
  const view = render(<HealthPage />);
  expect(view.getByText('Snapshot unavailable')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('healthy')).toBeTruthy();
  expect(snapshot).toHaveBeenCalledTimes(1);
  expect(view.getByText('bus.example.test')).toBeTruthy();
  expect(view.queryByText('NATS stream and buckets')).toBeNull();
  expect(view.queryByText('update available')).toBeNull();
  act(() => { doctorStateSignal.value = { status: 'error', data: null, error: 'Diagnostic unavailable' }; });
  expect(view.getByText('Diagnostic unavailable')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('All checks passing')).toBeTruthy();
  expect(doctor).toHaveBeenCalledWith(false);
  expect(snapshot).toHaveBeenCalledTimes(1);
});

it('retries config and topology separately and renders a narrow publish-only grant', async () => {
  snapshotSignal.value = operatorSnapshot();
  loadStatusSignal.value = 'ready';
  const config = vi.spyOn(busApi, 'getConfigExplain').mockRejectedValueOnce(new Error('Key lookup failed')).mockResolvedValue([]);
  const topology = vi.spyOn(busApi, 'getNatsTopology')
    .mockRejectedValueOnce(new Error('Stream unavailable'))
    .mockRejectedValueOnce(new Error('Stream still unavailable'))
    .mockResolvedValue({ stream: 'events', buckets: [], grants: [
      { subject: 'review.status', publish: true, subscribe: false, broad: false },
    ] });
  const view = render(<HealthPage />);
  const disclosure = view.getByText('Show configuration keys').closest('details');
  if (!disclosure) throw new Error('Missing configuration disclosure');
  disclosure.open = true;
  fireEvent(disclosure, new Event('toggle'));
  const failure = await view.findByText('Key lookup failed');
  const configError = failure.parentElement;
  if (!configError) throw new Error('Missing configuration error actions');
  fireEvent.click(within(configError).getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('No configuration rows')).toBeTruthy();
  expect(view.getByText('Stream still unavailable')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  const grants = await view.findByRole('table', { name: 'Subject grants' });
  expect(within(grants).getAllByRole('cell').map((cell) => cell.textContent)).toEqual(['review.status', 'yes', 'no']);
  expect(config).toHaveBeenCalledTimes(3);
  expect(topology).toHaveBeenCalledTimes(3);
});

it('requires confirmation for a global resume and a single adapter pause', async () => {
  const adapter: AdapterState = {
    adapter: 'ALL', paused: true, pausedViaAll: false, pausedBy: null, pausedSince: null, reason: null,
  };
  loadStatusSignal.value = 'ready';
  snapshotSignal.value = operatorSnapshot({ adapters: [adapter] });
  const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
  const view = render(<HealthPage />);
  fireEvent.click(view.getByRole('button', { name: 'Resume' }));
  expect(action).not.toHaveBeenCalled();
  await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Resume all' })); });
  expect(action).toHaveBeenCalledWith('adapter_resume', { adapter: 'ALL' });
  act(() => {
    snapshotSignal.value = operatorSnapshot({ adapters: [{ ...adapter, adapter: 'nats', paused: false }] });
  });
  fireEvent.click(view.getByRole('button', { name: 'Pause' }));
  const prompt = view.getByRole('group', { name: 'Pause nats?' });
  expect(action).toHaveBeenCalledTimes(1);
  await act(async () => { fireEvent.click(within(prompt).getByRole('button', { name: 'Pause' })); });
  expect(action).toHaveBeenLastCalledWith('adapter_pause', { adapter: 'nats' });
});

it('mounts session wakeup only for an operator with both a namespace and a connection', async () => {
  const wake = vi.spyOn(BusApiClient.prototype, 'wake').mockResolvedValue({
    target: 'review-worker', online: true, modes: ['off', 'notify'], mentions: 'notify', requests: 'off', state: 'ready',
  });
  const initial = operatorSnapshot();
  const scoped = { ...initial.status, namespace: 'build' };
  const connected = { ...scoped, connectionId: 'primary' };
  snapshotSignal.value = { ...initial, status: scoped };
  const view = render(<HealthPage />);
  expect(view.queryByText('Session wakeup')).toBeNull();
  expect(wake).not.toHaveBeenCalled();
  await act(async () => { snapshotSignal.value = { ...initial, status: connected }; });
  expect(await view.findByText('review-worker · Listening')).toBeTruthy();
  act(() => { snapshotSignal.value = { ...initial, status: connected, mode: 'readonly', actingOperator: null }; });
  expect(view.queryByText('Session wakeup')).toBeNull();
  expect(wake).toHaveBeenCalledTimes(1);
});
