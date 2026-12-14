import { act, cleanup, fireEvent, render, waitFor } from '@testing-library/preact';
import { useState } from 'preact/hooks';
import { afterEach, describe, expect, it, vi } from 'vitest';

import { busApi } from '../src/api/client';
import {
  allowedExtensionActions,
  avatarHostOf,
  canOperatorAck,
  canUnquarantineInUi,
  directPeers,
  formatAbsoluteTime,
  scopeKeyOf,
  unreadPriorityCount,
  unreadRoomCount,
  roomSenders,
  buildHashRoute,
  extensionLight,
  extensionMatchesFilter,
  formatRoomPresence,
  groupThreads,
  filterEnvelopesByScope,
  indexAnswers,
  openRequestCount,
  remainingResponders,
  waitsForAnswer,
  longestSentenceWords,
  middleTruncate,
  parseHashRoute,
  priorityOf,
  sentenceLimitFromConfig,
} from '../src/domain/selectors';
import type { EnvelopeRecord, ExtensionRecord, RoomRecord } from '../src/domain/types';
import { CopyField } from '../src/molecules/CopyField';
import { DataTable, type TableColumn } from '../src/molecules/DataTable';
import { EmptyState } from '../src/molecules/EmptyState';
import { CommandPalette, type PaletteItem } from '../src/organisms/CommandPalette';
import { SenderFilter } from '../src/molecules/SenderFilter';
import { Envelope } from '../src/molecules/Envelope';
import { InlineConfirm } from '../src/molecules/InlineConfirm';
import {
  Composer,
  EMPTY_DRAFT,
  resolveComposerMarker,
  type ComposerDraftValue,
  type ComposerProps,
  type ComposerSubmitPayload,
} from '../src/organisms/Composer';
import { ExtensionDetail, type ExtensionAction, type ExtensionDetailProps } from '../src/organisms/ExtensionDetail';
import { KillSwitchBanner } from '../src/organisms/KillSwitchBanner';
import { ToastStack } from '../src/organisms/ToastStack';
import {
  busyKey,
  busyKeysSignal,
  extensionDetailSignal,
  isBusy,
  loadExtensionDetail,
  runOperatorAction,
  toastsSignal,
} from '../src/state/store';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const mkEnv = (overrides: Partial<EnvelopeRecord> & { id: string }): EnvelopeRecord => ({
  id: overrides.id,
  seq: overrides.seq ?? 1,
  ts: overrides.ts ?? '2026-12-11T01:13:00Z',
  from: overrides.from ?? 'workspace-claude',
  fromAlias: overrides.fromAlias ?? overrides.from ?? 'workspace-claude',
  actorKind: overrides.actorKind ?? 'agent',
  operator: overrides.operator ?? null,
  signatureState: overrides.signatureState ?? 'verified',
  to: overrides.to ?? overrides.room ?? 'schema-migrations',
  room: overrides.room ?? 'schema-migrations',
  thread: overrides.thread ?? 'schema-migrations',
  marker: overrides.marker ?? 'PROGRESS',
  subject: overrides.subject ?? 'Backfill',
  body: overrides.body ?? `Body for ${overrides.id}`,
  needs: overrides.needs ?? 'none',
  replyTo: overrides.replyTo ?? null,
  refs: overrides.refs ?? [],
  ttl: overrides.ttl ?? null,
  expiresAt: overrides.expiresAt ?? null,
  timedOut: overrides.timedOut ?? false,
  handled: overrides.handled ?? false,
  held: overrides.held ?? false,
  via: overrides.via ?? [],
  protocol: overrides.protocol ?? null,
  fields: overrides.fields ?? {},
});

const mkExt = (over: Partial<ExtensionRecord> = {}): ExtensionRecord => ({
  name: 'ext-a',
  type: 'sink',
  runtime: 'node',
  driver: null,
  mode: 'supervised',
  state: 'ready',
  supervised: true,
  installed: true,
  enabled: true,
  version: '1.0.0',
  releaseTag: null,
  repository: null,
  supervisorId: null,
  rooms: [],
  markers: [],
  restartsTotal: 0,
  consecutiveFailures: 0,
  nextRetryAt: null,
  lastError: null,
  checkpoint: 0,
  lag: null,
  dlqCount: 0,
  ...over,
});

