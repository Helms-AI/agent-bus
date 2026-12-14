import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { resolveActors } from '../src/domain/selectors';
import type { AdapterState, BusRecordItem, EnvelopeRecord, IdentityRecord, RoomRecord } from '../src/domain/types';
import { SeenBadge } from '../src/molecules/SeenBadge';
import { EnvelopeDetail } from '../src/organisms/EnvelopeDetail';
import { IdentityDetail } from '../src/organisms/IdentityDetail';
import { KillSwitchBanner } from '../src/organisms/KillSwitchBanner';
import { RecordDetail } from '../src/organisms/RecordDetail';
import { RoomDetail } from '../src/organisms/RoomDetail';
import { fixtureTime } from './fixtures/operator-snapshot';

const operator = { handle: 'reviewer', name: 'Reviewer' };
const author: IdentityRecord = {
  address: 'editor', agentName: 'scribe', alias: 'Writer', host: 'codex', actorKind: 'agent',
  operator, repository: 'samples', active: true, leaseUntil: fixtureTime, presence: 'online', viewingRoom: 'notes',
  collisionPolicy: 'separate', sessionFingerprint: 'sample', metadata: { language: 'English' },
};
const reviewer: IdentityRecord = {
  ...author, address: 'editor-owner', mailbox: 'owner', agentName: null, alias: 'Review', actorKind: 'operator',
};
const message: EnvelopeRecord = {
  id: 'note', seq: 1, ts: fixtureTime, from: author.address, fromAlias: '', actorKind: 'agent', operator,
  signatureState: 'none', to: 'owner', room: null, thread: null, marker: 'INFO', subject: '', body: '',
  needs: 'ack', replyTo: null, refs: [], ttl: null, expiresAt: null, via: [], protocol: null,
  fields: {}, handled: false, held: false, timedOut: false,
};

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it('resolves members and viewers independently and keeps archived room data read only', () => {
  const room: RoomRecord = {
    name: 'notes', owner: 'editor', purpose: null, isPrivate: false, state: 'open', archivedAt: null,
    refs: [], membersKnown: true, members: [
      { address: 'editor', actorKind: 'agent', status: 'member', at: null },
      { address: 'newcomer', actorKind: 'agent', status: 'invited', at: null },
    ],
    viewers: [
      { address: 'editor-owner', alias: 'Stale', actorKind: 'operator', operator: null, presence: 'online', since: null },
      { address: 'guest', alias: '', actorKind: 'agent', operator: null, presence: 'online', since: fixtureTime },
    ],
  };
  const props = { identities: [author, reviewer], envelopes: [{ ...message, room: room.name, to: 'room:notes' }],
    onInvite: vi.fn().mockResolvedValue(true), onArchive: vi.fn() };
  const ui = render(<RoomDetail {...props} mode="operator" room={room} />);
  expect(ui.getByText('Members · 1')).toBeTruthy();
  expect(ui.getByText('Invited · 1')).toBeTruthy();
  expect(ui.getByText('newcomer')).toBeTruthy();
  expect(ui.getByText('Viewing now · 2')).toBeTruthy();
  expect(ui.getByText('guest')).toBeTruthy();
  expect(ui.queryByText('Stale')).toBeNull();
  expect(ui.getByText('Latest')).toBeTruthy();
  expect(ui.queryByText('View message')).toBeNull();
  const input = ui.getByLabelText('Invite an identity');
  fireEvent.submit(input.closest('form')!);
  fireEvent.input(input, { target: { value: 'guest' } });
  ui.rerender(<RoomDetail {...props} mode="operator" room={room} inviteBusy />);
  fireEvent.submit(input.closest('form')!);
  expect(props.onInvite).not.toHaveBeenCalled();
  for (const archivedAt of [fixtureTime, null]) {
    ui.rerender(<RoomDetail {...props} mode="operator" room={{ ...room, state: 'archived', archivedAt, members: [] }} />);
    expect(ui.getByText(/Archived/).querySelector('time')?.dateTime ?? null).toBe(archivedAt);
    expect(ui.queryByText('Manage')).toBeNull();
    expect(ui.getByText('Members · 0')).toBeTruthy();
    expect(ui.getByText('Owner')).toBeTruthy();
  }
});

