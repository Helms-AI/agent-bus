import { act, cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { parseHashRoute } from '../src/domain/selectors';
import type { ExtensionRecord } from '../src/domain/types';
import { DetailsContext } from '../src/pages/DetailsContext';
import { ExtensionsPage } from '../src/pages/ExtensionsPage';
import {
  extensionDetailSignal, loadStatusSignal, resetExtensionLogs, routeSignal, snapshotSignal,
} from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

const extension: ExtensionRecord = {
  name: 'review-feed', type: 'sink', runtime: 'node', driver: null, mode: 'supervised', state: 'ready',
  supervised: true, installed: true, enabled: true, version: '1.0.0', releaseTag: null,
  repository: null, supervisorId: 'primary', rooms: [], markers: [],
  restartsTotal: 0, consecutiveFailures: 0, nextRetryAt: null, lastError: null,
  checkpoint: 17, lag: 0, dlqCount: 0,
};
const detail = { name: extension.name, health: {}, dlq: [] };

function open(hash: string): void {
  act(() => { routeSignal.value = parseHashRoute(hash); });
}

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  extensionDetailSignal.value = { name: null, status: 'loading', data: null, error: null };
  resetExtensionLogs();
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
  vi.restoreAllMocks();
});

it('recovers a failed inventory and pauses the chosen extension without opening details', async () => {
  const inventory = vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot({ extensions: [extension] }));
  const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
  open('#/extensions');
  loadStatusSignal.value = 'error';
  const view = render(<ExtensionsPage />);
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  const pause = await view.findByRole('button', { name: 'Pause' });
  expect(inventory).toHaveBeenCalledTimes(1);
  await act(async () => { fireEvent.click(pause); });
  expect(action).toHaveBeenCalledWith('extension_pause', { name: extension.name });
  expect(routeSignal.value.selection).toBeNull();
});

it('retries an extension detail failure and loads stderr only when Logs opens', async () => {
  snapshotSignal.value = operatorSnapshot({ extensions: [extension] });
  open('#/extensions?sel=extension%3Areview-feed');
  const read = vi.spyOn(busApi, 'getExtensionDetail')
    .mockRejectedValueOnce(new Error('Worker unavailable')).mockResolvedValue(detail);
  const logs = vi.spyOn(busApi, 'getExtensionLogs').mockResolvedValue({
    name: extension.name, supervisorId: 'primary', fsmState: 'ready', source: 'stderr', lines: ['queue drained'],
  });
  const view = render(<DetailsContext />);
  expect(await view.findByText('Worker unavailable')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('No faults or dead letters.')).toBeTruthy();
  expect(read).toHaveBeenCalledTimes(2);
  expect(logs).not.toHaveBeenCalled();
  const disclosure = view.getByText('Logs').closest('details');
  if (!disclosure) throw new Error('Missing logs disclosure');
  disclosure.open = true;
  fireEvent(disclosure, new Event('toggle'));
  expect(await view.findByText('queue drained')).toBeTruthy();
  expect(logs).toHaveBeenCalledWith(extension.name);
  act(() => { snapshotSignal.value = operatorSnapshot(); });
  expect(view.getByText('This extension is no longer configured.')).toBeTruthy();
  expect(view.queryByText('queue drained')).toBeNull();
});

it.each([
  ['ready', 'Pause', false],
  ['paused', 'Resume', false],
  ['ready', 'Restart', true],
  ['quarantined', 'Unquarantine', true],
] as const)('routes %s worker action %s through the selected detail and reloads it', async (state, label, confirm) => {
  snapshotSignal.value = operatorSnapshot({ extensions: [{ ...extension, state, lastError: 'Delivery timed out' }] });
  open('#/extensions?sel=extension%3Areview-feed');
  const read = vi.spyOn(busApi, 'getExtensionDetail').mockResolvedValue(detail);
  const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
  const view = render(<DetailsContext />);
  expect(await view.findByText('No faults or dead letters.')).toBeTruthy();
  const button = view.getByRole('button', { name: label });
  if (confirm) {
    fireEvent.click(button);
    expect(action).not.toHaveBeenCalled();
    const group = view.getByRole('group', { name: label + ' review-feed?' });
    await act(async () => { fireEvent.click(within(group).getByRole('button', { name: label })); });
  } else {
    await act(async () => { fireEvent.click(button); });
  }
  expect(action).toHaveBeenCalledWith('extension_' + label.toLowerCase(), { name: extension.name });
  expect(read).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenLastCalledWith(extension.name);
});

it('distinguishes request, timeout, enrollment and stale record details', () => {
  snapshotSignal.value = operatorSnapshot({
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [
      { id: 'join', requester: 'new-member', host: null, fingerprint: 'green lake', adapters: ['nats'],
        requestedAt: fixtureTime, expiresAt: null },
    ] },
    records: [{
      id: 'unclaimed', marker: 'PROGRESS', subject: 'Review task', from: null, targetIssue: null, targetFrom: null,
      state: 'pending', claimedBy: null, leaseUntil: null, updatedAt: fixtureTime, refs: [], attempts: 0, lastError: null,
    }],
  });
  open('#/requests');
  const view = render(<DetailsContext />);
  expect(view.getByRole('heading', { name: 'Open requests' })).toBeTruthy();
  open('#/timeouts');
  expect(view.getByRole('heading', { name: 'Timeouts' })).toBeTruthy();
  open('#/enrollment?sel=enroll%3Ajoin');
  expect(view.getByRole('heading', { name: 'new-member' })).toBeTruthy();
  expect(view.getByRole('button', { name: 'Copy the approve command' })).toBeTruthy();
  open('#/records?sel=record%3Aunclaimed');
  expect(view.getByText('Review task')).toBeTruthy();
  open('#/records?sel=record%3Agone');
  expect(view.getByText('This record is no longer in the snapshot.')).toBeTruthy();
});
