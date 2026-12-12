import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { act, cleanup, fireEvent, render, waitFor, within } from '@testing-library/preact';
import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { resolveAction } from '../server/actions';
import { ATTENTION_REF, readAttention } from '../server/attention';
import { buildBusChildEnv, CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BusBridgeFacade } from '../server/facade';
import { App } from '../src/App';
import { busApi } from '../src/api/client';
import { insertionName, mentionMembers, mentionTokens, previewMentions, type MentionMember } from '../src/domain/mentions';
import { canOperatorAck, filterEnvelopesByScope, indexAnswers, parseHashRoute, waitsForAnswer } from '../src/domain/selectors';
import type { EnvelopeRecord, UiSnapshot } from '../src/domain/types';
import { Envelope } from '../src/molecules/Envelope';
import { Composer, EMPTY_DRAFT, type ComposerDraftValue, type ComposerSubmitPayload } from '../src/organisms/Composer';
import { ConversationPage } from '../src/pages/ConversationPage';
import { directorySignal, namespaceRows } from '../src/state/namespaceDirectory';
import { MentionReadStore, mentionReads } from '../src/state/mentionReads';
import { draftsSignal, loadStatusSignal, replyTargetIdSignal, roomPresence, routeSignal, sideOpenSignal, snapshotSignal } from '../src/state/store';

const operator = { handle: 'ryan', name: 'Ryan' };
const room = 'checks';
const me = 'ryan-cli';
const agent = 'protocol-cli';
const body = '@protocol-cli verify the checkpoints and reply here. @ryan FYI.';
const ref = ATTENTION_REF + 'mention=protocol-cli&mention=ryan-cli&responder=protocol-cli';
const question = {
  id: 'question', from: 'sender', to: room, room, thread: 'checkpoints', body, marker: 'QUESTION',
  needs: 'answer', signature_verified: true, mentioned: true, refs: [ref],
};
const direct = { ...question, id: 'direct', to: me, refs: [], body: 'Private reply' };

function bridge(wiretap = '', readonly = false): BusBridgeFacade {
  const config = loadConfig({
    AGENT_BUS_UI_MODE: readonly ? 'readonly' : 'operator',
    AGENT_BUS_OPERATOR_HANDLE: operator.handle,
    AGENT_BUS_UI_WIRETAP: wiretap,
    AGENT_BUS_UI_TRUST_PROXY: '1', AGENT_BUS_UI_OPERATOR_HEADER: 'actor',
  });
  const source = new CliBusSource(config);
  vi.spyOn(source, 'callTool').mockImplementation(async (name) => {
    switch (name) {
      case 'status': return { identity: { address: me } };
      case 'room_list': return [{ name: room }];
      case 'room_members': return [me, agent, 'ops', 'watching', 'unnamed', 'missing'];
      case 'identity_list': return [
        { address: me, actor_kind: 'operator', operator },
        { address: agent, alias: agent, operator, lease_active: true },
        { address: 'ops-cli', alias: 'ops', principal: 'ops', legacy: true, lease_active: false },
        { address: 'watching', presence: 'viewing' },
        { address: 'unnamed', needs_name: true },
        { address: 'outsider' },
      ];
      case 'inbox': return [
        question, question, direct, { ...direct, id: 'other', to: 'ryan-agent' },
        { ...question, id: 'quiet', held: true }, { ...question, id: 'read', handled: true },
        { ...question, id: 'unsigned', signature_verified: false },
      ];
      case 'requests': return { pending: [{ id: 'open', awaiting: [agent] }] };
      default: return [];
    }
  });
  return new BusBridgeFacade(config, source);
}

async function snapshot(): Promise<UiSnapshot> {
  const facade = bridge();
  await facade.refreshAll();
  return facade.getSnapshot();
}

afterEach(() => {
  cleanup();
  snapshotSignal.value = null;
  directorySignal.value = null;
  sideOpenSignal.value = false;
  routeSignal.value = parseHashRoute('#/inbox');
  loadStatusSignal.value = 'loading';
  draftsSignal.value = {};
  window.localStorage.clear();
  vi.restoreAllMocks();
});

