import { act, cleanup, fireEvent, render, waitFor } from '@testing-library/preact';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { parseHashRoute } from '../src/domain/selectors';
import type { BusRecordItem, EnvelopeRecord, IdentityRecord, RoomRecord } from '../src/domain/types';
import { DetailsContext } from '../src/pages/DetailsContext';
import { replyTargetIdSignal, routeSignal, snapshotSignal } from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

const room: RoomRecord = {
  name: 'review', owner: 'reviewer', purpose: 'Verify the package', isPrivate: false, state: 'open',
  archivedAt: null, refs: [], membersKnown: true, members: [], viewers: [],
};
const peer: IdentityRecord = {
  address: 'agent-review', alias: 'review-agent', agentName: 'review-service', host: 'cli',
  actorKind: 'agent', operator: null, repository: 'review-project', active: true,
  leaseUntil: '2026-12-14T13:00:00Z', presence: 'viewing', viewingRoom: room.name,
  collisionPolicy: null, sessionFingerprint: null, metadata: {},
};
const message: EnvelopeRecord = {
  id: 'review-envelope', seq: 7, ts: fixtureTime, from: peer.address, fromAlias: peer.alias,
  to: room.name, room: room.name, thread: 'review-thread', marker: 'PROGRESS',
  subject: 'Package check', body: 'The package checks passed.', needs: 'none', replyTo: null, refs: [],
  ttl: null, expiresAt: null, via: [], protocol: null, fields: {},
  handled: false, held: false, timedOut: false, actorKind: 'agent', operator: null, signatureState: 'verified',
};
const record: BusRecordItem = {
  id: 'review-record', marker: 'PROGRESS', subject: 'Publish report', from: peer.address, targetIssue: null,
  targetFrom: null, state: 'claimed', claimedBy: peer.address, leaseUntil: peer.leaseUntil,
  updatedAt: fixtureTime, refs: ['https://example.test/report'], attempts: 2, lastError: null,
};

function show(hash: string): void {
  act(() => { routeSignal.value = parseHashRoute(hash); });
}

beforeEach(() => {
  snapshotSignal.value = operatorSnapshot({ rooms: [room], envelopes: [message], identities: [peer], records: [record] });
  routeSignal.value = parseHashRoute('#/inbox');
});

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  routeSignal.value = parseHashRoute('#/inbox');
  replyTargetIdSignal.value = null;
  window.history.replaceState(null, '', '#/inbox');
  vi.restoreAllMocks();
});

