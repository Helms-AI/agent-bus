import { expect, it } from 'vitest';
import * as view from '../src/domain/selectors';
import { mentionMembers } from '../src/domain/mentions';
import type { RoomViewer } from '../src/domain/types';
import { fixtureTime, operatorSnapshot } from './fixtures/operator-snapshot';
import { identity, message, room } from './fixtures/console-events';

const later = '2026-12-14T12:01:00Z';

it('distinguishes inactive, expiring and open leases from an absent directory entry', () => {
  expect(view.formatPeerFacts(null)).toBeNull();
  expect(view.formatPeerFacts(identity({ active: false }))).toBe('agent, lease expired');
  expect(view.formatPeerFacts(identity())).toBe('agent, lease active');
  const operator = { handle: 'sam', name: 'Sam' };
  expect(view.formatPeerFacts(identity({ actorKind: 'operator', operator, leaseUntil: later })))
    .toBe('operator @sam, lease active until ' + view.formatAbsoluteTime(later));
  expect(view.avatarLetters('---', 'agent', null)).toBe('??');
  expect(view.avatarHostOf('agent', 'codex-cli')).toBe('codex');
});

it('groups both directions by peer and breaks simultaneous activity ties by label', () => {
  const direct = { room: null, to: 'reviewer' };
  const events = [
    message('a', direct),
    message('b', { ...direct, from: 'reviewer', to: 'other', handled: true }),
    message('c', { ...direct, ts: later, handled: true }),
    message('d', direct),
    message('e', { ...direct, from: 'ally', fromAlias: 'Ally' }),
    message('f', { ...direct, from: 'reviewer', to: 'third' }),
    message('ignored'),
  ];
  expect(view.directPeers(events, [identity()], 'reviewer')).toEqual([
    { peer: 'builder', label: 'Builder', unread: 2, lastTs: later },
    { peer: 'ally', label: 'Ally', unread: 1, lastTs: fixtureTime },
    { peer: 'other', label: 'other', unread: 0, lastTs: fixtureTime },
    { peer: 'third', label: 'third', unread: 1, lastTs: fixtureTime },
  ]);
  expect(view.filterEnvelopesByScope(events, { kind: 'direct', peer: 'other' }, [], [])).toEqual([events[1]]);
});

it('keeps room activity independent of direct messages, with stable ordering for empty rooms', () => {
  const events = [
    message('first'), message('new', { ts: later }), message('old'),
    message('direct', { to: 'reviewer', ts: later }),
    message('also', { from: 'ally', fromAlias: 'Ally' }),
  ];
  const rooms = [room('zulu'), room('archive', { state: 'archived', archivedAt: fixtureTime }), room('alpha'), room('review')];
  expect(view.sortRoomsByActivity(rooms, events).map((r) => r.name)).toEqual(['review', 'archive', 'alpha', 'zulu']);
  expect(view.roomSenders('review', events, new Map([['builder', identity()]]))).toMatchObject([
    { address: 'ally', active: false, count: 1 }, { address: 'builder', active: true, letters: 'CX', count: 3 },
  ]);
});

it('resolves later visible parents while keeping unthreaded, orphan and self references separate', () => {
  const events = [
    message('child', { replyTo: 'parent' }), message('parent', { replyTo: 'root' }), message('root'),
    message('standalone', { thread: null }), message('orphan', { replyTo: 'missing' }),
    message('self', { replyTo: 'self' }),
  ];
  const groups = view.groupThreads(events);
  expect(groups.map((g) => g.root.id)).toEqual(['root', 'standalone', 'orphan', 'self']);
  expect(groups[0]?.parentOf.get('child')).toBe('parent');
  expect(groups[0]?.parentOf.get('parent')).toBe('root');
  const pair = view.groupThreads([message('first'), message('next')]);
  expect(pair[0]?.parentOf.get('next')).toBe('first');
});

