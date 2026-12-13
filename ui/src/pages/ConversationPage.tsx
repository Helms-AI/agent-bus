import { BusApiClient } from '../api/client';
import { destinationName, namespaceHref } from '../domain/namespaces';
import { mentionReads } from '../state/mentionReads';
import { roomAudience } from '../../server/attention';
import { mentionMembers } from '../domain/mentions';
import type { ComponentChildren, JSX } from 'preact';
import { useEffect, useRef, useState } from 'preact/hooks';
import { Avatar } from '../atoms/Avatar';
import { Button } from '../atoms/Button';
import { Icon } from '../atoms/Icon';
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
  remainingResponders,
  scopeKeyOf,
  sameConversation,
  waitsForAnswer,
  type EnvelopeThreadGroup,
} from '../domain/selectors';
import type { EnvelopeRecord, IdentityRecord } from '../domain/types';
import { Envelope } from '../molecules/Envelope';
import type { EmptyStateProps } from '../molecules/EmptyState';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { StateLine } from '../molecules/StateLine';
import { ViewHeader } from '../molecules/ViewHeader';
import { Composer, EMPTY_DRAFT, type ComposerOutcome, type ComposerSubmitPayload } from '../organisms/Composer';
import { Feed } from '../organisms/Feed';
import {
  actingOperatorSignal,
  clearDraft,
  composerNoticesSignal,
  draftsSignal,
  ensureSentenceLimit,
  isBusy,
  loadErrorSignal,
  loadStatusSignal,
  messageJumpSignal,
  modeSignal,
  refreshSnapshot,
  openMessageThread,
  pushToast,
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

interface PendingSubmission {
  readonly id: string;
  readonly intent: string;
}

// Retry keys live as long as the draft, including through a namespace switch.
// A new intent or a confirmed submission replaces its key.
const submissions = new Map<string, PendingSubmission>();

const IS_MAC = typeof navigator !== 'undefined' && /Mac|iP(hone|ad|od)/.test(navigator.platform || navigator.userAgent);

/** The inbox, open requests, timeouts, a room or a direct line: envelopes on the bus rail and a composer. */

export function ConversationPage(): JSX.Element {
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
  const hasIdentity = mode === 'operator' && Boolean(selfIdentity);
  const wiretapConfigured = snap?.wiretapConfigured ?? false;
  const openSet = new Set(openRequestIds);

  const idByAddr = new Map<string, IdentityRecord>(identities.map((i) => [i.address, i]));
  const scope = route.trace;
  const destination = snap ? destinationName(snap.status) : '';
  const scopeKey = JSON.stringify([snap?.status.connectionId, snap?.status.namespace, selfIdentity, scopeKeyOf(scope)]);
  const threadFilter = route.params['thread'] ?? '';
  const needsOnly = route.params['filter'] === 'needs';

  const chronological = route.params['order'] !== 'threads';
  const answers = indexAnswers(envelopes);
  const questionByAnswer = new Map<string, string>();
  for (const [questionId, summary] of answers) {
    for (const answerId of summary.answerIds ?? []) questionByAnswer.set(answerId, questionId);
  }
  const scoped = filterEnvelopesByScope(envelopes, scope, openRequestIds, timeoutIds, selfIdentity);
  const senderFilter = scope.kind === 'room' ? route.params['from'] ?? '' : '';
  const bySender = senderFilter ? scoped.filter((e) => e.from === senderFilter) : scoped;
  const threaded = threadFilter ? bySender.filter((e) => e.thread === threadFilter) : bySender;
  const waitingCount = threaded.filter((e) => waitsForAnswer(e, openSet, answers)).length;
  const visible = needsOnly ? threaded.filter((e) => waitsForAnswer(e, openSet, answers)) : threaded;
  const groups = groupThreads(visible, { activeThread: threadFilter, chronological });
  const envById = new Map(envelopes.map((e) => [e.id, e]));

  const actorLabels = buildActorDisplayMap(
    scoped.map((e) => {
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
  const recorded=useRef(new Set<string>());
  const readOpened=(id:string):void=>{
    const env=envById.get(id);
    const connection=snap?.status.connectionId;
    if(!snap || !connection || !env || mode!=='operator' || !snap.status.identity || !env.body ||
      env.from===snap.status.identity || !env.room || (env.to!==env.room && env.to!=='room:'+env.room) ||
      env.held || env.handled || env.signatureState!=='verified' || document.visibilityState==='hidden')return;
    const key=JSON.stringify([connection,snap.status.identity,id]);
    if(recorded.current.has(key))return;
    recorded.current.add(key);
    void new BusApiClient('.',connection).seen(id).catch(()=>{recorded.current.delete(key);});
  };
  const flash = (id: string | null): void => {
    if (highlightTimer.current !== null) window.clearTimeout(highlightTimer.current);
    setHighlightedId(id);
    if (id) {mentionReads.read(snap, id);readOpened(id);}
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
    else if (envById.has(id)) openMessageThread(id);
    else selectItem({ kind: 'env', id });
  };

  const visitAnswer = (id: string): void => {
    if (chronological && !threadFilter) openMessageThread(id);
    else jumpTo(id);
  };

  const messageJump = messageJumpSignal.value;
  useEffect(() => {
    if (!messageJump || !snap?.ready || !snap.connected) return;
    messageJumpSignal.value = null;
    jumpTo(messageJump);
    document.querySelector<HTMLElement>('.ck-feed')?.focus({ preventScroll: true });
  }, [messageJump, snap?.ready, snap?.connected]);

  const activeRoom = scope.kind === 'room' ? rooms.find((r) => r.name === scope.name) ?? null : null;
  const directIdentity =
    scope.kind === 'direct'
      ? idByAddr.get(scope.peer) ?? identities.find((i) => i.alias === scope.peer || i.agentName === scope.peer) ?? null
      : null;

  /* ---------- head ---------- */
  let title: ComponentChildren = 'Inbox';
  let subtitle: ComponentChildren = null;
  let introTitle = 'Inbox';
  if (scope.kind === 'requests') {
    title = introTitle = 'Open requests';
    subtitle = plural(scoped.length, 'request waits', 'requests wait');
  } else if (scope.kind === 'timeouts') {
    title = introTitle = 'Timeouts';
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
    subtitle = [destination, activeRoom?.state === 'archived' ? 'Archived room' : activeRoom?.purpose].filter(Boolean).join(' · ');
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
  const showOrder = !threadFilter && scoped.length > 0 && (scope.kind === 'room' || scope.kind === 'direct');
  const showWaiting = needsOnly || (waitingCount > 0 && scope.kind !== 'requests');
  const toolbar = (showOrder || showWaiting || senderFilter || threadFilter) && (
    <div className="ab-feed-toolbar">
      {showOrder && (
        <SegmentedControl
          label="Message order"
          value={chronological ? 'live' : 'threads'}
          options={[
            { value: 'live', label: 'Timeline' },
            { value: 'threads', label: 'Threads' },
          ]}
          onChange={(v) => setQueryParam('order', v === 'threads' ? 'threads' : '')}
        />
      )}
      {threadFilter && (
        <button className="ck-mini ab-filter" type="button" onClick={() => setQueryParam('thread', '')}>
          <span>Thread · {threaded[0]?.subject || threadFilter}</span><Icon name="close" />
        </button>
      )}
      {senderFilter && (
        <button className="ck-mini ab-filter" type="button" onClick={() => setQueryParam('from', '')}>
          <span>From {actorLabels.get(senderFilter) ?? senderFilter}</span><Icon name="close" />
        </button>
      )}
      {showWaiting && (
        <button className="ck-mini ab-waiting" type="button" aria-pressed={needsOnly}
          onClick={() => setQueryParam('filter', needsOnly ? '' : 'needs')}>
          <Icon name="requests" />Waiting {waitingCount}
        </button>
      )}
    </div>
  );
  const headActions = activeRoom && (
    <>
      <button type="button" className="ck-people" aria-label={presence ?? 'Room details'} onClick={() => selectItem({ kind: 'room', name: activeRoom.name })}>
        <Icon name="people" />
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
      {activeRoom.state === 'open' && (
        <a className="ck-mini ab-add" href={namespaceHref(`#/enrollment?room=${encodeURIComponent(activeRoom.name)}`, route.connectionId)}>
          <Icon name="invite" />Invite
        </a>
      )}
    </>
  );

  /* ---------- empty ---------- */
  const empty: EmptyStateProps = senderFilter && !bySender.length
    ? {
        title: 'No messages from this sender',
        action: <Button size="sm" onClick={() => setQueryParam('from', '')}>Show all senders</Button>,
      }
    : threadFilter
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
  useEffect(() => {
    if (selectedId) {mentionReads.read(snap, selectedId);readOpened(selectedId);}
  }, [selectedId, snap]);
  const canWrite = mode === 'operator';
  const expectedHere = (env: EnvelopeRecord): boolean => env.from !== selfIdentity &&
    (!env.responders?.length || (selfIdentity !== null && remainingResponders(env, answers).includes(selfIdentity)));
  const envelopeRow = (env: EnvelopeRecord, index: number, reply: boolean, rootSubject: string | null, parentLabel: string | null) => {
    const sender = idByAddr.get(env.from);
    const questionId = questionByAnswer.get(env.id);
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
        messages={envById}
        question={questionId ? envById.get(questionId) ?? null : null}
        previewAnswer={Boolean(senderFilter) || (chronological && !threadFilter)}
        onAnswer={visitAnswer}
        onThread={threadFilter ? undefined : () => openMessageThread(env.id)}
        expectedHere={expectedHere(env)}
        identities={identities}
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
  const replyKey = (id: string): string => JSON.stringify([scopeKey, 'reply', id]);
  const draftKey = replyEnv ? replyKey(replyEnv.id) : scopeKey;
  const attachAnswer = (id: string): void => {
    // Only this explicit selection moves unlinked text into a reply draft.
    // An existing private reply must never reappear in the room composer.
    const draft = drafts[scopeKey];
    const key = replyKey(id);
    if (draft && !drafts[key]?.body) {
      saveDraft(key, { ...EMPTY_DRAFT, marker: 'ANSWER', body: draft.body });
      clearDraft(scopeKey);
    } else if (draft?.body) {
      pushToast('This question already has a draft. Your unlinked text stays in the composer when you cancel the reply.');
    }
    replyTargetIdSignal.value = id;
  };
  const targetRoom = replyEnv ? rooms.find((r) => r.name === roomAudience(replyEnv)) ?? null : activeRoom;
  const roomArchived = targetRoom?.state === 'archived';
  const placeholder =
    scope.kind === 'room' ? `Send to #${scope.name}` : scope.kind === 'direct' ? `Send to ${introTitle}` : 'Write an envelope';
  const defaultTo = scope.kind === 'room' ? scope.name : scope.kind === 'direct' ? scope.peer : '';

  const handleSend = async (payload: ComposerSubmitPayload): Promise<ComposerOutcome> => {
    // Keep the ID when a response was lost. A changed intent or a completed
    // submission starts a new message, even if the text happens to match.
    if (snapshotSignal.value?.status.connectionId !== snap?.status.connectionId ||
      snapshotSignal.value?.status.identity !== selfIdentity) {
      return { ok: false, error: 'The active mailbox changed.' };
    }
    const intent = JSON.stringify(payload);
    let pending = submissions.get(draftKey);
    if (pending?.intent !== intent) {
      const id = Array.from(crypto.getRandomValues(new Uint8Array(16)), (n) => n.toString(16).padStart(2, '0')).join('');
      pending = { intent, id };
      submissions.set(draftKey, pending);
    }
    const submissionId = pending.id;
    const result = payload.kind === 'reply'
      ? await runOperatorAction(
          'reply',
          { id: payload.replyTo, body: payload.body, marker: payload.marker, needs: payload.needs,
            responders: payload.responders, submissionId },
          { failure: 'The reply was not sent' },
        )
      : await runOperatorAction(
          'send',
          {
            submissionId,
            to: payload.to,
            room: payload.room ?? undefined,
            marker: payload.marker,
            subject: payload.subject,
            body: payload.body,
            needs: payload.needs,
            responders: payload.responders,
            ttl: payload.ttl || undefined,
          },
          { failure: 'The envelope was not sent' },
        );
    if (result.ok && submissions.get(draftKey)?.id === submissionId) submissions.delete(draftKey);
    return result;
  };

  const composer = !canWrite ? null : roomArchived ? (
    <p className="ck-readonly" role="note">
      <i className="led" aria-hidden="true" />
      This room is archived. It takes no new envelopes.
    </p>
  ) : (
    <Composer
      key={draftKey}
      scopeKey={draftKey}
      destination={destination}
      placeholder={placeholder}
      defaultTo={defaultTo}
      room={scope.kind === 'room' ? scope.name : null}
      markers={snap?.protocol.head?.markers ?? []}
      members={mentionMembers(targetRoom, identities, selfIdentity)}
      self={selfIdentity}
      draft={drafts[draftKey] ?? EMPTY_DRAFT}
      answerTargets={scoped
        .filter((env) => (!threadFilter || env.thread === threadFilter)
          && expectedHere(env) && waitsForAnswer(env, openSet, answers))
        .map((env) => ({ envelope: env, displayName: labelOf(env), waiting: true }))}
      onAttachAnswer={attachAnswer}
      replyingTo={
        replyEnv ? { envelope: replyEnv, displayName: labelOf(replyEnv), waiting: expectedHere(replyEnv) && waitsForAnswer(replyEnv, openSet, answers) } : null
      }
      sentenceLimit={limitFromConfig ?? DEFAULT_SENTENCE_WORD_LIMIT}
      sentenceLimitFromConfig={limitFromConfig !== null}
      notices={notices}
      isMac={IS_MAC}
      onDraftChange={(d) => saveDraft(draftKey, d)}
      onClearReply={() => {
        replyTargetIdSignal.value = null;
      }}
      onSubmit={handleSend}
    />
  );

  return (
    <ConversationTemplate
      header={
        <>
          <ViewHeader title={title} subtitle={subtitle} actions={headActions} />
          {toolbar}
        </>
      }
      feed={
        <Feed<EnvelopeThreadGroup, EnvelopeRecord>
          label={`Envelopes in ${introTitle}`}
          items={groups}
          getKey={(g) => g.root.id}
          getChildren={(g) => g.replies}
          getChildKey={(r) => r.id}
          scopeKey={`${scopeKey}:${senderFilter}:${threadFilter}:${needsOnly ? 'n' : ''}:${chronological}`}
          jumpTargetKey={jump.key}
          jumpNonce={jump.nonce}
          onHighlightKey={flash}
          status={status}
          error={loadError}
          onRetry={() => void refreshSnapshot()}
          empty={empty}
          renderRow={(g, index) => {
            const env = g.root;
            const candidate = env.replyTo ? envById.get(env.replyTo) : undefined;
            const parent = candidate && sameConversation(candidate, env) ? candidate : undefined;
            return envelopeRow(env, index, false, parent?.subject ?? null, parent ? labelOf(parent) : null);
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
