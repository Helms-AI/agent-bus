import { act, cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import { parseHashRoute } from '../src/domain/selectors';
import type { BusRecordItem, EnrollAutoStatus, EnrollRequest } from '../src/domain/types';
import { APPROVE_TEMPLATE, EnrollmentPage } from '../src/pages/EnrollmentPage';
import { RecordsPage } from '../src/pages/RecordsPage';
import { loadErrorSignal, loadStatusSignal, routeSignal, snapshotSignal } from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

const claimed: BusRecordItem = {
  id: 'claimed-record', marker: 'PROGRESS', subject: 'Verify publish', from: 'caller', targetIssue: null,
  targetFrom: null, state: 'claimed', claimedBy: 'worker', leaseUntil: fixtureTime, updatedAt: fixtureTime,
  refs: [], attempts: 1, lastError: null,
};
const failed: BusRecordItem = {
  ...claimed, id: 'failed-record', subject: null, state: 'failed', claimedBy: null, leaseUntil: null,
  targetIssue: 'demo-target', lastError: 'Check delivery', attempts: 3,
};
const requester: EnrollRequest = {
  id: 'review-request', requester: 'review-agent', fingerprint: 'river wood stone cloud',
  adapters: ['local'], host: 'cli', requestedAt: fixtureTime, expiresAt: '2026-12-14T12:05:00Z',
};

function switchAuto(status: EnrollAutoStatus, pending: readonly EnrollRequest[] = []): void {
  act(() => {
    snapshotSignal.value = operatorSnapshot({ enrollment: { autoApprove: status, pending } });
  });
}

beforeEach(() => {
  loadStatusSignal.value = 'ready';
});

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
});

describe('Console records and enrollment views', () => {
  it('filters claims, retains their attribution and opens the exact selected record', () => {
    routeSignal.value = parseHashRoute('#/records?state=no-such-state');
    snapshotSignal.value = operatorSnapshot({ records: [claimed, failed] });
    const view = render(<RecordsPage />);
    const queue = within(view.getByRole('table', { name: 'Records' }));
    expect(queue.getByText('worker')).toBeTruthy();
    expect(queue.getByText('demo-target')).toBeTruthy();
    expect(view.getByText('2 records')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Claimed 1' }));
    expect(view.getByText('1 record')).toBeTruthy();
    expect(view.queryByText('demo-target')).toBeNull();
    fireEvent.click(view.getByText('Verify publish'));
    expect(routeSignal.value.selection).toEqual({ kind: 'record', id: 'claimed-record' });
    fireEvent.click(view.getByRole('button', { name: 'Failed 1' }));
    expect(view.getByText('failed-recor')).toBeTruthy();
    expect(view.queryByText('worker')).toBeNull();

    act(() => {
      snapshotSignal.value = operatorSnapshot({ records: [claimed] });
    });
    expect(view.getByText('No failed records')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'All' }));
    act(() => { snapshotSignal.value = operatorSnapshot(); });
    expect(view.getByText('No queued records')).toBeTruthy();
  });

  it('shows enrollment policy and keeps actual fingerprint words out of the approval command', () => {
    routeSignal.value = parseHashRoute('#/enrollment');
    switchAuto({ state: 'on', ruleCount: 2 }, [requester]);
    const view = render(<EnrollmentPage />);
    expect(view.getByText(/Auto-approve is on with 2 rules/)).toBeTruthy();
    expect(view.getByRole('heading', { name: requester.requester })).toBeTruthy();
    expect(view.getByText('river')).toBeTruthy();
    expect(view.getByText(APPROVE_TEMPLATE)).toBeTruthy();
    expect(view.queryByText(/^agent-bus enroll approve river/)).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Details' }));
    expect(routeSignal.value.selection).toEqual({ kind: 'enroll', id: requester.id });
    expect(view.getByRole('button', { name: 'Details' }).getAttribute('aria-pressed')).toBe('true');

    switchAuto({ state: 'env_off', ruleCount: 0 });
    expect(view.getByText(/Auto-approve is off by environment/)).toBeTruthy();
    expect(view.getByText('No pending enrollment requests')).toBeTruthy();
    switchAuto({ state: 'paused', ruleCount: 0 });
    expect(view.getByText(/Auto-approve is paused/)).toBeTruthy();
    switchAuto({ state: 'off', ruleCount: 0 });
    expect(view.getByText(/Auto-approve is off\. Each request/)).toBeTruthy();
    switchAuto({ state: 'on', ruleCount: 0 });
    expect(view.getByText(/Auto-approve is on\. Requests/)).toBeTruthy();
  });

  it('shows the verified profile form when enrollment opens in join mode', () => {
    routeSignal.value = parseHashRoute('#/enrollment?join=1');
    const view = render(<EnrollmentPage />);
    expect(view.getByText('Connect a trusted operator profile.')).toBeTruthy();
    expect(view.queryByText('No pending enrollment requests')).toBeNull();
    expect(view.queryByText(/Auto-approve/)).toBeNull();
  });
});
