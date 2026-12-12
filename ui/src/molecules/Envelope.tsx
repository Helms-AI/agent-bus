import { mailboxLabel } from '../domain/mentions';
import type { JSX } from 'preact';
import { isTransportRef } from '../../server/attention';
import { MentionText } from './MentionText';
import { useState } from 'preact/hooks';
import { Avatar } from '../atoms/Avatar';
import { Marker } from '../atoms/Marker';
import { StatusLight } from '../atoms/StatusLight';
import { Time } from '../atoms/Time';
import { avatarHostOf, avatarLetters, formatAbsoluteTime, plural, priorityOf, type AnswerSummary } from '../domain/selectors';
import type { EnvelopeRecord, IdentityRecord } from '../domain/types';

export interface EnvelopeProps {
  readonly envelope: EnvelopeRecord;
  readonly displayName: string;
  /** The sender's harness id from the roster, when the roster names it. */
  readonly host?: string | null;
  readonly leaseActive?: boolean;
  /** True for a reply drawn under its thread root. */
  readonly reply?: boolean;
  readonly index?: number;
  readonly selected: boolean;
  readonly highlighted?: boolean;
  /** The envelope waits for an answer (needs=answer and still open). */
  readonly waiting?: boolean;
  readonly expectedHere?: boolean;
  readonly identities?: readonly IdentityRecord[];
  readonly answers?: AnswerSummary | null;
  readonly showHeld?: boolean;
  /** The thread root's subject; a reply with the same subject does not repeat it. */
  readonly rootSubject?: string | null;
  /** Who or what this replies to, when that is not simply the thread root. */
  readonly parentLabel?: string | null;
  readonly canReply?: boolean;
  readonly canAck?: boolean;
  readonly ackBusy?: boolean;
  readonly onSelect: (id: string) => void;
  readonly onReply?: (id: string) => void;
  readonly onAck?: (id: string) => void;
  readonly onJumpParent?: (id: string) => void;
}

const INTERACTIVE = 'button, a, input, select, textarea, summary';

/**
 * One envelope on the bus rail: the sender's tile, who sent it, its marker and
 * time, then the subject and text. Replies sit indented under their root.
 */
export function Envelope({
  envelope,
  displayName,
  host = null,
  leaseActive = false,
  reply = false,
  index = 0,
  selected,
  highlighted = false,
  waiting = false,
  expectedHere = true,
  identities = [],
  answers = null,
  showHeld = false,
  rootSubject = null,
  parentLabel = null,
  canReply = false,
  canAck = false,
  ackBusy = false,
  onSelect,
  onReply,
  onAck,
  onJumpParent,
}: EnvelopeProps): JSX.Element {
  const [expanded, setExpanded] = useState(false);
  const pri = priorityOf(envelope);
  const refCount = envelope.refs.filter((ref) => !isTransportRef(ref)).length;
  const longBody = envelope.body.length > 320 || envelope.body.split('\n').length > 4;
  const expiresLabel = envelope.expiresAt ? formatAbsoluteTime(envelope.expiresAt) : '';

  const subject = envelope.subject.trim();
  const awaiting = envelope.awaiting ?? answers?.awaiting ?? envelope.responders;
  const answering = expectedHere && waiting;
  const showSubject =
    Boolean(subject) && !(rootSubject && subject.toLowerCase() === rootSubject.trim().toLowerCase());

  const classes = ['ck-row', reply ? 'ck-reply' : '', selected ? 'is-sel' : '', highlighted ? 'is-flash' : '']
    .filter(Boolean)
    .join(' ');

  const label = displayName || envelope.fromAlias;

  return (
    <li
      className={classes}
      data-timeline-key={envelope.id}
      data-pri={pri}
      data-needs={waiting ? '' : undefined}
      style={{ '--i': String(Math.min(index, 12)) }}
      onClick={(e) => {
        const target = e.target as HTMLElement | null;
        if (target?.closest(INTERACTIVE)) return;
        if (typeof window !== 'undefined' && window.getSelection()?.toString()) return;
        onSelect(envelope.id);
      }}
    >
      <Avatar
        host={avatarHostOf(envelope.actorKind, host)}
        letters={avatarLetters(label, envelope.actorKind, host)}
        small={reply}
        leaseActive={leaseActive}
      />
      <div className="ck-row-b">
        <p className="ck-row-h">
          <b className="ck-who">{label}</b>
          {envelope.actorKind === 'agent' && envelope.operator ? (
            <span className="ck-sess">for @{envelope.operator.handle}</span>
          ) : null}
          <Marker marker={envelope.marker} priority={pri} />
          {answers ? (
            <button
              type="button"
              className="ck-meta ab-link ab-answers"
              title="Go to the latest answer"
              onClick={() => onJumpParent?.(answers.latestId)}
            >
              {plural(answers.count, 'answer', 'answers')}
            </button>
          ) : null}
          {waiting ? (
            <span className="ck-needs" title={awaiting?.join(', ')}>
              <StatusLight state="live" />
              {awaiting?.length ? 'Waiting for ' + awaiting.map((name) => mailboxLabel(name, identities)).join(', ')
                : answers ? 'More replies due' : 'Needs answer'}
            </span>
          ) : envelope.needs === 'ack' && !envelope.handled ? (
            <span className="ck-needs">
              <StatusLight state="warn" />
              Needs ack
            </span>
          ) : null}
          {envelope.timedOut ? <span className="ck-meta ab-meta-fail">Timed out</span> : null}
          <Time iso={envelope.ts} />
          {envelope.replyTo && (parentLabel || !reply) ? (
            <button
              type="button"
              className="ck-meta ab-link ab-parent" aria-label={`Jump to parent message from ${parentLabel ?? envelope.replyTo}`}
              onClick={() => onJumpParent?.(envelope.replyTo!)}
            >
              ↳ <b>{parentLabel || envelope.replyTo.slice(0, 8)}</b>{!reply && !showSubject ? ' · ' + subject : ''}
            </button>
          ) : null}
        </p>
        {showSubject ? <p className="ck-subject">{subject}</p> : null}
        {envelope.body ? (
          <p className={longBody && !expanded ? 'ck-text is-clamped' : 'ck-text'}>
            <MentionText envelope={envelope} identities={identities} />
          </p>
        ) : null}
        {longBody || refCount > 0 || showHeld || expiresLabel ? (
          <div className="ck-row-f">
            {longBody ? (
              <button type="button" className="ck-mini" aria-expanded={expanded} onClick={() => setExpanded((v) => !v)}>
                {expanded ? 'Show less' : 'Show all'}
              </button>
            ) : null}
            {refCount > 0 ? <span className="ck-meta">{plural(refCount, 'ref', 'refs')}</span> : null}
            {showHeld ? <span className="ck-meta">Held for quiet hours</span> : null}
            {expiresLabel ? <span className="ck-meta">Expires {expiresLabel}</span> : null}
          </div>
        ) : null}
      </div>
      <div className="ck-row-tools" role="group" aria-label={`Actions for ${envelope.marker} from ${label}`}>
        {canReply ? (
          <button type="button" className={answering ? 'is-main' : undefined} onClick={() => onReply?.(envelope.id)}>
            {answering ? 'Answer' : 'Reply'}
          </button>
        ) : null}
        {canAck ? (
          <button type="button" disabled={ackBusy} aria-busy={ackBusy ? 'true' : undefined} onClick={() => onAck?.(envelope.id)}>
            Ack
          </button>
        ) : null}
        <button type="button" aria-pressed={selected ? 'true' : 'false'} onClick={() => onSelect(envelope.id)}>
          Details
        </button>
      </div>
    </li>
  );
}