it('distinguishes self from a contact and hides absent lease, host and profile fields', () => {
  const onMessage = vi.fn();
  const ui = render(<IdentityDetail identity={author} displayName="Writer" isSelf onMessage={onMessage} />);
  expect(ui.getByText('You')).toBeTruthy();
  expect(ui.queryByText('Message')).toBeNull();
  expect(ui.getByText('#notes').tagName).not.toBe('BUTTON');
  expect(ui.getByText('English')).toBeTruthy();
  expect(ui.getByLabelText('Copy session fingerprint')).toBeTruthy();
  expect(ui.container.querySelector('time')?.dateTime).toBe(fixtureTime);
  const peer: IdentityRecord = { ...author, host: '', leaseUntil: null, viewingRoom: null, operator: null,
    sessionFingerprint: null, metadata: {} };
  ui.rerender(<IdentityDetail identity={peer} displayName="Writer" onMessage={onMessage} />);
  expect(ui.getByText('active')).toBeTruthy();
  for (const field of ['Host', 'Viewing', 'Operator', 'Session key', 'Metadata']) {
    expect(ui.queryByText(field)).toBeNull();
  }
  fireEvent.click(ui.getByText('Message'));
  expect(onMessage).toHaveBeenCalledWith('editor');
  ui.rerender(<IdentityDetail identity={{ ...peer, active: false }} displayName="Writer" />);
  expect(ui.getByText('ended')).toBeTruthy();
});

it('distinguishes absent record metadata from a claimed record with prior failure and refs', () => {
  const record: BusRecordItem = {
    id: 'draft', marker: 'INFO', subject: null, from: null, targetIssue: null, targetFrom: null,
    state: 'pending', claimedBy: null, leaseUntil: null, updatedAt: null, refs: [], attempts: 0, lastError: null,
  };
  const actors = resolveActors(['editor'], [author]);
  const ui = render(<RecordDetail record={record} actors={actors} />);
  expect(ui.getByRole('heading').textContent).toBe('INFO');
  for (const field of ['From', 'Claimed by', 'Lease until', 'Updated', 'Attempts', 'Refs']) {
    expect(ui.queryByText(field)).toBeNull();
  }
  ui.rerender(<RecordDetail actors={actors} record={{ ...record, from: 'visitor', claimedBy: 'editor', state: 'claimed',
    subject: 'Prepare copy', lastError: 'Retry requested', leaseUntil: fixtureTime, updatedAt: fixtureTime,
    attempts: 2, refs: ['draft.txt'] }} />);
  expect(ui.getByRole('heading').textContent).toBe('Prepare copy');
  expect(ui.getByText('operator @reviewer')).toBeTruthy();
  expect(ui.getByText('visitor')).toBeTruthy();
  expect(ui.getByText('Retry requested')).toBeTruthy();
  expect(ui.getByText('2')).toBeTruthy();
  expect(ui.getByLabelText('Copy ref draft.txt')).toBeTruthy();
  expect(ui.container.querySelectorAll('time')).toHaveLength(2);
});

it('scopes resume to the paused adapter and gives a global pause precedence over individual entries', () => {
  const paused: AdapterState = { adapter: 'nats', paused: true, pausedViaAll: false, pausedSince: null,
    pausedBy: null, reason: null };
  const onResume = vi.fn();
  const adapters = [paused, { ...paused, adapter: 'local' }];
  const ui = render(<KillSwitchBanner pausedAdapters={adapters} mode="readonly" busy={false} onResume={onResume} />);
  expect(ui.getByRole('alert').textContent).toContain('1 more paused.');
  expect(ui.getByRole('alert').textContent).toContain('An operator can resume it on Health.');
  expect(ui.queryByRole('button')).toBeNull();
  ui.rerender(<KillSwitchBanner pausedAdapters={[paused]} mode="operator" busy={false} onResume={onResume} />);
  fireEvent.click(ui.getByText('Resume'));
  expect(onResume).toHaveBeenCalledWith('nats');
  const all = { ...paused, adapter: 'ALL', pausedSince: fixtureTime, pausedBy: 'reviewer', reason: 'Maintenance' };
  ui.rerender(<KillSwitchBanner pausedAdapters={[...adapters, all]} mode="operator" busy={false} onResume={onResume} />);
  const alert = ui.getByRole('alert');
  expect(alert.textContent).toContain('every adapter since');
  expect(alert.textContent).toContain('by reviewer');
  expect(alert.textContent).toContain('Reason: Maintenance.');
  expect(alert.textContent).not.toContain('more paused');
  fireEvent.click(ui.getByText('Resume'));
  expect(onResume).toHaveBeenCalledTimes(1);
  fireEvent.click(ui.getByText('Resume all'));
  expect(onResume).toHaveBeenLastCalledWith('ALL');
});