describe('domain selectors', () => {
  it('classifies envelope priority', () => {
    expect(priorityOf({ marker: 'BLOCKED', needs: 'none', timedOut: false })).toBe('control');
    expect(priorityOf({ marker: 'PROGRESS', needs: 'answer', timedOut: false })).toBe('actionable');
    expect(priorityOf({ marker: 'PROGRESS', needs: 'none', timedOut: false })).toBe('info');
    expect(priorityOf({ marker: 'NOTE', needs: 'none', timedOut: true })).toBe('control');
  });

  it('preserves legacy and namespace-scoped links while ignoring incomplete selections', () => {
    const room = parseHashRoute('#/trace/room/ops%2Fnight?sel=room%3Aops%2Fnight&empty=');
    expect(room.trace).toEqual({ kind: 'room', name: 'ops/night' });
    expect(scopeKeyOf(room.trace)).toBe('room:ops/night');
    expect(buildHashRoute(room)).toBe('#/room/ops%2Fnight?sel=room%3Aops%2Fnight');
    const peer = parseHashRoute('#/namespace/dev/direct/agent%3Aworker?sel=peer%3Aagent%3Aworker');
    expect(peer.connectionId).toBe('dev');
    expect(scopeKeyOf(peer.trace)).toBe('direct:agent:worker');
    expect(buildHashRoute(peer)).toBe('#/namespace/dev/direct/agent%3Aworker?sel=peer%3Aagent%3Aworker');
    expect(parseHashRoute('#/peers?sel=enroll%3Arequest').selection).toEqual({ kind: 'enroll', id: 'request' });
    expect(parseHashRoute('#/peers').tab).toBe('agents');
    expect(parseHashRoute('#/direct').trace).toEqual({ kind: 'inbox' });
    expect(parseHashRoute('#/room/%ZZ?sel=extension%3A')).toMatchObject({
      trace: { kind: 'room', name: '%ZZ' }, selection: null,
    });
    expect(parseHashRoute('#/requests?sel=unsupported%3Arequest').selection).toBeNull();
    expect(buildHashRoute(parseHashRoute('#/timeouts?sel=record%3Arow'))).toBe('#/timeouts?sel=record%3Arow');
    expect(buildHashRoute(parseHashRoute('#/extensions?sel=extension%3Asink'))).toBe('#/extensions?sel=extension%3Asink');
  });

  it('orders direct conversations by latest activity and counts unread messages per peer', () => {
    const older = '2026-12-11T01:13:00Z';
    const newer = '2026-12-11T01:17:00Z';
    const envelopes = [
      mkEnv({ id: 'inbound', from: 'review-agent', fromAlias: 'Reviewer', to: 'self', room: '', ts: older }),
      mkEnv({ id: 'outbound', from: 'self', to: 'review-agent', room: '', handled: true, ts: newer }),
      mkEnv({ id: 'late-old', from: 'review-agent', fromAlias: 'Reviewer', to: 'self', room: '', ts: older }),
      mkEnv({ id: 'second-peer', from: 'build-agent', fromAlias: 'Builder', to: 'self', room: '', ts: newer }),
      mkEnv({ id: 'room-post', from: 'room-agent', ts: newer }),
      mkEnv({ id: 'room-question', marker: 'QUESTION', ts: newer }),
      mkEnv({ id: 'room-handled', marker: 'QUESTION', handled: true, ts: newer }),
    ];
    expect(directPeers(envelopes, [], 'self')).toEqual([
      { peer: 'build-agent', label: 'Builder', unread: 1, lastTs: newer },
      { peer: 'review-agent', label: 'Reviewer', unread: 2, lastTs: newer },
    ]);
    expect(filterEnvelopesByScope(envelopes, { kind: 'direct', peer: 'review-agent' }, [], []).map((env) => env.id))
      .toEqual(['inbound', 'outbound', 'late-old']);
    expect(unreadRoomCount(envelopes, 'schema-migrations')).toBe(2);
    expect(unreadPriorityCount(envelopes)).toBe(1);
  });

  it('only enables acknowledgement for an unread direct message in the active operator mailbox', () => {
    const operator = { handle: 'reviewer' };
    const direct = mkEnv({ id: 'request', to: 'self', room: '', needs: 'ack' });
    expect(canOperatorAck(direct, operator, 'self')).toBe(true);
    expect(canOperatorAck(direct, null, 'self')).toBe(false);
    expect(canOperatorAck(direct, operator, null)).toBe(false);
    expect(canOperatorAck(direct, operator, 'other')).toBe(false);
    expect(canOperatorAck({ ...direct, handled: true }, operator, 'self')).toBe(false);
    expect(canOperatorAck({ ...direct, room: 'operations' }, operator, 'self')).toBe(true);
    expect(canOperatorAck({ ...direct, to: 'operations', room: 'operations' }, operator, 'operations')).toBe(false);
  });

  it('distinguishes a recoverable extension pause from an integrity failure', () => {
    expect(allowedExtensionActions(mkExt({ state: 'running' }))).toMatchObject({ canPause: true, canRestart: true });
    expect(allowedExtensionActions(mkExt({ state: 'degraded', supervised: false })).canRestart).toBe(false);
    expect(allowedExtensionActions(mkExt({ state: 'ready', enabled: false })).canRestart).toBe(false);
    expect(allowedExtensionActions(mkExt({ state: 'backoff' }))).toMatchObject({ canPause: true, canRestart: false });
    expect(allowedExtensionActions(mkExt({ state: 'paused' })).canResume).toBe(true);
    expect(allowedExtensionActions(mkExt({ state: 'quarantined' })).showUnquarantine).toBe(true);
    expect(allowedExtensionActions(mkExt({ state: 'starting' }))).toEqual({
      canPause: false, canRestart: false, canResume: false, showUnquarantine: false,
    });
    expect(canUnquarantineInUi('temporary worker failure')).toBe(true);
    expect(canUnquarantineInUi(' signature check failed ')).toBe(false);
    expect(canUnquarantineInUi('   ')).toBe(false);
    expect(canUnquarantineInUi(null)).toBe(false);
  });

  it('uses local clock time and adds a date only outside the current day', () => {
    const now = new Date(2026, 11, 11, 12);
    expect(formatAbsoluteTime('2026-12-11T08:03:00', now)).toBe('08:03');
    expect(formatAbsoluteTime('2026-11-11T18:07:00', now)).toBe('Nov 11, 18:07');
    expect(formatAbsoluteTime('2025-12-11T09:08:00', now)).toBe('Dec 11, 09:08');
    expect(formatAbsoluteTime('2026-12-10T09:08:00', now)).toBe('Dec 10, 09:08');
    expect(formatAbsoluteTime('invalid', now)).toBe('');
    expect(formatAbsoluteTime(null, now)).toBe('');
  });

  it('round-trips chat routes with selection and params', () => {
    const parsed = parseHashRoute('#/room/ops-sync?sel=env%3Aabc-123&filter=needs');
    expect(parsed.tab).toBe('rooms');
    expect(parsed.trace).toEqual({ kind: 'room', name: 'ops-sync' });
    expect(parsed.selection).toEqual({ kind: 'env', id: 'abc-123' });
    expect(parsed.params).toEqual({ filter: 'needs' });
    expect(parseHashRoute(buildHashRoute(parsed))).toEqual(parsed);

    expect(parseHashRoute('#/direct/codex-1').trace).toEqual({ kind: 'direct', peer: 'codex-1' });
    expect(parseHashRoute('#/requests').trace).toEqual({ kind: 'requests' });
    expect(parseHashRoute('#/timeouts').trace).toEqual({ kind: 'timeouts' });
    expect(parseHashRoute('').trace).toEqual({ kind: 'inbox' });
  });

  it('maps the old trace and peers links onto rooms and agents', () => {
    const trace = parseHashRoute('#/trace/room/ops-sync');
    expect(trace.tab).toBe('rooms');
    expect(trace.trace).toEqual({ kind: 'room', name: 'ops-sync' });
    const peers = parseHashRoute('#/peers?kind=operator&active=1');
    expect(peers.tab).toBe('agents');
    expect(peers.params).toEqual({ kind: 'operator', active: '1' });
    for (const tab of ['agents', 'records', 'protocol', 'extensions', 'enrollment', 'health'] as const) {
      expect(parseHashRoute(`#/${tab}`).tab).toBe(tab);
    }
  });

  it('formats room presence', () => {
    const room: RoomRecord = {
      name: 'triage',
      owner: 'agent-1',
      purpose: 'Live triage',
      isPrivate: true,
      state: 'open',
      archivedAt: null,
      refs: [],
      membersKnown: true,
      members: [
        { address: 'a', actorKind: 'agent', status: 'member', at: null },
        { address: 'b', actorKind: 'operator', status: 'member', at: null },
      ],
      viewers: [
        {
          address: 'b',
          alias: 'alice',
          actorKind: 'operator',
          operator: { handle: 'alice', name: 'Alice' },
          presence: 'viewing',
          since: null,
        },
      ],
    };
    expect(formatRoomPresence(room)).toBe('2 members, 1 operator viewing');
    expect(formatRoomPresence({
      ...room,
      members: [
        ...room.members,
        { address: 'guest', actorKind: 'agent', status: 'invited', at: null },
        { address: 'former', actorKind: 'agent', status: 'left', at: null },
      ],
    })).toBe('2 members, 1 invited, 1 operator viewing');
    expect(formatRoomPresence({ ...room, membersKnown: false, members: [], viewers: [] })).toBeNull();
    expect(formatRoomPresence({ ...room, membersKnown: true, members: [], viewers: [] })).toBe('0 members');
    expect(middleTruncate('abcdefghijklmnopqrstuvwxyz', 10)).toBe('abcd…wxyz');
  });

  it('counts the longest sentence and reads the limit from config', () => {
    expect(longestSentenceWords('')).toBe(0);
    expect(longestSentenceWords('One two three. Four five!')).toBe(3);
    expect(longestSentenceWords('a b c d e f\n\ng h')).toBe(6);
    expect(sentenceLimitFromConfig([{ key: 'plain_english.max_sentence_words', value: '18' }])).toBe(18);
    expect(sentenceLimitFromConfig([])).toBeNull();
  });

  it('maps hosts to avatar tiles and extension states to lights', () => {
    expect(avatarHostOf('agent', 'claude')).toBe('claude');
    expect(avatarHostOf('agent', 'gemini')).toBe('antigravity');
    expect(avatarHostOf('operator', null)).toBe('operator');
    expect(avatarHostOf('agent', 'cron')).toBe('tool');
    expect(extensionLight('ready')).toBe('ok');
    expect(extensionMatchesFilter(mkExt({ state: 'starting' }), 'ready')).toBe(false);
    expect(extensionMatchesFilter(mkExt({ state: 'running' }), 'ready')).toBe(true);
    expect(extensionMatchesFilter(mkExt({ state: 'ready', dlqCount: 3 }), 'ready')).toBe(false);
    expect(extensionLight('starting')).toBe('busy');
    expect(extensionLight('paused')).toBe('warn');
    expect(extensionLight('quarantined')).toBe('fail');
  });

  it('flattens a reply chain under its root and keeps parents', () => {
    const a = mkEnv({ id: 'env-1' });
    const b = mkEnv({ id: 'env-2', replyTo: 'env-1' });
    const c = mkEnv({ id: 'env-3', replyTo: 'env-2' });
    const groups = groupThreads([a, b, c]);
    expect(groups).toHaveLength(1);
    expect(groups[0]!.replies.map((r) => r.id)).toEqual(['env-2', 'env-3']);
    expect(groups[0]!.parentOf.get('env-3')).toBe('env-2');
    expect(groupThreads([a, b, c], { activeThread: 'schema-migrations' })).toHaveLength(3);
  });
});

