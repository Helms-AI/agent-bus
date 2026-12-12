import { isTransportRef, roomAudience } from '../../server/attention';
import { MentionText } from '../molecules/MentionText';
import type { JSX } from 'preact';
import { Button } from '../atoms/Button';
import { Marker } from '../atoms/Marker';
import { Time } from '../atoms/Time';
import { indexAnswers, plural, priorityOf, sameConversation } from '../domain/selectors';
import type { EnvelopeRecord, IdentityRecord } from '../domain/types';
import { ActorName } from '../molecules/ActorName';
import { CopyField } from '../molecules/CopyField';
import { Disclosure } from '../molecules/Disclosure';
import { KeyValueList, type KeyValueItem } from '../molecules/KeyValueList';

export interface EnvelopeDetailProps {
  readonly envelope: EnvelopeRecord;
  readonly envelopes?: readonly EnvelopeRecord[];
  readonly identities?: readonly IdentityRecord[];
  readonly self?: string | null;
  readonly displayName: string;
  readonly canReply?: boolean;
  readonly canAck?: boolean;
  readonly ackBusy?: boolean;
  readonly waiting?: boolean;
  readonly showDelivery?: boolean;
  readonly activeThreadFilter?: string | null;
  readonly onReply?: (id: string) => void;
  readonly onAck?: (id: string) => void;
  readonly onShowThread?: (thread: string) => void;
  readonly onSelectMessage?: (id: string) => void;
}

function references(refs: readonly string[]): JSX.Element | null {
  if (!refs.length) return null;
  return (
    <div className="ab-stack-v">
      {refs.map((ref, index) => (
        <CopyField key={index} value={ref} label={`Copy ref ${ref}`} truncate={28} />
      ))}
    </div>
  );
}

