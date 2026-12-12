import type { JSX } from 'preact';
import { roomAudience } from '../../server/attention';
import { previewMentions, type MentionMember } from '../domain/mentions';
import { MentionBody } from '../molecules/MentionBody';
import { AudiencePreview } from '../molecules/AudiencePreview';
import { useEffect, useRef, useState } from 'preact/hooks';
import { Marker } from '../atoms/Marker';
import { StatusLight } from '../atoms/StatusLight';
import { longestSentenceWords, priorityOf } from '../domain/selectors';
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
  readonly needs: 'none' | 'answer';
  readonly ttl: string;
  readonly responders?: readonly string[];
  readonly responderParent?: string | null;
}

export const EMPTY_DRAFT: ComposerDraftValue = {
  body: '',
  marker: null,
  to: null,
  subject: '',
  needs: 'none',
  ttl: '',
};

export type ComposerSubmitPayload =
  | {
      readonly kind: 'reply';
      readonly replyTo: string;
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
  const bodyRef = useRef<HTMLTextAreaElement>(null);
  const markerList = markers.length > 0 ? markers : FALLBACK_MARKERS;
  const marker = resolveComposerMarker(draft.marker, markers, replyingTo?.waiting ?? false);
  const replying = replyingTo !== null;
  const to = draft.to ?? defaultTo;

  useEffect(() => {
    setError(null);
  }, [scopeKey, replyingTo?.envelope.id]);

  useEffect(() => {
    if (replyingTo) bodyRef.current?.focus();
  }, [replyingTo?.envelope.id]);

  const update = (patch: Partial<ComposerDraftValue>): void => {
    onDraftChange({ ...draft, ...patch });
  };

  const text = draft.body;
  const trimmed = text.trim();
  const parent = replyingTo?.envelope;
  const audience = parent ? roomAudience(parent) : roomAudience({ room, to: to.trim() || defaultTo });
  const recipient = parent ? (parent.from === self ? parent.to : parent.from) : to.trim() || defaultTo;
  const canMention = audience && marker !== 'ACK' && marker !== 'TIMEOUT';
  const preview = previewMentions(canMention ? text : '', members);
  const responders = (draft.responderParent ?? null) === (parent?.id ?? null)
    ? (draft.responders ?? []).filter((addr) => preview.members.some((m) => m.address === addr))
    : [];
  const needs = responders.length ? 'answer' : replying ? 'none' : draft.needs;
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
    if (!trimmed || sending || problem) return;
    setSending(true);
    setError(null);
    const payload: ComposerSubmitPayload = replyingTo
      ? { kind: 'reply', replyTo: replyingTo.envelope.id, marker, body: text, ...attention }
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
      onDraftChange({ ...EMPTY_DRAFT, marker: draft.marker, to: draft.to });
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
            {replyingTo.waiting ? 'Answering' : 'Replying to'} <b>{replyingTo.displayName}</b>
          </span>
          <Marker marker={replyingTo.envelope.marker} priority={priorityOf(replyingTo.envelope)} />
          {replyNeeds === 'answer' && !replyingTo.envelope.responders?.length && !replyingTo.waiting ? <span className="ck-meta">already answered</span> : null}
          <button type="button" className="ck-mini" onClick={onClearReply}>
            Cancel reply
          </button>
        </p>
      ) : null}

      <div className="ck-box">
        <label className="sr-only" htmlFor="c-marker">
          Marker
        </label>
        <select
          className="ck-pickm"
          id="c-marker"
          name="marker"
          value={marker}
          onChange={(e) => update({ marker: (e.currentTarget as HTMLSelectElement).value })}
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
          disabled={!trimmed || sending || Boolean(problem)}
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
            <p className="ck-gap">A reply goes to its thread. To, Subject, Needs and TTL do not apply.</p>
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
                disabled={off || responders.length > 0}
                onChange={(e) =>
                  update({ needs: (e.currentTarget as HTMLSelectElement).value === 'answer' ? 'answer' : 'none' })
                }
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