type HarnessProps = Partial<ComposerProps> & {
  readonly onPayload: (p: ComposerSubmitPayload) => void;
  readonly initial?: ComposerDraftValue;
};

function ComposerHarness({ onPayload, initial, ...rest }: HarnessProps) {
  const [draft, setDraft] = useState<ComposerDraftValue>(initial ?? EMPTY_DRAFT);
  return (
    <Composer
      scopeKey="room:schema-migrations"
      placeholder="Write to the room"
      defaultTo="schema-migrations"
      room="schema-migrations"
      markers={['PROGRESS', 'QUESTION', 'ANSWER']}
      draft={draft}
      replyingTo={null}
      sentenceLimit={25}
      sentenceLimitFromConfig={false}
      onDraftChange={setDraft}
      onClearReply={() => {}}
      onSubmit={async (p) => {
        onPayload(p);
        return { ok: true, error: null };
      }}
      {...rest}
    />
  );
}

describe('Composer', () => {
  it('starts with a marker and counts the longest sentence', () => {
    const view = render(<ComposerHarness onPayload={() => {}} />);
    expect((view.container.querySelector('#c-marker') as HTMLSelectElement).value).toBe('PROGRESS');
    expect(view.getByText('Plain language: keep each sentence to 25 (the bus default) words.')).toBeTruthy();
    const long = `${Array.from({ length: 27 }, () => 'word').join(' ')}.`;
    fireEvent.input(view.getByLabelText('Envelope body'), { target: { value: long } });
    expect(view.getByText('Longest sentence: 27 words. The bus accepts 25 (the bus default).')).toBeTruthy();
  });

  it('switches off the fields a reply cannot carry, says why, and sends only reply fields (problem 1)', async () => {
    const onPayload = vi.fn();
    const parent = mkEnv({ id: 'env-q', marker: 'QUESTION', needs: 'answer' });
    const view = render(
      <ComposerHarness
        onPayload={onPayload}
        initial={{ ...EMPTY_DRAFT, subject: 'Ignored', ttl: '60', needs: 'answer' }}
        replyingTo={{ envelope: parent, displayName: 'codex', waiting: true }}
      />,
    );
    expect(view.getByText('A reply goes to its thread. To, Subject, Needs and TTL do not apply.')).toBeTruthy();
    for (const label of ['To', 'Subject', 'Needs', 'TTL (seconds)']) {
      expect((view.getByLabelText(label) as HTMLInputElement).disabled).toBe(true);
    }
    expect((view.container.querySelector('#c-marker') as HTMLSelectElement).value).toBe('ANSWER');
    fireEvent.input(view.getByLabelText('Envelope body'), { target: { value: 'Yes. Ship it.' } });
    await act(async () => {
      fireEvent.click(view.getByRole('button', { name: /^Send/ }));
    });
    expect(onPayload).toHaveBeenCalledWith({ kind: 'reply', replyTo: 'env-q', marker: 'ANSWER', body: 'Yes. Ship it.' });
  });

  it('keeps the text and shows the error beside it when a send fails (problem 2)', async () => {
    const view = render(
      <ComposerHarness onPayload={() => {}} onSubmit={async () => ({ ok: false, error: 'Bus refused it.' })} />,
    );
    fireEvent.input(view.getByLabelText('Envelope body'), { target: { value: 'Hello room.' } });
    await act(async () => {
      fireEvent.click(view.getByRole('button', { name: /^Send/ }));
    });
    expect(view.getByRole('alert').textContent).toContain('Bus refused it. Your text is still here.');
    expect((view.getByLabelText('Envelope body') as HTMLTextAreaElement).value).toBe('Hello room.');
  });

  it('never keeps a marker the bus does not offer (problem 3)', () => {
    expect(resolveComposerMarker('OLD', ['PROGRESS', 'ANSWER'], false)).toBe('PROGRESS');
    expect(resolveComposerMarker('OLD', ['PROGRESS', 'ANSWER'], true)).toBe('ANSWER');
    expect(resolveComposerMarker('ANSWER', ['PROGRESS', 'ANSWER'], false)).toBe('ANSWER');
    expect(resolveComposerMarker(null, ['NOTE'], false)).toBe('NOTE');
    const view = render(<ComposerHarness onPayload={() => {}} initial={{ ...EMPTY_DRAFT, marker: 'GONE' }} />);
    expect((view.container.querySelector('#c-marker') as HTMLSelectElement).value).toBe('PROGRESS');
  });
});

