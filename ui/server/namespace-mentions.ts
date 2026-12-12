import { indexAnswers, waitsForResponder, type AnswerIndex } from './answers.js';
import { roomAudience } from './attention.js';
import type { UiSnapshot } from './types.js';

export interface NamespaceMention {
  readonly id: string;
  readonly room: string;
  readonly from: string;
  readonly ts: string;
  readonly requested: boolean;
  readonly waiting?: boolean;
}

type MentionSnapshot = Pick<UiSnapshot, 'status' | 'mode' | 'envelopes'>;

/** Apply the same privacy and reply rules to the active feed and directory.
 * Only the browser knows whether this operator has opened a message. */
export function namespaceMentions(snapshot: MentionSnapshot): readonly NamespaceMention[] {
  const { identity } = snapshot.status;
  if (snapshot.mode !== 'operator' || !identity) return [];
  const mentions: NamespaceMention[] = [];
  let answers: AnswerIndex | undefined;
  for (const env of snapshot.envelopes) {
    const room = roomAudience(env);
    if (!room || !env.mentioned || !env.mentions?.includes(identity) || env.signatureState !== 'verified'
      || env.held || env.handled || env.from === identity) continue;
    const requested = env.needs === 'answer' && env.responders?.includes(identity) === true;
    const waiting = requested && waitsForResponder(env, identity, answers ??= indexAnswers(snapshot.envelopes));
    mentions.push({ id: env.id, room, from: env.from, ts: env.ts, requested, waiting });
  }
  return mentions;
}