describe('namespace navigation', () => {
  it.each(['readonly', 'operator'] as const)('places one switcher immediately above Rooms in %s mode', async (mode) => {
    const facade = bridge('', mode === 'readonly');
    await facade.refreshAll();
    const snap = facade.getSnapshot();
    snapshotSignal.value = snap;
    loadStatusSignal.value = 'ready';
    sideOpenSignal.value = true;
    vi.spyOn(busApi, 'connectStream').mockReturnValue(() => {});
    vi.spyOn(busApi, 'getNamespaces').mockResolvedValue({ defaultId: 'default', namespaces: namespaceRows(null, snap) });
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);

    const view = render(<App />);
    const sidebar = within(view.getByRole('navigation', { name: 'Rooms and bus views' }));
    const trigger = view.getByRole('button', { name: /Switch namespace/ });
    expect(trigger.closest('header')).toBeNull();
    const rooms = sidebar.getByRole('region', { name: 'Rooms' });
    const slot = rooms.previousElementSibling;
    expect(slot?.contains(trigger)).toBe(true);
    if (mode === 'operator') {
      expect(slot?.previousElementSibling).toBe(sidebar.getByRole('region', { name: 'Mailbox' }));
    } else {
      expect(sidebar.queryByRole('region', { name: 'Mailbox' })).toBeNull();
    }

    fireEvent.click(trigger);
    const dialog = view.getByRole('dialog', { name: 'Namespace switcher' });
    // A closed drawer must never hide a modal while the rest of the app is inert.
    expect(dialog.closest('nav')).toBeNull();
    const current = within(dialog).getByRole('button', { current: true });
    expect(document.activeElement).toBe(current);
    fireEvent.keyDown(current, { key: 'Escape' });
    expect(view.queryByRole('dialog')).toBeNull();
    expect(sideOpenSignal.value).toBe(true);
    expect(document.activeElement).toBe(trigger);
  });
});