describe('store actions', () => {
  it('drops a stale extension detail response (problem 4)', async () => {
    let resolveFirst: (v: unknown) => void = () => {};
    const spy = vi.spyOn(busApi, 'getExtensionDetail').mockImplementation(((name: string) =>
      name === 'first'
        ? new Promise((r) => {
            resolveFirst = r;
          })
        : Promise.resolve({ name: 'second' })) as never);
    const first = loadExtensionDetail('first');
    await loadExtensionDetail('second');
    resolveFirst({ name: 'first' });
    await first;
    expect(spy).toHaveBeenCalledTimes(2);
    expect(extensionDetailSignal.value.name).toBe('second');
    expect(extensionDetailSignal.value.data).toEqual({ name: 'second' });
  });

  it('tracks busy state per action and target, and toasts failures (problems 2 and 5)', async () => {
    let fail: () => void = () => {};
    vi.spyOn(busApi, 'executeAction').mockImplementation(
      (() =>
        new Promise((_resolve, reject) => {
          fail = () => reject(new Error('extension is gone'));
        })) as never,
    );
    const run = runOperatorAction('extension_pause', { name: 'ext-a' }, { target: 'ext-a', failure: 'Could not pause ext-a' });
    expect(isBusy('extension_pause', 'ext-a')).toBe(true);
    expect(isBusy('extension_pause', 'ext-b')).toBe(false);
    expect(isBusy('extension_restart', 'ext-a')).toBe(false);
    fail();
    const outcome = await run;
    expect(outcome).toEqual({ ok: false, error: 'extension is gone' });
    expect(busyKeysSignal.value.has(busyKey('extension_pause', 'ext-a'))).toBe(false);
    const last = toastsSignal.value[toastsSignal.value.length - 1]!;
    expect(last.tone).toBe('error');
    expect(last.text).toBe('Could not pause ext-a: extension is gone');
  });
});