it('distinguishes inbox delivery, acknowledgment and request timeout for a direct message', () => {
  const props = { displayName: '', showDelivery: true };
  const ui = render(<EnvelopeDetail {...props} envelope={message} />);
  expect(ui.getByText('No subject')).toBeTruthy();
  expect(ui.getByText('owner')).toBeTruthy();
  expect(ui.getByText('Needs acknowledgment')).toBeTruthy();
  expect(ui.getByText('Pending')).toBeTruthy();
  expect(ui.getByTitle('editor').textContent).toContain('editor');
  ui.rerender(<EnvelopeDetail {...props} envelope={{ ...message, held: true, fromAlias: 'Writer' }} />);
  expect(ui.getByText('Held for quiet hours')).toBeTruthy();
  expect(ui.getByTitle('editor').textContent).toContain('Writer');
  ui.rerender(<EnvelopeDetail {...props} envelope={{ ...message, handled: true, timedOut: true }} />);
  expect(ui.getByText('Acknowledged')).toBeTruthy();
  expect(ui.getByText('Timed out')).toBeTruthy();
  expect(ui.queryByText('Needs acknowledgment')).toBeNull();
});

it('separates addressed responders from mentions and resolves the parent of a non-question reply', () => {
  const onSelectMessage = vi.fn();
  const question: EnvelopeRecord = { ...message, id: 'follow-up', replyTo: message.id, marker: 'QUESTION',
    body: '@operator @reviewer @scribe @Writer @other', needs: 'answer', mentions: ['owner', 'editor'],
    responders: ['owner'], thread: 'discussion' };
  const props = { envelope: question, envelopes: [{ ...message, thread: question.thread }, question], identities: [author, reviewer],
    displayName: 'Writer', waiting: true, canReply: true, onReply: vi.fn(), onShowThread: vi.fn(),
    activeThreadFilter: 'discussion' };
  const ui = render(<EnvelopeDetail {...props} self="owner" />);
  expect(ui.getByText('Answer')).toBeTruthy();
  expect(ui.queryByText('Show thread')).toBeNull();
  expect(ui.queryByText('View message')).toBeNull();
  expect(ui.getByText('Replies requested from')).toBeTruthy();
  expect(ui.getByText('owner, editor')).toBeTruthy();
  expect(Array.from(ui.container.querySelectorAll('mark'), node => node.textContent))
    .toEqual(['@operator', '@reviewer', '@scribe', '@Writer']);
  ui.rerender(<EnvelopeDetail {...props} self="observer" onSelectMessage={onSelectMessage} />);
  fireEvent.click(ui.getByText('Reply'));
  expect(props.onReply).toHaveBeenCalledWith(question.id);
  fireEvent.click(ui.getByText('View message'));
  expect(onSelectMessage).toHaveBeenCalledWith(message.id);
});

it('disambiguates duplicate reader names and preserves focus on pointer exit', () => {
  const onKeyDown = vi.fn();
  const identities: IdentityRecord[] = [author, reviewer, { ...author, address: 'draft', agentName: null },
    { ...author, address: 'writer', agentName: null, mailbox: 'copy' }];
  const readers = ['editor', 'editor-owner', 'draft', 'writer', 'first', 'second']
    .map(address => ({ address, at: fixtureTime }));
  const matchMedia = vi.fn().mockReturnValue({ matches: true });
  vi.stubGlobal('matchMedia', matchMedia);
  const content = (count: number) => <div onKeyDown={onKeyDown}>
    <SeenBadge readers={readers.slice(0, count)} identities={identities} />
  </div>;
  const ui = render(content(1));
  const button = ui.getByRole('button');
  const animate = vi.fn();
  Object.defineProperty(button, 'animate', { value: animate });
  ui.rerender(content(readers.length));
  expect(animate).toHaveBeenCalledOnce();
  fireEvent.mouseEnter(button);
  const tip = ui.getByRole('tooltip');
  for (const label of ['@scribe', '@reviewer', 'Writer', '@copy', 'Room member · irst', 'Room member · cond']) {
    expect(tip.textContent).toContain(label);
  }
  fireEvent.mouseLeave(button);
  expect(ui.queryByRole('tooltip')).toBeNull();
  act(() => button.focus());
  fireEvent.mouseLeave(button);
  expect(ui.getByRole('tooltip')).toBeTruthy();
  for (const key of ['Enter', ' ', 'Escape']) fireEvent.keyDown(button, { key });
  expect(onKeyDown).not.toHaveBeenCalled();
  expect(ui.queryByRole('tooltip')).toBeNull();
  fireEvent.keyDown(button, { key: 'Escape' });
  expect(onKeyDown).toHaveBeenCalledOnce();
});