describe('Console detail selection and context', () => {
  it('returns from a selected post to its room, and disables reply once a room is archived', () => {
    show('#/room/review?sel=env%3Areview-envelope');
    const view = render(<DetailsContext />);
    expect(view.getByText('Package check')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Reply' }));
    expect(replyTargetIdSignal.value).toBe(message.id);
    fireEvent.click(view.getByRole('button', { name: /Room details/ }));
    expect(routeSignal.value.selection).toBeNull();
    expect(view.getByRole('heading', { name: '#review' })).toBeTruthy();

    act(() => {
      snapshotSignal.value = operatorSnapshot({
        rooms: [{ ...room, state: 'archived', archivedAt: fixtureTime }], envelopes: [message], identities: [peer],
      });
    });
    show('#/room/review?sel=env%3Areview-envelope');
    expect(view.queryByRole('button', { name: 'Reply' })).toBeNull();
    expect(view.getByText('Package check')).toBeTruthy();
  });

  it('resolves direct conversation aliases, opens the viewing room, and explains a stale selection', () => {
    show('#/direct/review-service');
    const view = render(<DetailsContext />);
    expect(view.getByText('review-project')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: '#review' }));
    expect(routeSignal.value.trace).toEqual({ kind: 'room', name: 'review' });

    show('#/agents?sel=peer%3Aagent-review');
    expect(view.getByRole('button', { name: 'Message' })).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Message' }));
    expect(routeSignal.value.trace).toEqual({ kind: 'direct', peer: peer.address });
    show('#/agents?sel=peer%3Agone');
    expect(view.getByText('This session is no longer in the roster.')).toBeTruthy();
    show('#/direct/gone');
    expect(view.getByText('The roster does not name this identity.')).toBeTruthy();
  });

  it('links record details to the selection and presents only applicable enrollment guidance', () => {
    show('#/records?sel=record%3Areview-record');
    const view = render(<DetailsContext />);
    expect(view.getByText('Publish report')).toBeTruthy();
    expect(view.getByRole('button', { name: 'Copy ref https://example.test/report' })).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: /Clear selection/ }));
    expect(view.getByText('Select a record to see its claim, lease and refs here.')).toBeTruthy();

    show('#/enrollment?join=1');
    expect(view.getByRole('heading', { name: 'Verify the invitation' })).toBeTruthy();
    show('#/enrollment?sel=enroll%3Agone');
    expect(view.getByText('This request is no longer pending.')).toBeTruthy();
    act(() => { snapshotSignal.value = null; });
    expect(view.getByText('Waiting for the bus.')).toBeTruthy();
  });

  it('keeps a failed room invite editable and confirms archive before mutating the room', async () => {
    const action = vi.spyOn(busApi, 'executeAction')
      .mockRejectedValueOnce(new Error('Invitation could not be delivered'))
      .mockResolvedValue({});
    show('#/room/review?sel=room%3Areview');
    const view = render(<DetailsContext />);
    const target = view.getByRole('textbox', { name: 'Invite an identity' });
    fireEvent.input(target, { target: { value: 'agent-review' } });
    const invite = view.getByRole('button', { name: 'Invite' });
    await act(async () => { fireEvent.click(invite); });
    expect(action).toHaveBeenNthCalledWith(1, 'room_invite', { room: 'review', member: 'agent-review' });
    expect(target).toHaveProperty('value', 'agent-review');

    await act(async () => { fireEvent.click(invite); });
    expect(action).toHaveBeenNthCalledWith(2, 'room_invite', { room: 'review', member: 'agent-review' });
    await waitFor(() => expect(view.getByRole('textbox', { name: 'Invite an identity' })).toHaveProperty('value', ''));

    fireEvent.click(view.getByRole('button', { name: 'Archive room' }));
    expect(view.getByText('Archive #review?')).toBeTruthy();
    expect(action).toHaveBeenCalledTimes(2);
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Archive' })); });
    expect(action).toHaveBeenNthCalledWith(3, 'room_archive', { room: 'review' });
  });

  it('opens the selected envelope in its thread and acknowledges only a direct mailbox message', async () => {
    const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
    const direct: EnvelopeRecord = { ...message, id: 'direct-envelope', room: null, to: 'reviewer', subject: 'Direct package check' };
    snapshotSignal.value = operatorSnapshot({ rooms: [room], envelopes: [message, direct], identities: [peer] });
    show('#/room/review?sel=env%3Areview-envelope');
    const view = render(<DetailsContext />);
    expect(view.queryByRole('button', { name: 'Ack' })).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Show thread' }));
    expect(routeSignal.value).toMatchObject({ trace: { kind: 'room', name: 'review' }, selection: null, params: { thread: 'review-thread' } });

    show('#/inbox?sel=env%3Adirect-envelope');
    expect(view.getByText('Direct package check')).toBeTruthy();
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Ack' })); });
    expect(action).toHaveBeenCalledExactlyOnceWith('ack', { id: 'direct-envelope' });
  });

  it('keeps stale extension selection errors local to the details panel', async () => {
    const api = vi.spyOn(busApi, 'getExtensionDetail').mockRejectedValue(new Error('Extension removed'));
    show('#/extensions?sel=extension%3Aremoved');
    const view = render(<DetailsContext />);
    expect(view.getByText('This extension is no longer configured.')).toBeTruthy();
    await waitFor(() => expect(api).toHaveBeenCalledWith('removed'));
    show('#/protocol');
    expect(view.getByText('Rules, versions and fleet adoption are on the left.')).toBeTruthy();
    expect(view.queryByText('Extension removed')).toBeNull();
  });
});