describe('ExtensionDetail', () => {
  it('marks only the running action as busy (problem 5)', () => {
    const refresh = vi.fn();
    const busy = new Set<ExtensionAction>(['pause']);
    const view = render(
      <ExtensionDetail
        extension={mkExt({ state: 'ready' })}
        supervisorCount={1}
        detailStatus="ready"
        detail={{
          name: 'ext-a', health: {}, dlq: [],
          metrics: [{ name: 'latency_ms.mean', value: 16207 }, { name: 'answered', value: 0 }],
        }}
        detailError={null}
        logsState={{ name: null, status: 'ready', data: null, error: null }}
        mode="operator"
        isBusy={(a) => busy.has(a)}
        onRetry={refresh}
        onLoadLogs={() => {}}
        onPause={() => {}}
        onResume={() => {}}
        onRestart={() => {}}
        onUnquarantine={() => {}}
      />,
    );
    const pause = view.getByRole('button', { name: /Pause/ }) as HTMLButtonElement;
    const restart = view.getByRole('button', { name: /Restart/ }) as HTMLButtonElement;
    expect(pause.disabled || pause.getAttribute('aria-busy') === 'true').toBe(true);
    expect(view.getByText('Mean latency')).toBeTruthy();
    expect(view.getByText('16,207 ms')).toBeTruthy();
    expect(view.getByText('Answered')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Refresh worker metrics' }));
    expect(refresh).toHaveBeenCalledOnce();
    expect(restart.disabled).toBe(false);
    expect(restart.getAttribute('aria-busy')).not.toBe('true');
  });

  function detailProps(extension: ExtensionRecord): ExtensionDetailProps {
    return {
      extension, supervisorCount: 2, detailStatus: 'ready',
      detail: { name: extension.name, health: {}, dlq: [] }, detailError: null,
      logsState: { name: null, status: 'ready', data: null, error: null },
      mode: 'operator', isBusy: () => false,
      onRetry: vi.fn(), onLoadLogs: vi.fn(), onPause: vi.fn(), onResume: vi.fn(), onRestart: vi.fn(), onUnquarantine: vi.fn(),
    };
  }

  it('allows confirmed recovery from a transient quarantine and directs integrity failures to the CLI', () => {
    const props = detailProps(mkExt({ state: 'quarantined', lastError: 'temporary worker failure' }));
    const view = render(<ExtensionDetail {...props} />);
    fireEvent.click(view.getByRole('button', { name: 'Unquarantine' }));
    expect(view.getByText('Unquarantine ext-a?')).toBeTruthy();
    expect(props.onUnquarantine).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Unquarantine' }));
    expect(props.onUnquarantine).toHaveBeenCalledExactlyOnceWith('ext-a');

    view.rerender(<ExtensionDetail {...props} extension={mkExt({ state: 'quarantined', lastError: 'manifest digest mismatch' })} />);
    expect(view.queryByRole('button', { name: 'Unquarantine' })).toBeNull();
    expect(view.getByText(/Integrity quarantine must be cleared/)).toBeTruthy();
    expect(view.getByRole('button', { name: 'Copy unquarantine command' })).toBeTruthy();

    view.rerender(<ExtensionDetail {...props} extension={mkExt({ state: 'quarantined' })} />);
    expect(view.getByText(/Quarantine reason is unknown/)).toBeTruthy();
    view.rerender(<ExtensionDetail {...props} mode="readonly" />);
    expect(view.queryByRole('button', { name: 'Unquarantine' })).toBeNull();
    expect(view.queryByText('Logs')).toBeNull();
  });

  it('shows dead-letter details and loads only the selected operator log', async () => {
    const props = detailProps(mkExt({
      state: 'paused', releaseTag: 'v1.0.1', supervisorId: 'fixture-supervisor', rooms: ['review'],
      markers: ['QUESTION'], restartsTotal: 2, consecutiveFailures: 1, nextRetryAt: '2026-12-11T01:13:00Z',
    }));
    const detail = {
      name: 'ext-a', health: { Delivered: '23', 'Last error': 'route_timeout' },
      dlq: [{ id: null, seq: 37, error: 'delivery timed out', at: '2026-12-11T01:13:00Z', attempts: 3 }],
      metrics: Array.from({ length: 7 }, (_, index) => ({ name: 'handled.total_' + index, value: index })),
    };
    const view = render(<ExtensionDetail {...props} detail={detail} />);
    expect(view.getByText('v1.0.1')).toBeTruthy();
    expect(view.getByText('fixture-supervisor')).toBeTruthy();
    expect(view.getByText('1 more metrics')).toBeTruthy();
    expect(view.getByRole('table', { name: 'Dead letters for ext-a' })).toBeTruthy();
    expect(view.getByText('delivery timed out')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Resume' }));
    expect(props.onResume).toHaveBeenCalledExactlyOnceWith('ext-a');

    fireEvent.click(view.getByText('Logs'));
    await waitFor(() => expect(props.onLoadLogs).toHaveBeenCalledExactlyOnceWith('ext-a'));
    view.rerender(<ExtensionDetail {...props} detail={detail} logsState={{
      name: 'ext-a', status: 'error', data: null, error: 'Supervisor unavailable',
    }} />);
    expect(view.getByText('Supervisor unavailable')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: 'Try again' }));
    expect(props.onLoadLogs).toHaveBeenCalledTimes(2);

    view.rerender(<ExtensionDetail {...props} detail={detail} logsState={{
      name: 'ext-a', status: 'ready', error: null,
      data: { name: 'ext-a', source: 'worker', supervisorId: null, fsmState: 'paused', lines: ['Waiting for operator'] },
    }} />);
    expect(view.getByText('Waiting for operator')).toBeTruthy();
  });

});

