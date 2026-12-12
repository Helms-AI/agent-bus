import { cleanup, fireEvent, render, waitFor } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { EnvelopeRecord, RoomRecord } from '../src/domain/types';
import { EnvelopeDetail } from '../src/organisms/EnvelopeDetail';
import { RoomDetail } from '../src/organisms/RoomDetail';

const question: EnvelopeRecord = {
  id: 'question-id', seq: 1, ts: '2026-12-12T16:15:00Z',
  from: 'lead-cli', fromAlias: 'Lead', actorKind: 'agent', operator: { name: 'Alex', handle: 'alex' },
  signatureState: 'signed', to: 'room:team', room: 'team', thread: 'release',
  marker: 'QUESTION', subject: 'Release plan', body: 'Which version?', needs: 'answer', replyTo: null,
  refs: ['notes.txt', 'urn:agent-bus:spi:v1?submission=example'], ttl: 60, expiresAt: '2026-12-12T16:16:00Z',
  via: ['nats'], protocol: { id: 'studio', sequence: 3, revision: 'three' }, fields: { topic: 'release' },
  handled: false, held: false, timedOut: false,
};
const reply: EnvelopeRecord = {
  ...question, id: 'reply-id', seq: 2, ts: '2026-12-12T16:15:20Z', from: 'peer-cli', fromAlias: 'Peer',
  operator: null, marker: 'ANSWER', body: 'The latest.', needs: 'none', replyTo: question.id,
  refs: ['urn:agent-bus:spi:v1?submission=next'],
};
const room: RoomRecord = {
  name: 'team', owner: 'lead-cli', purpose: 'Release discussion', isPrivate: true, state: 'open',
  archivedAt: null, refs: ['minutes.txt'], membersKnown: true,
  members: [{ address: 'lead-cli', actorKind: 'agent', status: 'member', at: null }],
  viewers: [{ address: 'viewer-cli', actorKind: 'agent', alias: 'Viewer', operator: null, presence: 'active', since: null }],
};

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe('message details', () => {
  it('labels only messages that arrived after the deadline as late', () => {
    const expired = { ...question, timedOut: true };
    const late = { ...reply, id: 'late', from: 'second', ts: '2026-12-12T16:18:00Z' };
    const view = render(<EnvelopeDetail envelope={expired} displayName="Lead" envelopes={[expired, reply, late]} />);
    expect(view.getByText('Answer from @peer-cli')).toBeTruthy();
    expect(view.getByText('Late answer from @second')).toBeTruthy();
  });

  it('shows attribution and valid answers first, keeping all actions tied to the right IDs', () => {
    const select = vi.fn();
    const send = vi.fn();
    const ack = vi.fn();
    const thread = vi.fn();
    const view = render(
      <EnvelopeDetail
        envelope={question}
        displayName="Lead"
        envelopes={[question, reply, { ...reply, id: 'wrong-room', room: 'elsewhere' }]}
        onSelectMessage={select}
        onReply={send}
        onAck={ack}
        onShowThread={thread}
        canReply
        canAck
        waiting
      />,
    );
    expect(view.getByText('Lead').closest('[title]')?.getAttribute('title')).toBe(question.from);
    expect(view.getByText('operator @alex').closest('details')).toBeNull();
    expect(view.getByText('signed')).toBeTruthy();
    expect(view.container.querySelector('time')?.dateTime).toBe(question.ts);
    expect(view.getByText('Answer from @peer-cli')).toBeTruthy();
    expect(view.getByText('More replies due')).toBeTruthy();
    expect(view.getByText('#team')).toBeTruthy();
    expect(view.queryByText('room:team')).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'Go to answer from @peer-cli to Release plan' }));
    fireEvent.click(view.getByRole('button', { name: 'Answer' }));
    fireEvent.click(view.getByRole('button', { name: 'Ack' }));
    fireEvent.click(view.getByRole('button', { name: 'Show thread' }));
    expect(select).toHaveBeenCalledWith(reply.id);
    expect(send).toHaveBeenCalledWith(question.id);
    expect(ack).toHaveBeenCalledWith(question.id);
    expect(thread).toHaveBeenCalledWith(question.thread);
  });

  it('separates human references from collapsed IDs, transport fields and raw JSON', () => {
    const view = render(<EnvelopeDetail envelope={question} displayName="Lead" />);
    const technical = view.getByText('Technical details').closest('details');
    const refs = view.getByText('References · 1').closest('details');
    expect(technical?.open).toBe(false);
    expect(refs?.open).toBe(false);
    expect(refs?.textContent).toContain('notes.txt');
    expect(refs?.textContent).not.toContain('urn:agent-bus');
    expect(view.getByLabelText('Copy envelope id').closest('details')).toBe(technical);
    expect(view.getByText('Transport refs').closest('details')).toBe(technical);
    expect(view.getByText('topic').closest('details')).toBe(technical);
    fireEvent.click(view.getByText('Technical details'));
    expect(technical?.open).toBe(true);
    expect(view.getByText('Raw JSON').closest('details')?.open).toBe(false);
    expect(view.container.querySelector('pre')?.textContent).toBe(JSON.stringify(question, null, 2));
  });

  it('links the exact parent, omits internal-only references and avoids stale links', () => {
    const select = vi.fn();
    const view = render(
      <EnvelopeDetail envelope={reply} displayName="Peer" envelopes={[question, reply]} onSelectMessage={select} />,
    );
    fireEvent.click(view.getByRole('button', { name: 'View question' }));
    expect(select).toHaveBeenCalledWith(question.id);
    expect(view.queryByText(/References ·/)).toBeNull();
    expect(view.getByLabelText('Copy parent envelope id')).toBeTruthy();
    view.rerender(
      <EnvelopeDetail envelope={reply} displayName="Peer" envelopes={[{ ...question, room: 'elsewhere' }]} onSelectMessage={select} />,
    );
    expect(view.queryByRole('button', { name: 'View question' })).toBeNull();
    expect(view.getByText('Earlier message unavailable')).toBeTruthy();
  });
});

