import type { JSX } from 'preact';
import { Icon } from '../atoms/Icon';
import { Time } from '../atoms/Time';
import { WaitAge } from '../atoms/WaitAge';
import { mailboxLabel } from '../domain/mentions';
import { plural, remainingResponders, type AnswerSummary } from '../domain/selectors';
import type { EnvelopeRecord } from '../domain/types';

export interface QuestionStatusProps {
  readonly question: EnvelopeRecord;
  readonly waiting: boolean;
  readonly answers: AnswerSummary | null;
  readonly messages?: ReadonlyMap<string, EnvelopeRecord> | undefined;
  readonly preview?: boolean;
  readonly onAnswer?: ((id: string) => void) | undefined;
  readonly onThread?: (() => void) | undefined;
}

/** The summary contains only replies admitted for this particular question.
 * Look up previews in the full, already authorized snapshot before view filters. */
export function QuestionStatus({
  question, waiting, answers, messages, preview = true, onAnswer, onThread,
}: QuestionStatusProps): JSX.Element | null {
  if (!waiting && !answers) return null;
  const pending = remainingResponders(question, answers);
  const names = pending.map(mailboxLabel).join(', ');
  const label = answers ? plural(answers.count, 'answer', 'answers') : '';
  return (
    <div className="ab-question-status">
      {waiting ? (
        <div className="ab-waiting-line">
          <Icon name="timeouts" />
          <span>{names ? 'Waiting for ' + names : answers ? 'More replies due' : 'Needs answer'}</span>
          <WaitAge since={question.ts} />
          {onThread && question.thread ? (
            <button type="button" className="ab-thread-link" onClick={onThread}>
              View thread <Icon name="chevron" />
            </button>
          ) : null}
        </div>
      ) : null}
      {answers && (!answers.answerIds?.length || !messages) ? (
        <button type="button" className="ab-answer-link" onClick={() => onAnswer?.(answers.latestId)}>
          <Icon name="check" />{label}
        </button>
      ) : null}
      {answers && messages && answers.answerIds?.map((id) => {
        const answer = messages.get(id);
        if (!answer) return null;
        const sender = mailboxLabel(answer.from);
        const body = preview ? answer.body.trim() : '';
        const text = body.length > 200 ? body.slice(0, 200) + '…' : body;
        const late = question.expiresAt && Date.parse(answer.ts) > Date.parse(question.expiresAt);
        const state = late ? 'Late answer from ' : waiting || question.timedOut || answers.count > 1 ? 'Answer from ' : 'Answered by ';
        return (
          <button type="button" className="ab-answer-link" key={id}
            aria-label={'Go to answer from ' + sender + ' to ' + (question.subject || 'question')}
            onClick={() => onAnswer?.(id)}>
            <span className="ab-answer-title">
              <Icon name="check" />
              <strong>{state}{sender}</strong>
              <Time iso={answer.ts} />
              <Icon name="chevron" />
            </span>
            {preview && text ? <span className="ab-answer-preview" dir="auto">{text}</span> : null}
          </button>
        );
      })}
    </div>
  );
}