describe('molecules', () => {
  it('never renders an empty paragraph in an empty state (problem 6)', () => {
    const view = render(<EmptyState title="No envelopes yet." />);
    expect(view.getByText('No envelopes yet.')).toBeTruthy();
    for (const p of Array.from(view.container.querySelectorAll('p'))) {
      expect(p.textContent?.trim()).not.toBe('');
    }
  });

  it('selects table rows with a pressed button, not aria-selected on a row (problem 7)', () => {
    interface Row {
      readonly id: string;
      readonly name: string;
    }
    const cols: readonly TableColumn<Row>[] = [
      { key: 'id', header: 'Id', render: (r) => r.id },
      { key: 'name', header: 'Name', render: (r) => r.name },
    ];
    const onSelect = vi.fn();
    const view = render(
      <DataTable
        caption="Rows"
        columns={cols}
        rows={[
          { id: 'r1', name: 'One' },
          { id: 'r2', name: 'Two' },
        ]}
        getKey={(r) => r.id}
        status="ready"
        empty={{ title: 'No rows.' }}
        selectedKey="r2"
        onSelect={onSelect}
      />,
    );
    expect(view.container.querySelector('tr[aria-selected]')).toBeNull();
    expect(view.container.querySelector('tr[tabindex]')).toBeNull();
    const first = view.getByRole('button', { name: 'r1' });
    expect(first.getAttribute('aria-pressed')).toBe('false');
    expect(view.getByRole('button', { name: 'r2' }).getAttribute('aria-pressed')).toBe('true');
    fireEvent.click(first);
    expect(onSelect).toHaveBeenCalledWith({ id: 'r1', name: 'One' });
  });

  it('moves focus into an inline confirm and back to its opener (problem 8)', async () => {
    const onConfirm = vi.fn();
    const view = render(
      <InlineConfirm label="Archive room" prompt="Archive this room?" confirmLabel="Archive" onConfirm={onConfirm} />,
    );
    fireEvent.click(view.getByRole('button', { name: 'Archive room' }));
    const confirm = view.getByRole('button', { name: 'Archive' });
    await waitFor(() => expect(document.activeElement).toBe(confirm));
    expect(view.getByRole('group', { name: 'Archive this room?' })).toBeTruthy();
    fireEvent.keyDown(confirm, { key: 'Escape' });
    await waitFor(() => expect(document.activeElement).toBe(view.getByRole('button', { name: 'Archive room' })));
    expect(onConfirm).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Archive room' }));
    fireEvent.click(view.getByRole('button', { name: 'Archive' }));
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  it('announces copy results in a live region (problem 9)', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const view = render(<CopyField value="agent-bus enroll approve x" label="Copy command" />);
    const live = view.getByRole('status');
    expect(live.getAttribute('aria-live')).toBe('polite');
    expect(live.textContent).toBe('');
    await act(async () => {
      fireEvent.click(view.getByRole('button', { name: 'Copy command' }));
    });
    await waitFor(() => expect(live.textContent).toBe('Copied to the clipboard.'));
    expect(writeText).toHaveBeenCalledWith('agent-bus enroll approve x');
  });

  it.each([
    { reply: false, text: 'src/' + 'component'.repeat(40) + '.ts' },
    { reply: true, text: 'Steps\n  one\n  two\n\n  three\nComplete' },
  ])('shows the full message inline, including a final mention (reply=$reply)', ({ reply, text }) => {
    const body = text + ' @relay';
    const envelope: EnvelopeRecord = {
      ...mkEnv({ id: 'sample', body, replyTo: reply ? 'root' : null }),
      mentions: ['relay'],
    };
    const view = render(
      <Envelope envelope={envelope} reply={reply} displayName="atlas" selected onSelect={vi.fn()} />,
    );
    const message = view.container.querySelector('.ck-text');
    expect(message?.textContent).toBe(body);
    expect(message?.classList.contains('is-clamped')).toBe(false);
    expect(message?.querySelector('mark')?.textContent).toBe('@relay');
    expect(view.queryByRole('button', { name: /^Show (all|less)$/ })).toBeNull();
    expect(view.container.querySelector('.ck-row-f')).toBeNull();
    expect(view.getByRole('button', { name: 'Details' })).toBeTruthy();
  });

  it('shows envelope signals in words with reply and ack tools', () => {
    const onReply = vi.fn();
    const onAck = vi.fn();
    const env = mkEnv({ id: 'env-9', marker: 'QUESTION', needs: 'answer', subject: 'Lock timeout' });
    const view = render(
      <ol>
        <Envelope
          envelope={env}
          displayName="codex"
          selected={false}
          waiting
          canReply
          canAck
          onSelect={() => {}}
          onReply={onReply}
          onAck={onAck}
        />
      </ol>,
    );
    expect(view.getByText('Needs answer')).toBeTruthy();
    expect(view.getByText('QUESTION')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: /^Answer/ }));
    expect(onReply).toHaveBeenCalledWith('env-9');
    fireEvent.click(view.getByRole('button', { name: /^Ack/ }));
    expect(onAck).toHaveBeenCalledWith('env-9');
  });
});

