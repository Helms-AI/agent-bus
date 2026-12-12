import type { JSX } from 'preact';
import { roomAudience } from '../../server/attention';
import { previewMentions, type MentionMember } from '../domain/mentions';
import { MentionBody } from '../molecules/MentionBody';
import { AudiencePreview } from '../molecules/AudiencePreview';
import { useEffect, useRef, useState } from 'preact/hooks';
import { Marker } from '../atoms/Marker';
import { StatusLight } from '../atoms/StatusLight';
import { formatAbsoluteTime, longestSentenceWords, priorityOf } from '../domain/selectors';
import type { EnvelopeRecord, EnvelopeNeeds } from '../domain/types';
import { Disclosure } from '../molecules/Disclosure';

/** What the composer holds for one place. Kept per room so moving away keeps the text. */
export interface ComposerDraftValue {
  readonly body: string;
  /** null means "not chosen yet": the composer picks a marker that exists on the bus. */
  readonly marker: string | null;
  /** null means "the place's own address". */
  readonly to: string | null;
  readonly subject: string;
  /** null follows the marker default. The operator can explicitly request no answer. */
  readonly needs: 'none' | 'answer' | null;
  readonly ttl: string;
  readonly responders?: readonly string[];
  readonly responderParent?: string | null;
}

export const EMPTY_DRAFT: ComposerDraftValue = {
  body: '',
  marker: null,
  to: null,
  subject: '',
  needs: null,
  ttl: '',
};

export type ComposerSubmitPayload =
  | {
      readonly kind: 'reply';
      readonly replyTo: string;
      readonly needs?: 'answer';
      readonly marker: string;
      readonly body: string;
      readonly responders?: readonly string[];
    }
  | {
      readonly kind: 'send';
      readonly to: string;
      readonly room: string | null;
      readonly marker: string;
      readonly subject: string;
      readonly body: string;
      readonly responders?: readonly string[];
      readonly needs: 'none' | 'answer';
      readonly ttl: string;
    };

export interface ComposerOutcome {
  readonly ok: boolean;
  readonly error: string | null;
}

export interface ComposerReplyTarget {
  readonly envelope: EnvelopeRecord;
  readonly displayName: string;
  readonly waiting: boolean;
}

interface ReplyMarker {
  readonly parentId: string;
  readonly marker: string;
  readonly needs?: 'answer' | 'none';
}

export interface ComposerProps {
  /** Changes when the place changes; the composer then shows that place's draft. */
  readonly scopeKey: string;
  readonly destination?: string;
  readonly placeholder: string;
  readonly defaultTo: string;
  readonly room: string | null;
  readonly markers: readonly string[];
  readonly members?: readonly MentionMember[];
  readonly self?: string | null;
  readonly draft: ComposerDraftValue;
  readonly replyingTo: ComposerReplyTarget | null;
  readonly answerTargets?: readonly ComposerReplyTarget[];
  readonly onAttachAnswer?: (id: string) => void;
  readonly sentenceLimit: number;
  /** True when the limit was read from this bus's config, false when it is the bus default. */
  readonly sentenceLimitFromConfig: boolean;
  readonly notices?: readonly string[];
  readonly isMac?: boolean;
  readonly onDraftChange: (draft: ComposerDraftValue) => void;
  readonly onClearReply: () => void;
  readonly onSubmit: (payload: ComposerSubmitPayload) => Promise<ComposerOutcome>;
}

const FALLBACK_MARKERS = ['PROGRESS', 'QUESTION', 'ANSWER', 'HANDOFF'] as const;

/** The marker the composer starts with: what the writer chose, else a sensible one that exists on this bus. */
export function resolveComposerMarker(
  chosen: string | null,
  markers: readonly string[],
  replyWaiting: boolean,
): string {
  const list = markers.length > 0 ? markers : FALLBACK_MARKERS;
  if (chosen && list.includes(chosen)) return chosen;
  if (replyWaiting && list.includes('ANSWER')) return 'ANSWER';
  if (list.includes('PROGRESS')) return 'PROGRESS';
  return list[0]!;
}

