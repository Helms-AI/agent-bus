import { roomAudience } from './attention.js';
import type { EnvelopeRecord } from './types.js';

export interface AnswerSummary {
  readonly count: number;
  readonly latestId: string;
  readonly answerIds?: readonly string[];
  readonly awaiting?: readonly string[];
}

export type AnswerIndex = ReadonlyMap<string, AnswerSummary>;

interface AnswerGroup {
  readonly ids: string[];
  readonly awaiting: Set<string> | null;
  latest: EnvelopeRecord;
}

/** The bridge orders messages chronologically. Resolve parents before scanning
 * replies so an answer delivered before its question still attaches on replay. */
export function indexAnswers(envelopes: readonly EnvelopeRecord[]): AnswerIndex {
  const questions = new Map(envelopes
    .filter((e) => e.needs === 'answer' || e.marker === 'QUESTION')
    .map((e) => [e.id, e]));
  const groups = new Map<string, AnswerGroup>();
  const accepted = new Set<string>();
  for (const reply of envelopes) {
    if (!reply.replyTo || reply.id === reply.replyTo || reply.marker !== 'ANSWER' || accepted.has(reply.id)) continue;
    const question = questions.get(reply.replyTo);
    if (!question || question.from === reply.from || question.thread !== reply.thread) continue;
    const room = roomAudience(question);
    if (room ? roomAudience(reply) !== room :
      roomAudience(reply) || reply.to !== question.from || reply.from !== question.to) continue;
    const group: AnswerGroup = groups.get(question.id) ?? {
      ids: [],
      awaiting: question.responders?.length ? new Set(question.responders) : null,
      latest: reply,
    };
    if (group.awaiting) {
      const authenticated = reply.signatureState === 'verified' || (reply.submitted && reply.signatureState === 'signed');
      if (!room || !authenticated || !question.responders?.includes(reply.from)) continue;
      // Corrections have their own message IDs but satisfy only one mailbox.
      group.awaiting.delete(reply.from);
    }
    group.ids.push(reply.id);
    group.latest = reply;
    groups.set(question.id, group);
    accepted.add(reply.id);
  }
  const answers = new Map<string, AnswerSummary>();
  for (const [id, group] of groups) {
    answers.set(id, {
      count: group.ids.length,
      answerIds: group.ids,
      latestId: group.latest.id,
      ...(group.awaiting ? { awaiting: [...group.awaiting] } : {}),
    });
  }
  return answers;
}

export type ResponderRequest = Pick<EnvelopeRecord, 'id' | 'responders' | 'awaiting'>;
type ReplyEvidence = AnswerIndex | AnswerSummary | null | undefined;

/** Either the sender ledger or an admitted reply can arrive first. Neither
 * source may reintroduce a mailbox already satisfied by the other one. */
export function remainingResponders(env: ResponderRequest, answers: ReplyEvidence): readonly string[] {
  const pending = answers && 'get' in answers ? answers.get(env.id)?.awaiting : answers?.awaiting;
  const named = env.responders ?? [];
  if (!env.awaiting) return pending ?? named;
  return (pending ?? named).filter((address) => env.awaiting?.includes(address));
}

/** For a visible personal mention, distinguish a request still owed by this
 * mailbox from one awaiting other named responders. */
export function waitsForResponder(env: EnvelopeRecord, identity: string, answers: AnswerIndex): boolean {
  return env.needs === 'answer' && !env.timedOut && !env.held && !env.handled
    && env.responders?.includes(identity) === true && remainingResponders(env, answers).includes(identity);
}