describe('organisms', () => {
  it('says in words that outbound is paused and confirms resuming every adapter inline', () => {
    const onResume = vi.fn();
    const view = render(
      <KillSwitchBanner
        pausedAdapters={[
          {
            adapter: 'ALL',
            paused: true,
            pausedViaAll: false,
            pausedSince: '2026-12-11T01:00:00Z',
            pausedBy: 'ops',
            reason: 'Incident 42',
          },
        ]}
        mode="operator"
        busy={false}
        onResume={onResume}
      />,
    );
    const alert = view.getByRole('alert');
    expect(alert.textContent).toContain('Outbound is paused.');
    expect(alert.textContent).toContain('Reason: Incident 42');
    fireEvent.click(view.getByRole('button', { name: /Resume/ }));
    expect(onResume).not.toHaveBeenCalled();
    fireEvent.click(view.getByRole('button', { name: 'Resume all' }));
    expect(onResume).toHaveBeenCalledWith('ALL');
  });

  it('puts error toasts in an assertive region and others in a polite one', () => {
    const onDismiss = vi.fn();
    const view = render(
      <ToastStack
        toasts={[
          { id: 1, tone: 'info', text: 'Room created.' },
          { id: 2, tone: 'error', text: 'Could not send.' },
        ]}
        onDismiss={onDismiss}
      />,
    );
    expect(view.getByRole('status').textContent).toContain('Room created.');
    expect(view.getByRole('alert').textContent).toContain('Could not send.');
    const closes = view.getAllByRole('button');
    fireEvent.click(closes[closes.length - 1]!);
    expect(onDismiss).toHaveBeenCalled();
  });
});

describe('Live room timeline', () => {
  const question = mkEnv({ id: 'q', from: 'alpha', marker: 'QUESTION', needs: 'answer' });
  const answer = mkEnv({ id: 'a', from: 'beta', marker: 'ANSWER', replyTo: 'q' });
  const later = mkEnv({ id: 'late', from: 'delta', marker: 'ANSWER', replyTo: 'q' });

  it('preserves live order and counts only actual replies to this question', () => {
    const traffic = [question, answer, mkEnv({ id: 'other' }), later];
    expect(groupThreads(traffic, { chronological: true }).map((g) => g.root.id)).toEqual(['q', 'a', 'other', 'late']);
    const answers = indexAnswers(traffic);
    expect(answers.get('q')).toEqual({
      count: 2, latestId: 'late', answerIds: [answer.id, later.id],
    });
    expect(waitsForAnswer(question, new Set(), answers)).toBe(false);
    expect(waitsForAnswer(question, new Set(['q']), answers)).toBe(true);
    expect(filterEnvelopesByScope(traffic, { kind: 'requests' }, [], [])).toEqual([]);
    expect(filterEnvelopesByScope(traffic, { kind: 'requests' }, ['q'], [])).toEqual([question]);
    expect(waitsForAnswer({ ...question, timedOut: true }, new Set(['q']), answers)).toBe(false);
  });

  it('matches replayed answers to their exact question before applying sender or request filters', () => {
    const another = { ...question, id: 'other' };
    const traffic = [answer, question, another, { ...answer, id: 'unlinked', replyTo: null }, later, answer];
    const answers = indexAnswers(traffic);
    expect(answers.get(question.id)?.answerIds).toEqual([answer.id, later.id]);
    expect(answers.get(question.id)?.latestId).toBe(later.id);
    expect(answers.has(another.id)).toBe(false);
    expect(filterEnvelopesByScope(traffic, { kind: 'requests' }, [], [])).toEqual([another]);
  });

  it('shows a submitted question immediately and links optional answers without requesting one', () => {
    const sent = { ...question, submitted: true, handled: true };
    expect(waitsForAnswer(sent, new Set(), indexAnswers([sent]))).toBe(true);
    expect(waitsForAnswer(sent, new Set(), indexAnswers([sent, answer]))).toBe(false);
    const optional = { ...question, needs: 'none' as const };
    expect(waitsForAnswer(optional, new Set(), indexAnswers([optional]))).toBe(false);
    expect(indexAnswers([optional, answer]).get(optional.id)?.answerIds).toEqual([answer.id]);
  });

  it('removes satisfied mailboxes immediately, even while the sender ledger still shows them', () => {
    const responders = [answer.from, later.from];
    const named = { ...question, responders, awaiting: responders };
    const pending = new Set([named.id]);
    const partial = indexAnswers([named, answer]);
    expect(remainingResponders(named, partial)).toEqual([later.from]);
    expect(remainingResponders(named, partial.get(named.id))).toEqual([later.from]);
    expect(waitsForAnswer(named, pending, partial)).toBe(true);
    for (const self of [answer.from, 'bystander']) {
      expect(filterEnvelopesByScope([named, answer], { kind: 'requests' }, [named.id], [], self)).toEqual([]);
    }
    for (const self of [named.from, later.from]) {
      expect(filterEnvelopesByScope([named, answer], { kind: 'requests' }, [named.id], [], self)).toEqual([named]);
    }
    const envelopes = [named, answer, later];
    const complete = indexAnswers(envelopes);
    expect(remainingResponders(named, complete)).toEqual([]);
    expect(waitsForAnswer(named, pending, complete)).toBe(false);
    expect(filterEnvelopesByScope(envelopes, { kind: 'requests' }, [named.id], [], named.from)).toEqual([]);
    expect(openRequestCount({ envelopes, openRequestIds: [named.id, 'older'], timeoutIds: [] })).toBe(1);
  });

  it('respects earlier ledger progress when a response is missing from the current history', () => {
    const named = { ...question, responders: [answer.from, later.from], awaiting: [later.from] };
    expect(remainingResponders(named, null)).toEqual([later.from]);
    expect(filterEnvelopesByScope([named], { kind: 'requests' }, [], [], answer.from)).toEqual([]);
    const complete = indexAnswers([named, later]);
    expect(remainingResponders(named, complete)).toEqual([]);
    expect(waitsForAnswer(named, new Set([named.id]), complete)).toBe(false);
    const late = { ...named, timedOut: true };
    expect(indexAnswers([late, later]).get(late.id)?.latestId).toBe(later.id);
    expect(filterEnvelopesByScope([named], { kind: 'requests' }, [named.id], [named.id])).toEqual([]);
  });

  it('distinguishes a single direct answer, multiple room recipients and a pending receipt', () => {
    const direct = { ...question, id: 'dm', to: answer.from };
    const reply = { ...answer, id: 'private', replyTo: direct.id, to: question.from };
    const ack = { ...question, id: 'receipt', needs: 'ack' as const };
    const envelopes = [direct, reply, ack, question, answer];
    const openRequestIds = [direct.id, question.id, ack.id];
    const pending = new Set(openRequestIds);
    const answers = indexAnswers(envelopes);
    expect(waitsForAnswer(direct, pending, answers)).toBe(false);
    expect(waitsForAnswer(ack, pending, answers)).toBe(false);
    expect(waitsForAnswer(question, pending, answers)).toBe(true);
    expect(filterEnvelopesByScope(envelopes, { kind: 'requests' }, openRequestIds, [])).toEqual([ack, question]);
    expect(openRequestCount({ envelopes, openRequestIds, timeoutIds: [] })).toBe(2);
    expect(openRequestCount({ envelopes, openRequestIds, timeoutIds: [ack.id] })).toBe(1);
  });

  it('ignores cross-room answers, self-replies, unrelated senders and ordinary posts', () => {
    const stray = [question, { ...answer, room: 'other' }, { ...answer, from: 'alpha' }, { ...answer, marker: 'PROGRESS' }];
    expect(indexAnswers(stray).size).toBe(0);
    const direct = { ...question, room: null, to: 'beta' };
    const dm = { ...answer, room: null, to: 'alpha' };
    expect(indexAnswers([direct, { ...dm, from: 'someone' }]).size).toBe(0);
    expect(indexAnswers([direct, dm]).get('q')?.latestId).toBe('a');
  });

  it('jumps to a late answer and excludes transport metadata from the reference count', () => {
    const jump = vi.fn();
    const view = render(
      <Envelope
        envelope={{ ...question, refs: ['urn:agent-bus:spi:v1?submission=abc', 'doc:guide'] }}
        answers={{ count: 2, latestId: 'late' }}
        displayName="alpha"
        host="cli"
        selected={false}
        onSelect={vi.fn()}
        onJumpParent={jump}
      />,
    );
    expect(view.getByText('AL')).toBeTruthy();
    expect(view.getByText('1 ref')).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: '2 answers' }));
    expect(jump).toHaveBeenCalledWith('late');
  });
});