it('keeps active viewers separate from confirmed membership and rejects ambiguous mention targets', () => {
  const viewer: RoomViewer = { address: 'viewer', actorKind: 'agent', alias: 'Observer', presence: 'viewing', since: null, operator: null };
  const second = { ...viewer, address: 'second' };
  const member = { address: 'builder', actorKind: 'agent', status: 'member', at: null } as const;
  const review = room('review', { members: [member] });
  expect(view.formatRoomPresence({ ...review, membersKnown: false, viewers: [viewer] })).toBe('1 viewer');
  expect(view.formatRoomPresence({ ...review, viewers: [viewer, second] })).toBe('1 member, 2 viewers');
  expect(view.formatRoomPresence({ ...review, viewers: [viewer, second].map((v) => ({ ...v, actorKind: 'operator' })) }))
    .toBe('1 member, 2 operators viewing');
  expect(mentionMembers(review, [identity({ alias: '' })], null)[0]?.label).toBe('builder');
  const sessions = ['sam', 'lee'].map((handle) => identity({
    mailbox: 'builder', address: handle, actorKind: 'operator', operator: { handle, name: handle },
  }));
  expect(mentionMembers(review, sessions, null)).toEqual([]);
  expect(mentionMembers(review, [...sessions, identity()], null)).toEqual([]);
});

it('excludes inherited adapter pauses and keeps timeout, failure and enrollment links in priority order', () => {
  const adapter = { adapter: 'ALL', paused: true, pausedViaAll: false, pausedSince: null, pausedBy: null, reason: null };
  const snap = operatorSnapshot({
    adapters: [adapter, { ...adapter, adapter: 'nats', pausedViaAll: true }],
    records: [{ id: 'r1', marker: 'DO', subject: null, from: null, targetIssue: null, targetFrom: null,
      state: 'failed', claimedBy: null, leaseUntil: null, updatedAt: null, refs: [], attempts: 1, lastError: 'offline' }],
    timeoutIds: ['timeout'], openRequestIds: ['timeout', 'waiting', 'ack'],
    envelopes: [message('timeout'), message('expired', { timedOut: true }), message('ack', { needs: 'ack' })],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [{
      id: 'e1', requester: 'worker', host: null, fingerprint: 'fixture', adapters: [], requestedAt: null, expiresAt: null,
    }] },
  });
  expect(view.busAttention(snap).map((row) => row.text)).toEqual([
    '1 adapter paused', '1 record failed', '1 request timed out', '1 enrollment request', '2 open requests',
  ]);
  expect(view.filterEnvelopesByScope(snap.envelopes, { kind: 'timeouts' }, [], snap.timeoutIds).map((e) => e.id))
    .toEqual(['timeout', 'expired']);
});

it('only offers controls for supported extension states and separates warnings from startup', () => {
  for (const state of ['discovered', 'hydrating', 'verifying', 'starting', 'handshaking', 'draining', 'stopped', 'unsupported'] as const) {
    expect(view.allowedExtensionActions({ state, supervised: true, enabled: true }))
      .toEqual({ canPause: false, canResume: false, canRestart: false, showUnquarantine: false });
    expect(view.extensionLight(state)).toBe(state === 'stopped' ? 'warn' : state === 'unsupported' ? 'fail' : 'busy');
  }
  for (const state of ['idle', 'running', 'failing', 'degraded'] as const) {
    expect(view.allowedExtensionActions({ state, supervised: false, enabled: true }).canRestart).toBe(false);
  }
  expect(view.extensionLight('backoff')).toBe('warn');
  expect(view.extensionLight('degraded')).toBe('warn');
  expect(view.extensionMatchesFilter({ state: 'running', dlqCount: 0 }, 'ready')).toBe(true);
  expect(view.extensionAttentionCount(null)).toBe(0);
  expect(view.recordLight('done')).toBe('ok');
  expect(view.recordLight('pending')).toBe('warn');
});
