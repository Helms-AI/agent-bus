import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { busApi } from '../src/api/client';
import { parseHashRoute } from '../src/domain/selectors';
import type { EnvelopeRecord, IdentityRecord, RoomRecord } from '../src/domain/types';
import { ConversationPage } from '../src/pages/ConversationPage';
import { DetailsContext } from '../src/pages/DetailsContext';
import {
  detailsOpenSignal, draftsSignal, loadErrorSignal, loadStatusSignal, messageJumpSignal,
  replyTargetIdSignal, routeSignal, sentenceLimitSignal, snapshotSignal,
} from '../src/state/store';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';

const sender: IdentityRecord = {
  address: 'editor', alias: 'build-editor', agentName: 'build-bot', actorKind: 'agent', operator: null,
  host: 'cli', repository: null, active: false, leaseUntil: null, presence: 'viewing', viewingRoom: 'build',
  collisionPolicy: null, sessionFingerprint: null, metadata: {},
};
const room: RoomRecord = {
  name: 'build', purpose: 'Track build health', owner: 'reviewer', state: 'open', archivedAt: null,
  isPrivate: true, membersKnown: false, members: [], refs: [],
  viewers: [{ address: sender.address, alias: sender.alias, actorKind: 'agent', operator: null, presence: 'viewing', since: fixtureTime }],
};
const post: EnvelopeRecord = {
  id: 'check', seq: 1, ts: fixtureTime, from: sender.address, fromAlias: sender.alias,
  to: room.name, room: room.name, thread: 'smoke', marker: 'QUESTION', subject: 'Build check', body: 'Can we start?',
  responders: ['reviewer'], needs: 'answer', replyTo: null, refs: [], ttl: null, expiresAt: null, via: [], protocol: null,
  fields: {}, handled: false, held: false, timedOut: false, actorKind: 'agent', operator: null, signatureState: 'verified',
};
const direct: EnvelopeRecord = { ...post, id: 'private', room: null, to: 'reviewer', marker: 'PROGRESS', needs: 'none', responders: [] };

function open(hash: string): void {
  act(() => { routeSignal.value = parseHashRoute(hash); });
}

beforeEach(() => {
  snapshotSignal.value = operatorSnapshot({ rooms: [room], identities: [sender], envelopes: [post] });
  sentenceLimitSignal.value = 4;
  loadStatusSignal.value = 'ready';
  open('#/room/build');
});

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  sentenceLimitSignal.value = null;
  loadErrorSignal.value = null;
  loadStatusSignal.value = 'loading';
  messageJumpSignal.value = null;
  replyTargetIdSignal.value = null;
  detailsOpenSignal.value = false;
  draftsSignal.value = {};
  routeSignal.value = parseHashRoute('#/inbox');
  window.history.replaceState(null, '', '#/inbox');
  vi.restoreAllMocks();
});

it('shows presence, opens room details, and follows the latest post back to its sender', () => {
  const view = render(<><ConversationPage /><DetailsContext /></>);
  fireEvent.click(view.getByRole('button', { name: '1 viewer' }));
  expect(routeSignal.value.selection).toEqual({ kind: 'room', name: room.name });
  expect(detailsOpenSignal.value).toBe(true);
  fireEvent.click(view.getByRole('button', { name: 'View message' }));
  expect(routeSignal.value.selection).toEqual({ kind: 'env', id: post.id });
  open('#/agents?sel=peer%3Aeditor');
  fireEvent.click(view.getByRole('button', { name: '#build' }));
  expect(routeSignal.value.trace).toEqual({ kind: 'room', name: room.name });
});

it('changes order and toggles the waiting filter without losing the sender, then drills into the thread', () => {
  open('#/room/build?from=editor');
  const view = render(<ConversationPage />);
  const click = (name: string | RegExp): void => { fireEvent.click(view.getByRole('button', { name })); };
  click('Threads');
  expect(routeSignal.value.params).toMatchObject({ order: 'threads', from: 'editor' });
  click('Timeline');
  expect(routeSignal.value.params['order']).toBeUndefined();
  click('Waiting 1');
  expect(routeSignal.value.params).toMatchObject({ filter: 'needs', from: 'editor' });
  click('Waiting 1');
  expect(routeSignal.value.params['filter']).toBeUndefined();
  click(/^From build-bot/);
  expect(routeSignal.value.params['from']).toBeUndefined();
  click('View thread');
  expect(routeSignal.value.params['thread']).toBe(post.thread);
  expect(view.queryByRole('button', { name: 'Threads' })).toBeNull();
  click(/Thread · Build check/);
  expect(routeSignal.value.params['thread']).toBeUndefined();
  expect(view.getByRole('button', { name: 'Threads' })).toBeTruthy();
});

it('clears only the empty filter and preserves the underlying conversation', () => {
  open('#/room/build?from=unknown&thread=missing');
  const view = render(<ConversationPage />);
  expect(view.getByRole('button', { name: 'From unknown' })).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Show all senders' }));
  expect(view.getByRole('button', { name: 'Thread · missing' })).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Show the whole conversation' }));
  expect(view.getByText(post.body)).toBeTruthy();
  open('#/room/build?filter=needs');
  act(() => { snapshotSignal.value = operatorSnapshot({ envelopes: [{ ...post, needs: 'none', marker: 'PROGRESS' }] }); });
  fireEvent.click(view.getByRole('button', { name: 'Show all envelopes' }));
  expect(view.getByText(post.body)).toBeTruthy();
  expect(routeSignal.value.trace).toEqual({ kind: 'room', name: room.name });
});

