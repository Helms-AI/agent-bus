import type { ComponentChildren } from 'preact';
import { useEffect, useRef, useState } from 'preact/hooks';
import { Avatar } from '../atoms/Avatar';
import { Button } from '../atoms/Button';
import { Kbd } from '../atoms/Primitives';
import {
  avatarHostOf,
  avatarLetters,
  buildActorDisplayMap,
  canOperatorAck,
  DEFAULT_SENTENCE_WORD_LIMIT,
  filterEnvelopesByScope,
  formatPeerFacts,
  formatRoomPresence,
  groupThreads,
  indexAnswers,
  isOwnMailboxEnvelope,
  plural,
  scopeKeyOf,
  waitsForAnswer,
  type EnvelopeThreadGroup,
} from '../domain/selectors';
import type { EnvelopeRecord, IdentityRecord } from '../domain/types';
import { Envelope } from '../molecules/Envelope';
import type { EmptyStateProps } from '../molecules/EmptyState';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { StateLine } from '../molecules/StateLine';
import { ViewHeader } from '../molecules/ViewHeader';
import { Composer, EMPTY_DRAFT, type ComposerSubmitPayload } from '../organisms/Composer';
import { Feed } from '../organisms/Feed';
import {
  actingOperatorSignal,
  composerNoticesSignal,
  draftsSignal,
  ensureSentenceLimit,
  isBusy,
  loadErrorSignal,
  loadStatusSignal,
  modeSignal,
  refreshSnapshot,
  replyTargetIdSignal,
  routeSignal,
  runOperatorAction,
  saveDraft,
  selectItem,
  sentenceLimitSignal,
  setQueryParam,
  snapshotSignal,
} from '../state/store';
import { ConversationTemplate } from '../templates/ConversationTemplate';

const IS_MAC = typeof navigator !== 'undefined' && /Mac|iP(hone|ad|od)/.test(navigator.platform || navigator.userAgent);