export function EnvelopeDetail({
  envelope,
  envelopes = [],
  identities = [],
  self = null,
  displayName,
  canReply = false,
  canAck = false,
  ackBusy = false,
  waiting = false,
  showDelivery = false,
  activeThreadFilter = null,
  onReply,
  onAck,
  onShowThread,
  onSelectMessage,
}: EnvelopeDetailProps): JSX.Element {
  const { to, thread, operator, protocol } = envelope;
  const room = roomAudience(envelope);
  const parent = envelope.replyTo && envelopes.find((candidate) =>
    candidate.id === envelope.replyTo && candidate.id !== envelope.id && sameConversation(candidate, envelope),
  );
  const answers = envelope.needs === 'answer' ? indexAnswers(envelopes).get(envelope.id) : undefined;
  const awaiting = envelope.awaiting ?? answers?.awaiting ?? envelope.responders;
  const expectedHere = !envelope.responders?.length || (self && awaiting?.includes(self));
  const showThread = thread && onShowThread && activeThreadFilter !== thread;
  const userRefs = envelope.refs.filter((ref) => !isTransportRef(ref));
  const transportRefs = envelope.refs.filter((ref) => isTransportRef(ref));
  const fields: KeyValueItem[] = Object.entries(envelope.fields).map(([term, value]) => ({ term, value, mono: true }));
  const context: KeyValueItem[] = [
    { term: 'Room', value: room ? `#${room}` : null },
    { term: 'To', value: room ? null : to },
    { term: 'Mentions', value: envelope.mentions?.join(', ') || null },
    { term: 'Replies requested from', value: envelope.responders?.join(', ') || null },
    { term: 'Waiting for', value: waiting ? awaiting?.join(', ') || null : null },
    {
      term: 'In reply to',
      value: parent ? (
        <span className="ab-inline-v">
          {parent.fromAlias || parent.from}
          {onSelectMessage ? (
            <button type="button" className="ck-mini" onClick={() => onSelectMessage(parent.id)}>
              {parent.needs === 'answer' ? 'View question' : 'View message'}
            </button>
          ) : null}
        </span>
      ) : envelope.replyTo ? 'Earlier message unavailable' : null,
    },
    {
      term: 'Replies',
      value: answers ? (
        <span className="ab-inline-v">
          {plural(answers.count, 'answer', 'answers')}
          {onSelectMessage ? (
            <button type="button" className="ck-mini" onClick={() => onSelectMessage(answers.latestId)}>
              Latest answer
            </button>
          ) : null}
        </span>
      ) : null,
    },
    {
      term: 'Request',
      value: envelope.timedOut ? 'Timed out'
        : !envelope.handled && envelope.needs === 'ack' ? 'Needs acknowledgment'
        : waiting ? (answers ? 'More replies due' : 'Needs answer') : null,
    },
    { term: 'Expires', value: envelope.expiresAt ? <Time iso={envelope.expiresAt} /> : null },
    {
      term: 'Delivery',
      value: showDelivery ? (envelope.handled ? 'Acknowledged' : envelope.held ? 'Held for quiet hours' : 'Pending') : null,
    },
  ];
  const technical: KeyValueItem[] = [
    { term: 'Message ID', value: <CopyField value={envelope.id} label="Copy envelope id" truncate={16} /> },
    { term: 'Sender', value: <CopyField value={envelope.from} label="Copy sender address" truncate={16} /> },
    {
      term: 'Operator',
      value: operator && operator.name && operator.name !== operator.handle ? `${operator.name} (@${operator.handle})` : null,
    },
    { term: 'Thread', value: thread ? <CopyField value={thread} label="Copy thread" truncate={16} /> : null },
    {
      term: 'Parent ID',
      value: envelope.replyTo ? <CopyField value={envelope.replyTo} label="Copy parent envelope id" truncate={16} /> : null,
    },
    { term: 'Needs', value: envelope.needs },
    { term: 'TTL', value: envelope.ttl !== null ? `${envelope.ttl}s` : null },
    { term: 'Protocol', value: protocol?.id && protocol.sequence > 0 ? `${protocol.id} seq ${protocol.sequence}` : null, mono: true },
    { term: 'Via', value: envelope.via.join(' → '), mono: true },
    { term: 'Transport refs', value: references(transportRefs) },
  ];

  return (
    <>
      <section className="ck-sec">
        <div className="ab-inline-v">
          <ActorName
            displayName={displayName || envelope.fromAlias || envelope.from}
            actorKind={envelope.actorKind}
            operator={operator}
            signatureState={envelope.signatureState}
            addressTitle={envelope.from}
            showSignature
          />
          <Time iso={envelope.ts} />
        </div>
        <h3 className="ck-sec-t ab-message-title">
          <Marker marker={envelope.marker} priority={priorityOf(envelope)} />
          <span>{envelope.subject || 'No subject'}</span>
        </h3>
        {envelope.body ? <p className="ck-text ab-message"><MentionText envelope={envelope} identities={identities} /></p> : null}
        <KeyValueList items={context} />
        {(canReply && onReply) || (canAck && onAck) || showThread ? (
          <div className="ab-inline-v">
            {canReply && onReply ? (
              <Button size="sm" variant="primary" onClick={() => onReply(envelope.id)}>
                {waiting && expectedHere ? 'Answer' : 'Reply'}
              </Button>
            ) : null}
            {canAck && onAck ? (
              <Button size="sm" loading={ackBusy} onClick={() => onAck(envelope.id)}>
                Ack
              </Button>
            ) : null}
            {showThread ? (
              <button type="button" className="ck-mini" onClick={() => onShowThread(thread)}>Show thread</button>
            ) : null}
          </div>
        ) : null}
        {userRefs.length > 0 ? (
          <Disclosure summary={`References · ${userRefs.length}`}>{references(userRefs)}</Disclosure>
        ) : null}
        <Disclosure summary="Technical details">
          <KeyValueList items={technical} />
          {fields.length > 0 ? (
            <>
              <h4 className="label">Fields</h4>
              <KeyValueList items={fields} />
            </>
          ) : null}
          <Disclosure summary="Raw JSON">
            <pre className="ab-json" tabIndex={0}>{JSON.stringify(envelope, null, 2)}</pre>
          </Disclosure>
        </Disclosure>
      </section>
    </>
  );
}