it('recovers an initial snapshot failure and distinguishes passive visibility from empty queues', async () => {
  snapshotSignal.value = null;
  loadStatusSignal.value = 'error';
  loadErrorSignal.value = 'Initial read failed';
  const passive = operatorSnapshot({ mode: 'readonly', actingOperator: null });
  vi.spyOn(busApi, 'getSnapshot').mockResolvedValue(passive);
  const view = render(<ConversationPage />);
  fireEvent.click(view.getByRole('button', { name: 'Try again' }));
  expect(await view.findByText('Room traffic is not visible')).toBeTruthy();
  open('#/inbox');
  expect(view.getByText('No mailbox on this console')).toBeTruthy();
  act(() => { snapshotSignal.value = { ...passive, wiretapConfigured: true }; });
  open('#/requests');
  expect(view.getByText('No open requests')).toBeTruthy();
  open('#/timeouts');
  expect(view.getByText('No timeouts')).toBeTruthy();
  act(() => { messageJumpSignal.value = 'expired'; });
  expect(routeSignal.value.selection).toEqual({ kind: 'env', id: 'expired' });
});

it('selects a direct envelope, acknowledges it, and restores a new-message composer after canceling a reply', async () => {
  snapshotSignal.value = operatorSnapshot({ identities: [sender], envelopes: [direct] });
  open('#/direct/editor');
  const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
  const view = render(<ConversationPage />);
  expect(view.getByText('agent, lease expired')).toBeTruthy();
  fireEvent.click(view.getByRole('button', { name: 'Details' }));
  expect(routeSignal.value.selection).toEqual({ kind: 'env', id: direct.id });
  await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Ack' })); });
  expect(action).toHaveBeenCalledWith('ack', { id: direct.id });
  fireEvent.click(view.getByRole('button', { name: 'Reply' }));
  expect(replyTargetIdSignal.value).toBe(direct.id);
  fireEvent.click(view.getByRole('button', { name: 'Cancel reply' }));
  expect(replyTargetIdSignal.value).toBeNull();
  expect(view.getByPlaceholderText('Send to build-editor')).toBeTruthy();
  open('#/direct/build-bot');
  expect(view.getByText('agent, lease expired')).toBeTruthy();
  open('#/direct/unknown');
  expect(view.getByPlaceholderText('Send to unknown')).toBeTruthy();
});

it.each([post, direct])('returns to the right audience when replying to $id from another tab', async (env) => {
  snapshotSignal.value = operatorSnapshot({ envelopes: [env] });
  open('#/records?sel=env%3A' + env.id);
  const action = vi.spyOn(busApi, 'executeAction').mockResolvedValue({});
  const view = render(<DetailsContext />);
  if (!env.room) {
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Ack' })); });
    expect(action).toHaveBeenCalledWith('ack', { id: env.id });
  } else {
    expect(view.queryByRole('button', { name: 'Ack' })).toBeNull();
  }
  fireEvent.click(view.getByRole('button', { name: env.room ? 'Answer' : 'Reply' }));
  expect(routeSignal.value.trace).toEqual(env.room ? { kind: 'room', name: env.room } : { kind: 'inbox' });
  expect(replyTargetIdSignal.value).toBe(env.id);
});

it('preserves both drafts when attaching to an existing reply and reuses its submission on retry', async () => {
  const send = vi.spyOn(busApi, 'executeAction')
    .mockRejectedValueOnce(new Error('No receipt')).mockResolvedValue({});
  const view = render(<ConversationPage />);
  const body = (): HTMLElement => view.getByPlaceholderText(/^Send to #build/);
  const click = (name: string): void => { fireEvent.click(view.getByRole('button', { name })); };
  click('Answer');
  fireEvent.input(body(), { target: { value: 'Ready for review.' } });
  click('Cancel reply');
  fireEvent.input(body(), { target: { value: 'Separate room update.' } });
  fireEvent.change(view.getByLabelText('Marker'), { target: { value: 'ANSWER' } });
  fireEvent.change(view.getByLabelText('Attach to question'), { target: { value: post.id } });
  expect(body()).toHaveProperty('value', 'Ready for review.');
  await act(async () => { click('Send'); });
  expect(send).toHaveBeenCalledWith('reply', expect.objectContaining({
    id: post.id, body: 'Ready for review.', marker: 'ANSWER', submissionId: expect.stringMatching(/^[a-f0-9]{32}$/),
  }));
  expect(replyTargetIdSignal.value).toBe(post.id);
  expect(body()).toHaveProperty('value', 'Ready for review.');
  fireEvent.click(await view.findByRole('button', { name: 'Send' }));
  await view.findByDisplayValue('Separate room update.');
  expect(send).toHaveBeenCalledTimes(2);
  expect(send.mock.calls[1]).toEqual(send.mock.calls[0]);
  expect(replyTargetIdSignal.value).toBeNull();
  expect(body()).toHaveProperty('value', 'Separate room update.');
});
