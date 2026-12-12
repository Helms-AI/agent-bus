import type { ComponentChildren, JSX } from 'preact';
import { mentionTokens } from '../domain/mentions';
import type { EnvelopeRecord, IdentityRecord } from '../domain/types';

export interface MentionTextProps {
  readonly envelope: EnvelopeRecord;
  readonly identities: readonly IdentityRecord[];
}

/** The body supplies positions only. Never derive personal attention from text. */
export function MentionText({ envelope, identities }: MentionTextProps): JSX.Element {
  const { body, mentions } = envelope;
  if (!mentions?.length) return <>{body}</>;
  const names = new Set(mentions.map((address) => address.toLowerCase()));
  for (const identity of identities) {
    if (!mentions.includes(identity.mailbox ?? identity.address)) continue;
    if (identity.actorKind === 'operator') {
      if (identity.operator) {
        names.add(identity.operator.handle.toLowerCase());
        if (envelope.actorKind === 'agent' && identity.operator.handle === envelope.operator?.handle) names.add('operator');
      }
    } else {
      names.add(identity.alias.toLowerCase());
      if (identity.agentName) names.add(identity.agentName.toLowerCase());
    }
  }
  const parts: ComponentChildren[] = [];
  let start = 0;
  for (const token of mentionTokens(body)) {
    if (!token.name || !names.has(token.name.toLowerCase())) continue;
    parts.push(body.slice(start, token.start), <mark key={token.start} className="ab-mention">{body.slice(token.start, token.end)}</mark>);
    start = token.end;
  }
  return <>{parts}{body.slice(start)}</>;
}