/**
 * Writes an envelope. It starts with the marker, because the marker says what
 * the envelope is for. It counts the longest sentence against the bus's limit.
 * A reply goes to its thread, so the fields a reply cannot carry are switched
 * off, with the reason in words.
 */
export function Composer({
  scopeKey,
  destination = '',
  placeholder,
  defaultTo,
  room,
  markers,
  members = [],
  self = null,
  draft,
  replyingTo,
  answerTargets = [],
  onAttachAnswer,
  sentenceLimit,
  sentenceLimitFromConfig,
  notices = [],
  isMac = false,
  onDraftChange,
  onClearReply,
  onSubmit,
}: ComposerProps): JSX.Element {
  const [sending, setSending] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [replyMarker, setReplyMarker] = useState<ReplyMarker | null>(null);
  const bodyRef = useRef<HTMLTextAreaElement>(null);
  const markerList = markers.length > 0 ? markers : FALLBACK_MARKERS;
  const parent = replyingTo?.envelope;
  const answering = Boolean(replyingTo?.waiting && parent?.needs === 'answer');
  const chosen = parent && replyMarker?.parentId === parent.id
    ? replyMarker.marker
    : answering ? null : draft.marker;
  const marker = resolveComposerMarker(chosen, markers, answering);
  const replying = replyingTo !== null;
  const detached = !replying && marker === 'ANSWER';
  const to = draft.to ?? defaultTo;

  useEffect(() => {
    setError(null);
    // A live update can change waiting while the operator is still typing.
    // Keep the chosen reply marker stable until they switch targets.
    setReplyMarker(parent ? { parentId: parent.id, marker } : null);
  }, [scopeKey, parent?.id]);

  useEffect(() => {
    if (replyingTo) bodyRef.current?.focus();
  }, [replyingTo?.envelope.id]);

  const update = (patch: Partial<ComposerDraftValue>): void => {
    onDraftChange({ ...draft, ...patch });
  };

  const text = draft.body;
  const trimmed = text.trim();
  const audience = parent ? roomAudience(parent) : roomAudience({ room, to: to.trim() || defaultTo });
  const recipient = parent ? (parent.from === self ? parent.to : parent.from) : to.trim() || defaultTo;
  const canMention = audience && marker !== 'ACK' && marker !== 'TIMEOUT';
  const preview = previewMentions(canMention ? text : '', members);
  const responders = (draft.responderParent ?? null) === (parent?.id ?? null)
    ? (draft.responders ?? []).filter((addr) => preview.members.some((m) => m.address === addr))
    : [];
  const followUp = replying && marker === 'QUESTION';
  const requested = parent ? (replyMarker?.parentId === parent.id ? replyMarker.needs : null) : draft.needs;
  const needs = responders.length ? 'answer' : requested ?? (marker === 'QUESTION' ? 'answer' : 'none');
  const problem = preview.problem ?? (needs === 'answer' && preview.members.length && !responders.length
    ? 'Choose who should reply or change Needs to none.' : null);
  const attention = responders.length ? { responders } : {};
  const longest = longestSentenceWords(text);
  const over = longest > sentenceLimit;
  const limitWord = sentenceLimitFromConfig ? `${sentenceLimit}` : `${sentenceLimit} (the bus default)`;
  const plainLine = !trimmed
    ? `Plain language: keep each sentence to ${limitWord} words.`
    : over
      ? `Longest sentence: ${longest} words. The bus accepts ${limitWord}.`
      : `Longest sentence: ${longest} of ${sentenceLimit} words.`;

  const handleSend = async (): Promise<void> => {
    if (!trimmed || sending || problem || detached) return;
    setSending(true);
    setError(null);
    const payload: ComposerSubmitPayload = replyingTo
      ? { kind: 'reply', replyTo: replyingTo.envelope.id, marker, body: text, ...attention,
          ...(followUp && needs === 'answer' ? { needs } : {}) }
      : {
          kind: 'send',
          to: to.trim() || defaultTo,
          room,
          marker,
          subject: draft.subject.trim() || 'Update',
          body: text,
          needs,
          ...attention,
          ttl: draft.ttl.trim(),
        };
    const outcome = await onSubmit(payload);
    setSending(false);
    if (outcome.ok) {
      // A linked answer must not leave a new, unlinked ANSWER queued up.
      const nextMarker = replying && draft.marker === 'ANSWER' ? null : draft.marker;
      onDraftChange({ ...EMPTY_DRAFT, marker: nextMarker, to: draft.to });
      if (replyingTo) onClearReply();
      bodyRef.current?.focus();
    } else {
      setError(outcome.error ?? 'The bus did not accept the envelope.');
    }
  };

  const off = replying;
  const replyNeeds: EnvelopeNeeds | null = replyingTo ? replyingTo.envelope.needs : null;

  return (
    <form
      className="ck-composer"
      aria-label="Send envelope"
      noValidate
      onSubmit={(e) => {
        e.preventDefault();
        void handleSend();
      }}
    >
      {replyingTo ? (
        <p className="ck-replying">
          <span>
            {marker === 'ANSWER' && replyNeeds === 'answer' ? 'Answering' : 'Replying to'} <b>{replyingTo.displayName}</b>
          </span>
          <Marker marker={replyingTo.envelope.marker} priority={priorityOf(replyingTo.envelope)} />
          {marker === 'ANSWER' && (
            <span className="ck-meta">{(replyingTo.envelope.body.trim() || replyingTo.envelope.subject).slice(0, 80)}</span>
          )}
          {replyNeeds === 'answer' && replyingTo.envelope.timedOut ? <span className="ck-meta">Timed out</span> : null}
          <button type="button" className="ck-mini" onClick={onClearReply}>
            Cancel reply
          </button>
        </p>
      ) : null}

      {detached && (
        <div className="ab-notice">
          <p id="c-answer-hint" role="status">
            This answer is unlinked. {onAttachAnswer && answerTargets.length > 0
              ? 'Choose a question below to attach your reply.'
              : 'Use Answer on a question to attach your reply.'}
          </p>
          {onAttachAnswer && answerTargets.length > 0 && (
            <div className="field">
              <label htmlFor="c-question">Attach to question</label>
              <select
                id="c-question"
                className="input sm"
                aria-describedby="c-answer-hint"
                value=""
                onChange={(event) => {
                  const id = event.currentTarget.value;
                  if (answerTargets.some((target) => target.envelope.id === id)) onAttachAnswer(id);
                }}
              >
                <option value="">Choose a question</option>
                {answerTargets.map(({ envelope, displayName }) => (
                  <option key={envelope.id} value={envelope.id}>
                    {displayName} · {formatAbsoluteTime(envelope.ts)} · {(envelope.body.trim() || envelope.subject).slice(0, 80)}
                  </option>
                ))}
              </select>
            </div>
          )}
        </div>
      )}

      <div className="ck-box">
        <label className="sr-only" htmlFor="c-marker">
          Marker
        </label>
        <select
          className="ck-pickm"
          id="c-marker"
          name="marker"
          aria-describedby={detached ? 'c-answer-hint' : undefined}
          value={marker}
          onChange={(event) => {
            const selected = event.currentTarget.value;
            if (parent) setReplyMarker({ parentId: parent.id, marker: selected });
            else update({ marker: selected });
          }}
        >
          {markerList.map((m) => (
            <option key={m} value={m}>
              {m}
            </option>
          ))}
        </select>
        <MentionBody
          key={scopeKey + ':' + (parent?.id ?? '')}
          input={bodyRef}
          value={text}
          placeholder={canMention ? placeholder + ' · @ to mention' : placeholder}
          invalid={Boolean(error || problem)}
          members={canMention ? members : []}
          onChange={(body) => {
            const targets = previewMentions(body, members);
            update({
              body,
              ...(targets.problem ? {} : { responders: draft.responders?.filter((addr) => targets.members.some((m) => m.address === addr)) ?? [] }),
            });
          }}
          onSend={() => void handleSend()}
        />
        <button
          className="btn primary sm ck-send"
          type="submit"
          disabled={!trimmed || sending || Boolean(problem) || detached}
          aria-describedby={detached ? 'c-answer-hint' : undefined}
          aria-busy={sending ? 'true' : undefined}
        >
          {sending ? 'Sending' : 'Send'}{' '}
          <span className="kw" aria-hidden="true">{isMac ? "⌘ ↵" : "Ctrl ↵"}</span>
        </button>
      </div>

      {(audience || recipient) && (
        <AudiencePreview
          destination={destination}
          room={audience}
          to={recipient}
          alerts={preview.members}
          responders={responders}
          requiresAnswer={needs === 'answer'}
          problem={problem}
          onToggle={(address) => update({
            responders: responders.includes(address) ? responders.filter((a) => a !== address) : [...responders, address],
            responderParent: parent?.id ?? null,
          })}
        />
      )}

      {error ? (
        <p className="help err ab-send-err" role="alert">
          {error} Your text is still here.
        </p>
      ) : null}
      {notices.length > 0 ? (
        <div className="ab-notice" role="status">
          {notices.map((line, idx) => (
            <p key={idx}>{line}</p>
          ))}
        </div>
      ) : null}

      <div className="ck-foot">
        <p className="ck-plain" id="c-plain" data-state={!trimmed ? undefined : over ? 'warn' : 'ok'}>
          <StatusLight state={!trimmed ? 'idle' : over ? 'warn' : 'ok'} />
          <span>{plainLine}</span>
        </p>
        <Disclosure summary="Envelope options" className="ck-opts">
          {replying ? (
            <p className="ck-gap">{followUp
              ? 'This question stays in the thread. Choose whether it needs an answer.'
              : 'A reply goes to its thread. To, Subject, Needs and TTL do not apply.'}</p>
          ) : null}
          <div className="ck-opts-g">
            <div className="field">
              <label htmlFor="c-to">To</label>
              <input
                className="input sm"
                id="c-to"
                name="to"
                autoComplete="off"
                value={replying ? replyingTo!.displayName : to}
                disabled={off}
                onInput={(e) => update({ to: (e.currentTarget as HTMLInputElement).value })}
              />
            </div>
            <div className="field">
              <label htmlFor="c-subject">Subject</label>
              <input
                className="input sm"
                id="c-subject"
                name="subject"
                autoComplete="off"
                placeholder="Short summary"
                value={replying ? '' : draft.subject}
                disabled={off}
                onInput={(e) => update({ subject: (e.currentTarget as HTMLInputElement).value })}
              />
            </div>
            <div className="field">
              <label htmlFor="c-needs">Needs</label>
              <select
                className="input sm"
                id="c-needs"
                name="needs"
                value={needs}
                disabled={(off && !followUp) || responders.length > 0}
                onChange={(e) => {
                  const needs = e.currentTarget.value === 'answer' ? 'answer' : 'none';
                  if (parent) setReplyMarker({ parentId: parent.id, marker, needs });
                  else update({ needs });
                }}
              >
                <option value="none">none</option>
                <option value="answer">answer</option>
              </select>
            </div>
            <div className="field">
              <label htmlFor="c-ttl">TTL (seconds)</label>
              <input
                className="input sm"
                id="c-ttl"
                name="ttl"
                inputMode="numeric"
                autoComplete="off"
                placeholder="Optional"
                value={replying ? '' : draft.ttl}
                disabled={off}
                onInput={(e) => update({ ttl: (e.currentTarget as HTMLInputElement).value })}
              />
            </div>
          </div>
        </Disclosure>
      </div>
    </form>
  );
}