/** The inbox, open requests, timeouts, a room or a direct line: envelopes on the bus rail and a composer. */
export function ConversationPage() {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const loadError = loadErrorSignal.value;
  const route = routeSignal.value;
  const mode = modeSignal.value;
  const operator = actingOperatorSignal.value;
  const notices = composerNoticesSignal.value;
  const replyTargetId = replyTargetIdSignal.value;
  const drafts = draftsSignal.value;
  const limitFromConfig = sentenceLimitSignal.value;

  const envelopes = snap?.envelopes ?? [];
  const rooms = snap?.rooms ?? [];
  const identities = snap?.identities ?? [];
  const openRequestIds = snap?.openRequestIds ?? [];
  const timeoutIds = snap?.timeoutIds ?? [];
  const selfIdentity = snap?.status.identity ?? null;
  const hasIdentity = Boolean(selfIdentity);
  const wiretapConfigured = snap?.wiretapConfigured ?? false;
  const openSet = new Set(openRequestIds);

  const idByAddr = new Map<string, IdentityRecord>(identities.map((i) => [i.address, i]));
  const scope = route.trace;
  const scopeKey = scopeKeyOf(scope);
  const threadFilter = route.params['thread'] ?? '';
  const needsOnly = route.params['filter'] === 'needs';

  const chronological = route.params['order'] !== 'threads';
  const answers = indexAnswers(envelopes);
  const scoped = filterEnvelopesByScope(envelopes, scope, openRequestIds, timeoutIds);
  const threaded = threadFilter ? scoped.filter((e) => e.thread === threadFilter) : scoped;
  const waitingCount = threaded.filter((e) => waitsForAnswer(e, openSet, answers)).length;
  const visible = needsOnly ? threaded.filter((e) => waitsForAnswer(e, openSet, answers)) : threaded;
  const groups = groupThreads(visible, { activeThread: threadFilter, chronological });
  const envById = new Map(envelopes.map((e) => [e.id, e]));

  const actorLabels = buildActorDisplayMap(
    visible.map((e) => {
      const id = idByAddr.get(e.from);
      return {
        address: e.from,
        actorKind: e.actorKind,
        operator: e.operator,
        alias: id?.alias ?? e.fromAlias,
        agentName: id?.agentName ?? null,
      };
    }),
  );
  const labelOf = (env: EnvelopeRecord): string => actorLabels.get(env.from) ?? env.fromAlias;

  const [highlightedId, setHighlightedId] = useState<string | null>(null);
  const [jump, setJump] = useState<{ readonly key: string | null; readonly nonce: number }>({ key: null, nonce: 0 });
  const highlightTimer = useRef<number | null>(null);
  const flash = (id: string | null): void => {
    if (highlightTimer.current !== null) window.clearTimeout(highlightTimer.current);
    setHighlightedId(id);
    highlightTimer.current = id
      ? window.setTimeout(() => {
          setHighlightedId(null);
          highlightTimer.current = null;
        }, 2000)
      : null;
  };
  useEffect(() => {
    if (mode === 'operator') ensureSentenceLimit();
  }, [mode]);
  useEffect(
    () => () => {
      if (highlightTimer.current !== null) window.clearTimeout(highlightTimer.current);
    },
    [],
  );
  const jumpTo = (id: string): void => {
    if (visible.some((e) => e.id === id)) setJump((prev) => ({ key: id, nonce: prev.nonce + 1 }));
    else selectItem({ kind: 'env', id });
  };

  const activeRoom = scope.kind === 'room' ? rooms.find((r) => r.name === scope.name) ?? null : null;
  const directIdentity =
    scope.kind === 'direct'
      ? idByAddr.get(scope.peer) ?? identities.find((i) => i.alias === scope.peer || i.agentName === scope.peer) ?? null
      : null;

  /* ---------- head ---------- */
  let title: ComponentChildren = 'Inbox';
  let subtitle: ComponentChildren = null;
  let introTitle = 'Inbox';
  let introText = 'Envelopes addressed to this console’s identity, from every room and every agent.';
  if (scope.kind === 'requests') {
    title = introTitle = 'Open requests';
    introText = 'Requests that still need a reply from one or more recipients.';
    subtitle = plural(openRequestIds.length, 'request waits', 'requests wait');
  } else if (scope.kind === 'timeouts') {
    title = introTitle = 'Timeouts';
    introText = 'Requests whose time to live ran out before anyone answered.';
    subtitle = plural(timeoutIds.length, 'request', 'requests') + ' timed out';
  } else if (scope.kind === 'room') {
    title = (
      <>
        <span className="ck-hash" aria-hidden="true">
          #
        </span>
        {scope.name}
      </>
    );
    introTitle = `#${scope.name}`;
    subtitle = activeRoom?.purpose ?? (activeRoom?.state === 'archived' ? 'Archived room' : null);
    introText = activeRoom
      ? `${activeRoom.purpose ? `${activeRoom.purpose}. ` : ''}A ${activeRoom.isPrivate ? 'private' : 'public'} room${
          activeRoom.owner ? `, owned by ${idByAddr.get(activeRoom.owner)?.alias ?? activeRoom.owner}` : ''
        }.${activeRoom.state === 'archived' ? ' It is archived: it keeps its history but takes no new envelopes.' : ''}`
      : 'This room is not in the snapshot.';
  } else if (scope.kind === 'direct') {
    const label = directIdentity?.alias ?? actorLabels.get(scope.peer) ?? scope.peer;
    const kind = directIdentity?.actorKind ?? 'agent';
    title = (
      <>
        <Avatar
          host={avatarHostOf(kind, directIdentity?.host)}
          letters={avatarLetters(label, kind, directIdentity?.host)}
          leaseActive={directIdentity?.active ?? false}
        />
        <span>{label}</span>
      </>
    );
    introTitle = label;
    introText = 'A direct line between this console and this identity.';
    const facts = formatPeerFacts(directIdentity);
    subtitle = directIdentity ? (
      <StateLine state={directIdentity.active ? 'ok' : 'idle'} word={facts ?? (directIdentity.active ? 'lease active' : 'lease ended')} />
    ) : null;
  }
  if (scope.kind === 'inbox') {
    const unread = scoped.filter((e) => !e.handled).length;
    subtitle = plural(unread, 'unread envelope', 'unread envelopes');
  }

  const viewers = activeRoom?.viewers ?? [];
  const presence = activeRoom ? formatRoomPresence(activeRoom) : null;
  const headActions = (
    <>
      {!threadFilter && threaded.length > 0 && (scope.kind === 'room' || scope.kind === 'direct') ? (
        <SegmentedControl
          label="Message order"
          value={chronological ? 'live' : 'threads'}
          options={[
            { value: 'live', label: 'Timeline' },
            { value: 'threads', label: 'Threads' },
          ]}
          onChange={(v) => setQueryParam('order', v === 'threads' ? 'threads' : '')}
        />
      ) : null}
      {threaded.length > 0 && scope.kind !== 'requests' ? (
        <SegmentedControl
          label="Show envelopes"
          value={needsOnly ? 'needs' : 'all'}
          options={[
            { value: 'all', label: 'All' },
            { value: 'needs', label: hasIdentity ? 'Needs answer' : 'Unanswered', count: waitingCount },
          ]}
          onChange={(v) => setQueryParam('filter', v === 'needs' ? 'needs' : '')}
        />
      ) : null}
      {activeRoom?.state === 'open' ? (
        <a className="ck-mini" href={`#/enrollment?room=${encodeURIComponent(activeRoom.name)}`}>Invite</a>
      ) : null}
      {activeRoom ? (
        <button type="button" className="ck-people" onClick={() => selectItem({ kind: 'room', name: activeRoom.name })}>
          {viewers.length > 0 ? (
            <span className="ck-stack" aria-hidden="true">
              {viewers.slice(0, 5).map((v, k) => (
                <span key={v.address} style={{ '--k': String(k) }}>
                  <Avatar
                    host={avatarHostOf(v.actorKind, idByAddr.get(v.address)?.host)}
                    letters={avatarLetters(v.alias, v.actorKind, idByAddr.get(v.address)?.host)}
                    small
                  />
                </span>
              ))}
            </span>
          ) : null}
          <span>{presence ?? 'Room details'}</span>
        </button>
      ) : null}
    </>
  );

  /* ---------- empty ---------- */
  const empty: EmptyStateProps = threadFilter
    ? {
        title: 'No envelopes in this thread',
        description: 'No loaded envelopes match this thread here.',
        action: (
          <Button size="sm" onClick={() => setQueryParam('thread', '')}>
            Show the whole conversation
          </Button>
        ),
      }
    : needsOnly
      ? {
          title: 'Nothing waits for an answer here',
          action: (
            <Button size="sm" onClick={() => setQueryParam('filter', '')}>
              Show all envelopes
            </Button>
          ),
        }
      : !hasIdentity && !wiretapConfigured
        ? {
            title: scope.kind === 'room' ? 'Room traffic is not visible' : 'No mailbox on this console',
            description: 'This passive bridge has no mailbox identity and no wiretap source. Set a wiretap source to watch rooms.',
            command: "AGENT_BUS_UI_WIRETAP=<path to the wiretap extension's NDJSON sink>",
          }
        : scope.kind === 'requests'
          ? { title: 'No open requests', description: 'Every request on this bus has an answer.' }
          : scope.kind === 'timeouts'
            ? { title: 'No timeouts', description: 'No request has run out of time.' }
            : {
                title: 'No envelopes here yet',
                description: 'Envelopes appear on the rail as agents and operators write.',
                command: 'agent-bus send <peer> PROGRESS "Subject" "Body"',
                action: (
                  <p className="help">
                    Press <Kbd>{IS_MAC ? '⌘ K' : 'Ctrl K'}</Kbd> to find a room, an agent or an envelope id.
                  </p>
                ),
              };

  /* ---------- rows ---------- */
  const selectedId = route.selection?.kind === 'env' ? route.selection.id : null;
  const canWrite = mode === 'operator';
  const envelopeRow = (env: EnvelopeRecord, index: number, reply: boolean, rootSubject: string | null, parentLabel: string | null) => {
    const sender = idByAddr.get(env.from);
    const canAck = canWrite && canOperatorAck(env, operator, selfIdentity);
    return (
      <Envelope
        key={env.id}
        envelope={env}
        displayName={labelOf(env)}
        host={sender?.host ?? null}
        leaseActive={sender?.active ?? false}
        reply={reply}
        index={index}
        selected={selectedId === env.id}
        highlighted={highlightedId === env.id}
        waiting={waitsForAnswer(env, openSet, answers)}
        answers={answers.get(env.id) ?? null}
        showHeld={env.held && !env.handled && isOwnMailboxEnvelope(env, mode, selfIdentity, operator)}
        rootSubject={rootSubject}
        parentLabel={parentLabel}
        canReply={canWrite && (activeRoom?.state ?? 'open') === 'open'}
        canAck={canAck}
        ackBusy={isBusy('ack', env.id)}
        onSelect={(id) => selectItem({ kind: 'env', id })}
        onReply={(id) => {
          replyTargetIdSignal.value = id;
        }}
        onAck={(id) => void runOperatorAction('ack', { id }, { success: 'Acknowledged.', failure: 'Could not acknowledge' })}
        onJumpParent={jumpTo}
      />
    );
  };

  /* ---------- composer ---------- */
  const replyEnv = replyTargetId ? envById.get(replyTargetId) ?? null : null;
  const roomArchived = activeRoom?.state === 'archived';
  const placeholder =
    scope.kind === 'room' ? `Send to #${scope.name}` : scope.kind === 'direct' ? `Send to ${introTitle}` : 'Write an envelope';
  const defaultTo = scope.kind === 'room' ? scope.name : scope.kind === 'direct' ? scope.peer : '';

  const handleSend = (payload: ComposerSubmitPayload) =>
    payload.kind === 'reply'
      ? runOperatorAction(
          'reply',
          { id: payload.replyTo, body: payload.body, marker: payload.marker },
          { failure: 'The reply was not sent' },
        )
      : runOperatorAction(
          'send',
          {
            to: payload.to,
            room: payload.room ?? undefined,
            marker: payload.marker,
            subject: payload.subject,
            body: payload.body,
            needs: payload.needs,
            ttl: payload.ttl || undefined,
          },
          { failure: 'The envelope was not sent' },
        );

  const composer = !canWrite ? (
    <p className="ck-readonly" role="note">
      <i className="led" aria-hidden="true" />
      Read only. This console can watch the bus but cannot send.
    </p>
  ) : roomArchived ? (
    <p className="ck-readonly" role="note">
      <i className="led" aria-hidden="true" />
      This room is archived. It takes no new envelopes.
    </p>
  ) : (
    <Composer
      scopeKey={scopeKey}
      placeholder={placeholder}
      defaultTo={defaultTo}
      room={scope.kind === 'room' ? scope.name : null}
      markers={snap?.protocol.head?.markers ?? []}
      draft={drafts[scopeKey] ?? EMPTY_DRAFT}
      replyingTo={
        replyEnv ? { envelope: replyEnv, displayName: labelOf(replyEnv), waiting: waitsForAnswer(replyEnv, openSet, answers) } : null
      }
      sentenceLimit={limitFromConfig ?? DEFAULT_SENTENCE_WORD_LIMIT}
      sentenceLimitFromConfig={limitFromConfig !== null}
      notices={notices}
      isMac={IS_MAC}
      onDraftChange={(d) => saveDraft(scopeKey, d)}
      onClearReply={() => {
        replyTargetIdSignal.value = null;
      }}
      onSubmit={handleSend}
    />
  );

  return (
    <ConversationTemplate
      header={
        <ViewHeader
          title={title}
          subtitle={subtitle}
          threadFilter={threadFilter || null}
          {...(threadFilter ? { onClearThread: () => setQueryParam('thread', '') } : {})}
          actions={headActions}
        />
      }
      feed={
        <Feed<EnvelopeThreadGroup, EnvelopeRecord>
          label={`Envelopes in ${introTitle}`}
          items={groups}
          getKey={(g) => g.root.id}
          getChildren={(g) => g.replies}
          getChildKey={(r) => r.id}
          scopeKey={`${scopeKey}:${threadFilter}:${needsOnly ? 'n' : ''}:${chronological}`}
          jumpTargetKey={jump.key}
          jumpNonce={jump.nonce}
          onHighlightKey={flash}
          status={status}
          error={loadError}
          onRetry={() => void refreshSnapshot()}
          empty={empty}
          intro={
            <div className="ck-intro">
              <h2>{introTitle}</h2>
              <p>{introText}</p>
            </div>
          }
          renderRow={(g, index) => {
            const env = g.root;
            const parent = env.replyTo ? envById.get(env.replyTo) : undefined;
            return envelopeRow(env, index, false, null, parent ? labelOf(parent) : null);
          }}
          renderChild={(reply, g, index) => {
            const parentId = g.parentOf.get(reply.id) ?? null;
            const parent = parentId && parentId !== g.root.id ? envById.get(parentId) ?? null : null;
            return envelopeRow(reply, index, true, g.root.subject, parent ? labelOf(parent) : null);
          }}
        />
      }
      composer={composer}
    />
  );
}