describe('finding a conversation', () => {
  it('scopes sender totals to the current room, safely distinguishes aliases and clears a pressed filter', () => {
    const entries = roomSenders('chat', [
      mkEnv({ id: 'a', room: 'chat', from: 'sender-abcd', fromAlias: 'reader' }),
      mkEnv({ id: 'b', room: 'other', from: 'sender-abcd', fromAlias: 'reader' }),
      mkEnv({ id: 'c', room: 'chat', from: 'sender-1234', fromAlias: 'reader' }),
      mkEnv({ id: 'd', room: 'chat', from: 'sender-abcd', fromAlias: 'reader' }),
    ], new Map());
    expect(entries.map((item) => [item.label, item.count])).toEqual([['reader 1234', 1], ['reader abcd', 2]]);
    const change = vi.fn();
    const view = render(<SenderFilter senders={entries} selected="sender-abcd" onChange={change} />);
    fireEvent.click(view.getByRole('button', { pressed: true }));
    expect(change).toHaveBeenLastCalledWith('');
    fireEvent.click(view.getByRole('button', { pressed: false }));
    expect(change).toHaveBeenLastCalledWith('sender-1234');
  });

  it('searches body text, shows the matching excerpt as text and selects it from the keyboard', () => {
    const choose = vi.fn();
    const items: PaletteItem[] = Array.from({ length: 60 }, (_, i) => ({
      id: String(i), group: 'Message', label: 'Status', detail: 'Tester · #chat',
      body: i === 59 ? 'x'.repeat(120) + ' <em>Unique phrase</em>' : 'Another update',
      onSelect: () => choose(i),
    }));
    const view = render(<CommandPalette open items={items} onClose={() => {}} />);
    const input = view.getByRole('combobox');
    expect(view.getAllByRole('option')).toHaveLength(24);
    fireEvent.keyDown(input, { key: 'ArrowUp' });
    expect(input.getAttribute('aria-activedescendant')).toBe('pal-o-59');
    fireEvent.input(input, { target: { value: 'unique PHRASE' } });
    expect(view.getByRole('option').textContent).toContain('<em>Unique phrase</em>');
    expect(view.container.querySelector('em')).toBeNull();
    fireEvent.keyDown(input, { key: 'Enter' });
    expect(choose).toHaveBeenCalledWith(59);
  });
});
