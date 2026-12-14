import { act, cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { parseHashRoute } from '../src/domain/selectors';
import type { IdentityRecord } from '../src/domain/types';
import { AgentsPage } from '../src/pages/AgentsPage';
import { EnrollmentPage } from '../src/pages/EnrollmentPage';
import { ProtocolPage } from '../src/pages/ProtocolPage';
import { RecordsPage } from '../src/pages/RecordsPage';
import { directorySignal } from '../src/state/namespaceDirectory';
import { loadErrorSignal, loadStatusSignal, routeSignal, snapshotSignal } from '../src/state/store';
import { ConsoleShell } from '../src/templates/ConsoleShell';
import { operatorSnapshot } from './fixtures/operator-snapshot';

beforeEach(() => {
  loadStatusSignal.value = 'error';
  loadErrorSignal.value = 'No snapshot received';
});

afterEach(() => {
  cleanup();
  directorySignal.value = null;
  snapshotSignal.value = null;
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it('retries the roster, sorts equal expiry times by name, and leaves modified links to the browser', async () => {
  const session: IdentityRecord = {
    address: 'zulu', alias: 'zulu', host: 'unknown', agentName: null, actorKind: 'agent', operator: null,
    repository: null, active: false, leaseUntil: null, presence: null, viewingRoom: null,
    collisionPolicy: null, sessionFingerprint: null, metadata: {},
  };
  routeSignal.value = parseHashRoute('#/agents?kind=agent');
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot({
    identities: [session, { ...session, address: 'alpha', alias: 'alpha', host: 'cli' }],
  }));
  const view = render(<AgentsPage />);
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  const table = await view.findByRole('table', { name: 'Inactive sessions' });
  const links = within(table).getAllByRole('link');
  expect(links.map((link) => link.getAttribute('href'))).toEqual(['#/direct/alpha', '#/direct/zulu']);
  fireEvent.click(view.getByRole('button', { name: 'Everyone' }));
  expect(routeSignal.value.params['kind']).toBeUndefined();
  const link = view.getByRole('link', { name: 'Message alpha' });
  // Block jsdom navigation only after the page has handled the modified click.
  const browser = vi.fn((event: MouseEvent): void => { event.preventDefault(); });
  document.addEventListener('click', browser, { once: true });
  fireEvent.click(link, { metaKey: true });
  expect(browser).toHaveBeenCalledOnce();
  expect(routeSignal.value.tab).toBe('agents');
});

it('restores records from the retry action without a prior queue', async () => {
  routeSignal.value = parseHashRoute('#/records');
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot());
  const view = render(<RecordsPage />);
  expect(view.getByText('No snapshot received')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('No queued records')).toBeTruthy();
});

it('retries the versions section and renders a protocol without a revision', async () => {
  routeSignal.value = parseHashRoute('#/protocol');
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot({
    protocol: {
      head: { id: 'review', title: 'Review', revision: '', sequence: 1, activatedAt: null, source: 'local', markers: [], rules: [] },
      versions: [], adoption: [],
    },
  }));
  const view = render(<ProtocolPage />);
  const versions = view.getByRole('heading', { name: 'Versions' }).closest('section');
  if (!versions) throw new Error('Versions section missing');
  fireEvent.click(within(versions).getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('No published protocol versions')).toBeTruthy();
  expect(view.getByText('none')).toBeTruthy();
  expect(view.queryByRole('button', { name: 'Copy the full revision digest' })).toBeNull();
});

it('prefills an open room on retry and drops it when the target changes to an archived room', async () => {
  routeSignal.value = parseHashRoute('#/enrollment?room=review');
  const room = {
    name: 'review', owner: 'host', isPrivate: true, purpose: null, state: 'open', archivedAt: null,
    refs: [], membersKnown: false, members: [], viewers: [],
  } as const;
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(operatorSnapshot({
    rooms: [room, { ...room, name: 'legacy', state: 'archived' }],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [{
      id: 'request', requester: 'analyst', host: null, fingerprint: 'blue field',
      adapters: [], requestedAt: null, expiresAt: null,
    }] },
  }));
  const view = render(<EnrollmentPage />);
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByLabelText('Room (optional)')).toHaveProperty('value', 'review');
  expect(view.queryByText('Expires')).toBeNull();
  expect(view.queryByText('Requested')).toBeNull();
  act(() => { routeSignal.value = parseHashRoute('#/enrollment?room=legacy'); });
  expect(view.getByLabelText('Room (optional)')).toHaveProperty('value', '');
});

it('passes configured profile IDs to the join form even when the snapshot is unavailable', () => {
  routeSignal.value = parseHashRoute('#/enrollment?join=1');
  const view = render(<EnrollmentPage />);
  act(() => {
    directorySignal.value = { defaultId: 'existing', namespaces: [{
      id: 'existing', namespace: 'demo', busMode: 'nats', connected: false, identity: null, mentions: [],
    }] };
  });
  const input = (label: string, value: string): void => { fireEvent.input(view.getByLabelText(label), { target: { value } }); };
  input('Invitation JSON', JSON.stringify({
    version: 'agent-bus/invite/v1', server: 'tls://broker.example.test:4222', namespace: 'demo', room: 'build',
  }));
  fireEvent.click(view.getByRole('checkbox'));
  input('Personal broker login', 'editor');
  input('Verified peer IDs', 'builder');
  input('New profile', 'existing');
  expect(view.queryByText(/invite join/)).toBeNull();
  input('New profile', 'fresh');
  expect(view.getByText('agent-bus --profile fresh --as-operator room join build')).toBeTruthy();
});

it('shows a scrim only for open drawers and removes both media listeners on unmount', () => {
  class Query extends EventTarget {
    matches = false;
    change(matches: boolean): void {
      this.matches = matches;
      act(() => { this.dispatchEvent(new Event('change')); });
    }
  }
  const side = new Query();
  const details = new Query();
  const removeSide = vi.spyOn(side, 'removeEventListener');
  const removeDetails = vi.spyOn(details, 'removeEventListener');
  vi.stubGlobal('matchMedia', (query: string): Query => query === '(max-width: 899px)' ? side : details);
  const props = { topBar: null, sidebar: 'rooms', main: 'content', details: 'messages', onScrim: vi.fn() };
  const view = render(<ConsoleShell {...props} sideOpen detailsOpen />);
  const scrim = view.container.querySelector<HTMLElement>('.ck-scrim');
  if (!scrim) throw new Error('Drawer scrim missing');
  expect(scrim.hidden).toBe(true);
  details.change(true);
  expect(scrim.hidden).toBe(false);
  fireEvent.click(scrim);
  expect(props.onScrim).toHaveBeenCalledOnce();
  view.rerender(<ConsoleShell {...props} sideOpen detailsOpen={false} />);
  expect(scrim.hidden).toBe(true);
  side.change(true);
  expect(scrim.hidden).toBe(false);
  view.rerender(<ConsoleShell {...props} sideOpen={false} detailsOpen={false} />);
  expect(scrim.hidden).toBe(true);
  view.unmount();
  expect(removeSide).toHaveBeenCalledOnce();
  expect(removeDetails).toHaveBeenCalledOnce();
});