describe('room details', () => {
  it('moves pending invitations into members only after joining and drops departures', () => {
    const guest = { address: 'guest-cli', actorKind: 'agent', status: 'invited', at: null } as const;
    const pending: RoomRecord = {
      ...room,
      members: [...room.members, guest, { ...guest, address: 'former-cli', status: 'left' }],
    };
    const view = render(<RoomDetail room={pending} identities={[]} mode="readonly" />);
    expect(view.getByText('Members · 1').closest('section')?.textContent).not.toContain('guest-cli');
    expect(view.getByText('Invited · 1').closest('section')?.textContent).toContain('guest-cli');
    expect(view.queryByText('former-cli')).toBeNull();
    view.rerender(<RoomDetail room={{ ...pending, membersKnown: false }} identities={[]} mode="readonly" />);
    expect(view.queryByText('guest-cli')).toBeNull();
    const joined: RoomRecord = { ...room, members: [...room.members, { ...guest, status: 'member' }] };
    view.rerender(<RoomDetail room={joined} identities={[]} mode="readonly" />);
    expect(view.getByText('Members · 2').closest('section')?.textContent).toContain('guest-cli');
    expect(view.queryByText(/Invited ·/)).toBeNull();
  });

  it('shows purpose, people and the latest message in this room without management controls for observers', () => {
    const select = vi.fn();
    const view = render(
      <RoomDetail
        room={room}
        identities={[]}
        envelopes={[question, reply, { ...reply, id: 'other', room: 'other' }]}
        mode="readonly"
        onSelectMessage={select}
        onArchive={vi.fn()}
      />,
    );
    expect(view.getByText('Release discussion')).toBeTruthy();
    expect(view.getByText('Private room')).toBeTruthy();
    expect(view.getByText('Owner').closest('li')?.textContent).toContain('lead-cli');
    expect(view.getByText('Viewer')).toBeTruthy();
    expect(view.getByText('Room references').closest('details')?.open).toBe(false);
    expect(view.queryByText('Manage')).toBeNull();
    fireEvent.click(view.getByRole('button', { name: 'View message' }));
    expect(select).toHaveBeenCalledWith(reply.id);
  });

  it('keeps operator invites and confirmation, distinguishes hidden membership and disables management in archives', async () => {
    const invite = vi.fn().mockResolvedValue(true);
    const archive = vi.fn();
    const props = { identities: [], onInvite: invite, onArchive: archive };
    const view = render(<RoomDetail {...props} room={room} mode="operator" />);
    const input = view.getByLabelText('Invite an identity');
    if (!(input instanceof HTMLInputElement)) throw new Error('Expected the member input');
    fireEvent.input(input, { target: { value: ' helper ' } });
    fireEvent.click(view.getByRole('button', { name: 'Invite' }));
    await waitFor(() => expect(input.value).toBe(''));
    expect(invite).toHaveBeenCalledWith('team', 'helper');
    fireEvent.click(view.getByRole('button', { name: 'Archive room' }));
    expect(archive).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Archive' }));
    expect(archive).toHaveBeenCalledWith('team');
    view.rerender(<RoomDetail {...props} room={{ ...room, membersKnown: false, state: 'archived' }} mode="operator" />);
    expect(view.getByText('Member list unavailable')).toBeTruthy();
    expect(view.queryByText('Manage')).toBeNull();
    expect(view.queryByText('Members · 0')).toBeNull();
  });
});