describe('room attention', () => {
  it('uses the linked human session for reads and writes only for a matching, non-proxy operator', async () => {
    const env = {
      AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_ACTOR_KIND: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: operator.handle, AGENT_BUS_SESSION_ID: 'linked-session',
    };
    const cfg = loadConfig(env);
    const source = new CliBusSource(cfg);
    vi.spyOn(source, 'callTool').mockResolvedValue([]);
    const writes = vi.spyOn(source, 'runCli').mockResolvedValue({});
    const facade = new BusBridgeFacade(cfg, source);
    await facade.executeAction('send', { to: room, room, body }, operator);
    const read = buildBusChildEnv(cfg, env);
    const write = buildBusChildEnv(cfg, env, writes.mock.calls[0]?.[1]?.envExtra);
    expect(read['AGENT_BUS_SESSION_ID']).toBe('linked-session');
    expect(write['AGENT_BUS_SESSION_ID']).toBe('linked-session');
    expect(write['AGENT_BUS_HOST']).toBe('operator');
    const proxy = loadConfig({ ...env, AGENT_BUS_UI_TRUST_PROXY: '1', AGENT_BUS_UI_OPERATOR_HEADER: 'actor' });
    expect(buildBusChildEnv(proxy, env)['AGENT_BUS_SESSION_ID']).toBe('ui-operator-ryan');
    expect(buildBusChildEnv(proxy, env, { AGENT_BUS_OPERATOR_HANDLE: 'ada' })['AGENT_BUS_SESSION_ID']).toBe('ui-operator-ada');
    expect(buildBusChildEnv(cfg, { ...env, AGENT_BUS_ACTOR_KIND: 'agent' })['AGENT_BUS_SESSION_ID']).toBe('ui-operator-ryan');
    expect(buildBusChildEnv(cfg, { ...env, AGENT_BUS_OPERATOR_HANDLE: 'ada' })['AGENT_BUS_SESSION_ID']).toBe('ui-operator-ryan');
    expect(buildBusChildEnv(loadConfig({}), env)['AGENT_BUS_SESSION_ID']).toBeUndefined();
  });

  it('joins verified members, recognizes legacy and shared mailboxes and excludes viewers and unnamed sessions', async () => {
    const snap = await snapshot();
    const roomRecord = snap.rooms[0]!;
    expect(roomPresence(snap, room)).toEqual({ clear_viewing: true, presence: 'active' });
    expect(roomPresence(snap, 'another')).toEqual({ presence: 'viewing', viewing_room: 'another' });
    const roster = mentionMembers(roomRecord, snap.identities, null);
    expect(roster.map((id) => id.address)).toEqual([me, agent, 'ops']);
    expect(roster[2]?.active).toBe(false);
    expect(previewMentions('@ryan', roster).members.map((m) => m.address)).toEqual([me]);
    const sessions = [
      ...snap.identities,
      { ...snap.identities[1]!, address: 'additional', mailbox: agent, alias: 'testing' },
    ];
    const joined = mentionMembers(roomRecord, sessions, me);
    expect(joined).toHaveLength(2);
    expect(previewMentions('@testing', joined).members[0]?.address).toBe(agent);
    expect(previewMentions('@ryan', joined).problem).toBeTruthy();
    const collision = [...joined, { address: 'other', label: 'ops', kind: 'agent', active: true, names: ['ops', 'other'] } satisfies MentionMember];
    expect(previewMentions('@ops', collision).problem).toContain('several');
    expect(insertionName(collision[2]!, collision)).toBe('other');
    expect(previewMentions('@other', collision).members[0]?.label).toBe('other');
    expect(previewMentions('@everyone', joined).problem).toBeTruthy();
  });

  it('finds standalone names in prose and ignores quotes, escapes, email, and code', () => {
    const text = [
      'Hello, @review. a@work.org \\@escaped "@literal" ‘@quoted’',
      '> @example', '    @indented', '\t@indented', '```', '@fenced', '```', '~~~', '@also', '~~~',
      '`@inline` (@ops) and @ryan…',
    ].join('\n');
    expect(mentionTokens(text).map((m) => text.slice(m.start, m.end))).toEqual(['@review', '@ops', '@ryan']);
  });

  it('reads one canonical reference and enforces the responder subset and bound', () => {
    expect(readAttention([ref], 'sender', 'answer')).toEqual({ mentions: [agent, me], responders: [agent] });
    expect(readAttention([ref, ref], 'sender', 'answer')).toBeNull();
    expect(readAttention([ref], 'sender', 'none')).toBeNull();
    const plain = ATTENTION_REF + 'mention=protocol-cli';
    expect(readAttention([plain], 'sender', 'none')?.responders).toEqual([]);
    expect(readAttention([plain], 'sender', 'answer')).toBeNull();
    expect(readAttention([plain], 'sender', 'ack')).toBeNull();
    expect(readAttention([ref + '&responder=wrong'], 'sender', 'answer')).toBeNull();
    const tooMany = Array.from({ length: 13 }, (_, index) => 'mention=m' + (10 + index));
    expect(readAttention([ATTENTION_REF + tooMany.join('&')], 'sender', 'none')).toBeNull();
    expect(() => resolveAction('send', 'operator', { to: room, room, body, responders: ['--all'] }, operator)).toThrow();
    const send = resolveAction('send', 'operator', { to: room, room, body, responders: [agent] }, operator);
    expect(send.args).toEqual(expect.arrayContaining(['--responder', agent, '--body=' + body]));
    const reply = resolveAction('reply', 'operator', { id: question.id, body: '    @example', responders: [me] }, operator);
    expect(reply.args).toEqual(expect.arrayContaining(['--responder', me, '--body=    @example']));
    const followUp = { id: question.id, body: 'Any changes?', marker: 'QUESTION', needs: 'answer' };
    expect(resolveAction('reply', 'operator', followUp, operator).args).toEqual(expect.arrayContaining(['--needs', 'answer']));
    expect(() => resolveAction('reply', 'operator', { ...followUp, marker: 'ANSWER' }, operator)).toThrow();
    expect(() => resolveAction('reply', 'operator', { ...followUp, needs: 'invalid' }, operator)).toThrow();
  });

  it('retains every named responder until a verified answer matches the room, id, thread and exact mailbox', async () => {
    const snap = await snapshot();
    const post: EnvelopeRecord = { ...snap.envelopes.find((e) => e.id === question.id)!, handled: true, responders: [agent, me] };
    const answer: EnvelopeRecord = { ...post, id: 'answer', marker: 'ANSWER', from: agent, needs: 'none', replyTo: post.id };
    const invalid = [
      { ...answer, from: 'bystander' }, { ...answer, marker: 'PROGRESS' }, { ...answer, replyTo: 'other' },
      { ...answer, thread: 'other' }, { ...answer, to: post.from }, { ...answer, signatureState: 'signed' as const },
    ];
    expect(indexAnswers([post, ...invalid]).size).toBe(0);
    const partial = indexAnswers([post, answer, { ...answer }]);
    expect(partial.get(post.id)).toEqual({
      count: 1, latestId: 'answer', awaiting: [me], answerIds: ['answer'],
    });
    const local = { ...answer, submitted: true, signatureState: 'signed' as const };
    expect(indexAnswers([post, local, answer]).get(post.id)).toEqual(partial.get(post.id));
    expect(waitsForAnswer(post, new Set(), partial)).toBe(true);
    const corrected = indexAnswers([post, answer, { ...answer, id: 'correction', body: 'Revised result.' }]);
    expect(corrected.get(post.id)?.answerIds).toEqual(['answer', 'correction']);
    expect(corrected.get(post.id)?.awaiting).toEqual([me]);
    const complete = indexAnswers([post, answer, { ...answer, id: 'second', from: me }]);
    expect(waitsForAnswer(post, new Set(), complete)).toBe(false);
    expect(waitsForAnswer({ ...post, timedOut: true }, new Set([post.id]), partial)).toBe(false);
  });

  it('isolates read markers for the same namespace, mailbox and message on different profiles', async () => {
    const base = await snapshot();
    const east = { ...base, status: { ...base.status, namespace: 'shared', connectionId: 'east' } };
    const west = { ...base, status: { ...base.status, namespace: 'shared', connectionId: 'west' } };
    const rows = [east, west].map((snap) => namespaceRows(null, snap)[0]!);
    const directory = { defaultId: 'east', namespaces: rows };
    expect(rows.map((r) => r.mentions.map((m) => m.id))).toEqual([['question'], ['question']]);
    mentionReads.read(east, question.id);
    expect(namespaceRows(directory, west).map((row) => row.mentions.length)).toEqual([0, 1]);
    expect(new MentionReadStore().unread(east)).toHaveLength(0);
    expect(new MentionReadStore().unread(west)).toHaveLength(1);
    expect(namespaceRows(directory, { ...east, mode: 'readonly' }).flatMap((r) => r.mentions)).toEqual([]);
  });

  it('keeps a read question until this operator answers, even when a peer has replied', async () => {
    const base = await snapshot();
    const env = base.envelopes.find((entry) => entry.id === question.id)!;
    const post: EnvelopeRecord = { ...env, id: 'targeted', responders: [agent, me] };
    const peer: EnvelopeRecord = { ...post, id: 'peer', replyTo: post.id, marker: 'ANSWER', from: agent, mentioned: false };
    const east = { ...base, status: { ...base.status, connectionId: 'east' }, envelopes: [post, peer] };
    const west = { ...east, status: { ...east.status, connectionId: 'west' } };
    const rows = [east, west].map((snap) => namespaceRows(null, snap)[0]!);
    const directory = { defaultId: 'east', namespaces: rows };
    mentionReads.read(east, post.id);
    expect(mentionReads.unread(east)).toHaveLength(0);
    expect(namespaceRows(directory, west).map((row) => row.mentions[0]?.waiting)).toEqual([true, true]);
    const answered = { ...east, envelopes: [post, peer, { ...peer, id: 'mine', from: me }] };
    expect(namespaceRows(directory, answered).map((row) => row.mentions.length)).toEqual([0, 1]);
    const resolved = { ...directory, namespaces: [{ ...rows[0]!, mentions: rows[0]!.mentions.map(m => ({ ...m, waiting: false })) }] };
    expect(namespaceRows(resolved, west).find((row) => row.id === 'east')?.mentions).toEqual([]);
  });

  it('deduplicates unread across reload and never treats viewing as an acknowledgement', async () => {
    const snap = await snapshot();
    const reads = new MentionReadStore();
    expect(snap.openRequestIds).toEqual(['open']);
    expect(reads.unread(snap).map((env) => env.id)).toEqual([question.id]);
    expect(reads.unread({ ...snap, mode: 'readonly' })).toEqual([]);
    expect(reads.unread({ ...snap, status: { ...snap.status, identity: 'ryan-agent' } })).toEqual([]);
    reads.read(snap, question.id);
    expect(new MentionReadStore().unread(await snapshot())).toEqual([]);
    expect(snap.envelopes.find((e) => e.id === question.id)?.handled).toBe(false);
    const visible = filterEnvelopesByScope(snap.envelopes, { kind: 'room', name: room }, [], []);
    expect(visible.some((e) => e.id === direct.id)).toBe(false);
    expect(snap.envelopes.map((e) => e.id)).not.toContain('other');
    expect(canOperatorAck({ ...direct, to: 'ryan-agent', handled: false }, operator, me)).toBe(false);
    const privateMessage = snap.envelopes.find((e) => e.id === direct.id)!;
    const directAnswer: EnvelopeRecord = { ...privateMessage, room: null, id: 'reply', marker: 'ANSWER', needs: 'none',
      replyTo: direct.id, from: me, to: direct.from };
    expect(indexAnswers([privateMessage, directAnswer]).get(direct.id)?.count).toBe(1);
  });

  it('keeps direct posts out of the observer and proxy sessions, including live stream and replay', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'mentions-'));
    const path = join(dir, 'feed.ndjson');
    const facade = bridge(path);
    try {
      const lines = [direct, question, question].map((env, i) => JSON.stringify({
        seq: i + 1, kind: 'post', signature_verified: i === 1,
        envelope: { ...env, id: 'wire' + i, session_auth: { sig: 'signed' } },
      }));
      writeFileSync(path, lines.join('\n') + '\n');
      const observer = bridge(path, true);
      await observer.refreshAll();
      const passive = observer.getSnapshot();
      expect(passive.status.identity).toBeNull();
      expect(passive.envelopes.every((e) => e.to === room && !e.mentioned)).toBe(true);
      expect(passive.envelopes.find((e) => e.id === 'wire1')?.signatureState).toBe('verified');
      expect(passive.envelopes.find((e) => e.id === 'wire2')?.signatureState).toBe('signed');
      await facade.start();
      const other = { handle: 'other', name: 'Other' };
      const frames: string[] = [];
      const sink = { write(frame: string): boolean { frames.push(frame); return true; } };
      const stop = facade.subscribeEvents(sink, 0, other);
      await facade.getArchivedRooms();
      stop();
      facade.subscribeEvents(sink, 1, other)();
      expect(frames).toHaveLength(3);
      for (const frame of frames) {
        expect(frame).toContain('"actingOperator":{"handle":"other"');
        expect(frame).not.toContain(direct.body);
        expect(frame).not.toContain('"mentioned":true');
      }
      const ownerFrames: string[] = [];
      const ownerSink = { write(frame: string): boolean { ownerFrames.push(frame); return true; } };
      const close = facade.subscribeEvents(ownerSink, 0, operator);
      await facade.getArchivedRooms();
      close();
      facade.subscribeEvents(ownerSink, 1, operator)();
      expect(ownerFrames).toHaveLength(3);
      for (const frame of ownerFrames) {
        expect(frame).toContain(direct.body);
        expect(frame).toContain('"mentioned":true');
      }
      expect(facade.getSnapshot(other).status.identity).toBeNull();
      expect(facade.getSnapshot().envelopes.some((e) => e.id === 'wire0')).toBe(false);
      expect(facade.getSnapshot().envelopes.some((e) => e.id === direct.id)).toBe(true);
    } finally {
      await facade.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });
});

interface ComposerTestProps {
  readonly members: readonly MentionMember[];
  readonly send: (payload: ComposerSubmitPayload) => void;
}

function TestComposer({ members, send }: ComposerTestProps): JSX.Element {
  const [draft, setDraft] = useState<ComposerDraftValue>(EMPTY_DRAFT);
  return (
    <Composer scopeKey={room} placeholder="Room" defaultTo={room} room={room} markers={['QUESTION']}
      draft={draft} replyingTo={null} sentenceLimit={25} sentenceLimitFromConfig={false} members={members}
      onDraftChange={setDraft} onClearReply={() => {}} onSubmit={async (payload) => {
        send(payload);
        return { ok: true, error: null };
      }} />
  );
}

describe('mention controls', () => {
  it('moves a typed answer to its selected question without copying it to a different profile', async () => {
    const snap = await snapshot();
    const envelope = snap.envelopes.find((env) => env.id === question.id)!;
    const current: UiSnapshot = {
      ...snap, status: { ...snap.status, connectionId: 'east', namespace: 'shared' },
      envelopes: [{ ...envelope, awaiting: [me], responders: [me] }],
    };
    snapshotSignal.value = current;
    routeSignal.value = parseHashRoute('#/namespace/east/room/checks');
    loadStatusSignal.value = 'ready';
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
    const view = render(<ConversationPage />);
    const text = (): HTMLElement => view.getByRole('textbox', { name: 'Envelope body' });
    fireEvent.change(view.getByLabelText('Marker'), { target: { value: 'ANSWER' } });
    fireEvent.input(text(), { target: { value: 'East answer' } });
    fireEvent.change(view.getByLabelText('Attach to question'), { target: { value: question.id } });
    expect(text()).toHaveProperty('value', 'East answer');
    expect(replyTargetIdSignal.value).toBe(question.id);
    act(() => { snapshotSignal.value = { ...current, status: { ...current.status, connectionId: 'west' } }; });
    expect(text()).toHaveProperty('value', '');
    act(() => { snapshotSignal.value = current; });
    expect(text()).toHaveProperty('value', 'East answer');
    fireEvent.click(view.getByRole('button', { name: 'Cancel reply' }));
    expect(text()).toHaveProperty('value', '');
  });

  it('keeps a retry with its draft and a private reply with its original parent across switches', async () => {
    const snap = await snapshot();
    loadStatusSignal.value = 'ready';
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
    const send = vi.spyOn(busApi, 'executeAction').mockRejectedValue(new Error('no confirmation'));
    const choose = (id: string): void => {
      snapshotSignal.value = { ...snap, status: { ...snap.status, connectionId: id, namespace: 'team' } };
      routeSignal.value = parseHashRoute('#/namespace/' + id + '/room/checks');
      replyTargetIdSignal.value = null;
    };
    choose('east');
    const view = render(<ConversationPage />);
    const text = (): HTMLElement => view.getByRole('textbox', { name: 'Envelope body' });
    const submit = async (): Promise<void> => {
      await act(async () => { fireEvent.keyDown(text(), { key: 'Enter', ctrlKey: true }); });
    };
    fireEvent.input(text(), { target: { value: 'Same words' } });
    await submit();
    act(() => { replyTargetIdSignal.value = 'direct'; });
    expect(text()).toHaveProperty('value', '');
    fireEvent.input(text(), { target: { value: 'Private answer' } });
    act(() => choose('west'));
    expect(text()).toHaveProperty('value', '');
    fireEvent.input(text(), { target: { value: 'Same words' } });
    await submit();
    act(() => choose('east'));
    expect(text()).toHaveProperty('value', 'Same words');
    await submit();
    const ids = send.mock.calls.map(([, payload]) => payload?.['submissionId']);
    expect(ids).toHaveLength(3);
    expect(ids[0]).toBe(ids[2]);
    expect(ids[0]).not.toBe(ids[1]);
    act(() => { replyTargetIdSignal.value = 'direct'; });
    expect(text()).toHaveProperty('value', 'Private answer');
    act(() => { replyTargetIdSignal.value = null; });
  });

  it('reuses a submission ID only when retrying the same unconfirmed message', async () => {
    snapshotSignal.value = await snapshot();
    routeSignal.value = parseHashRoute('#/room/checks');
    loadStatusSignal.value = 'ready';
    vi.spyOn(busApi, 'getConfigExplain').mockResolvedValue([]);
    const send = vi.spyOn(busApi, 'executeAction')
      .mockRejectedValueOnce(new Error('lost confirmation'))
      .mockResolvedValueOnce({})
      .mockRejectedValueOnce(new Error('lost confirmation'))
      .mockResolvedValue({});
    const view = render(<ConversationPage />);
    const text = view.getByRole('textbox', { name: 'Envelope body' });
    const submit = async (): Promise<void> => {
      await act(async () => { fireEvent.keyDown(text, { key: 'Enter', ctrlKey: true }); });
    };
    const message = '@protocol-cli check';
    await act(async () => { fireEvent.input(text, { target: { value: message } }); });
    await submit();
    expect(send.mock.calls[0]?.[0]).toBe('send');
    await view.findByText(/lost confirmation/);
    expect(send).toHaveBeenCalledTimes(1);
    expect(text).toHaveProperty('value', message);
    await submit();
    expect(send).toHaveBeenCalledTimes(2);
    await waitFor(() => expect(text).toHaveProperty('value', ''));
    await act(async () => { fireEvent.input(text, { target: { value: message } }); });
    await submit();
    await view.findByText(/lost confirmation/);
    await act(async () => { fireEvent.input(text, { target: { value: message + ' again' } }); });
    await submit();
    await waitFor(() => expect(text).toHaveProperty('value', ''));
    const ids = send.mock.calls.map(([, payload]) => payload?.['submissionId']);
    expect(ids).toHaveLength(4);
    expect(ids[0]).toMatch(/^[a-f0-9]{32}$/);
    expect(ids[0]).toBe(ids[1]);
    expect(new Set(ids).size).toBe(3);
    const action = resolveAction('send', 'operator', { to: room, room, body, submissionId: ids[0] }, operator);
    expect(action.args).toEqual(expect.arrayContaining(['--submission-id', ids[0]]));
  });

  it('selects by keyboard, separates attention and reply targets, and highlights only bound names', async () => {
    const snap = await snapshot();
    const members = mentionMembers(snap.rooms[0]!, snap.identities, null);
    const send = vi.fn();
    const view = render(<TestComposer members={members} send={send} />);
    const text = view.getByRole('textbox', { name: 'Envelope body' });
    fireEvent.input(text, { target: { value: '@' } });
    expect(view.getByRole('listbox').children).toHaveLength(3);
    fireEvent.keyDown(text, { key: 'ArrowDown' });
    expect(text.getAttribute('aria-activedescendant')).toBe('mention-1');
    fireEvent.keyDown(text, { key: 'Enter' });
    expect(text).toHaveProperty('value', '@protocol-cli ');
    fireEvent.input(text, { target: { value: '@protocol-cli @ry' } });
    fireEvent.keyDown(text, { key: 'Escape' });
    expect(view.queryByRole('listbox')).toBeNull();
    fireEvent.input(text, { target: { value: body } });
    fireEvent.click(view.getByRole('checkbox', { name: '@protocol-cli' }));
    expect(view.getByRole('status').textContent).toContain('Expected replies @protocol-cli');
    await act(async () => { fireEvent.keyDown(text, { key: 'Enter', ctrlKey: true }); });
    expect(send).toHaveBeenCalledWith(expect.objectContaining({ body, to: room, needs: 'answer', responders: [agent] }));
    const post = snap.envelopes.find((e) => e.id === question.id)!;
    const read = render(<Envelope envelope={{ ...post, body: body + ' `@ryan` @someone' }} identities={snap.identities}
      displayName="Lead" expectedHere={false} waiting canReply selected={false} onSelect={() => {}} />);
    expect([...read.container.querySelectorAll('mark')].map((m) => m.textContent)).toEqual(['@protocol-cli', '@ryan']);
    expect(read.getByRole('button', { name: 'Reply' })).toBeTruthy();
    expect(read.queryByText('1 ref')).toBeNull();
  });
});
