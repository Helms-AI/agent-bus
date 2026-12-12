import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  Composer,
  EMPTY_DRAFT,
  type ComposerDraftValue,
  type ComposerReplyTarget,
  type ComposerSubmitPayload,
} from '../src/organisms/Composer';

const question: ComposerReplyTarget = {
  displayName: 'Guide',
  waiting: true,
  envelope: {
    id: 'first', seq: 1, ts: '2026-12-12T16:15:00Z',
    from: 'guide', fromAlias: 'Guide', actorKind: 'agent', operator: null,
    signatureState: 'verified', to: 'room:team', room: 'team', thread: 'release',
    marker: 'QUESTION', subject: 'Release plan', body: 'Which version?', needs: 'answer',
    replyTo: null, refs: [], ttl: null, expiresAt: null, via: ['nats'], protocol: null,
    fields: {}, handled: false, held: false, timedOut: false,
  },
};
const nextQuestion: ComposerReplyTarget = {
  ...question,
  envelope: { ...question.envelope, id: 'second', subject: 'Deployment date' },
};

interface HarnessProps {
  readonly target?: ComposerReplyTarget;
  readonly targets?: readonly ComposerReplyTarget[];
  readonly onAttach?: (id: string) => void;
  readonly onPayload: (payload: ComposerSubmitPayload) => void;
}

function Harness({ target, targets = [], onAttach, onPayload }: HarnessProps): JSX.Element {
  const [draft, setDraft] = useState<ComposerDraftValue>({
    ...EMPTY_DRAFT, marker: 'PROGRESS', body: 'Ready to publish.',
  });
  return (
    <Composer
      scopeKey="room:team"
      placeholder="Write to the room"
      defaultTo="team"
      room="team"
      markers={['PROGRESS', 'QUESTION', 'ANSWER']}
      draft={draft}
      replyingTo={target ?? null}
      answerTargets={targets}
      onAttachAnswer={(id) => onAttach?.(id)}
      sentenceLimit={25}
      sentenceLimitFromConfig={false}
      onDraftChange={setDraft}
      onClearReply={() => {}}
      onSubmit={async (payload) => {
        onPayload(payload);
        return { ok: true, error: null };
      }}
    />
  );
}

afterEach(cleanup);

describe('composing questions and answers', () => {
  it('defaults a new question to requesting an answer and respects an explicit override', async () => {
    const send = vi.fn();
    const view = render(<Harness onPayload={send} />);
    const marker = view.getByLabelText('Marker');
    const needs = view.getByLabelText('Needs');
    fireEvent.change(marker, { target: { value: 'QUESTION' } });
    expect(needs).toHaveProperty('value', 'answer');
    fireEvent.change(marker, { target: { value: 'PROGRESS' } });
    expect(needs).toHaveProperty('value', 'none');
    fireEvent.change(marker, { target: { value: 'QUESTION' } });
    fireEvent.change(needs, { target: { value: 'none' } });
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Send' })); });
    expect(send).toHaveBeenCalledWith(expect.objectContaining({ kind: 'send', marker: 'QUESTION', needs: 'none' }));
  });

  it('requests an answer to a follow-up question in the same thread', async () => {
    const send = vi.fn();
    const view = render(<Harness target={question} onPayload={send} />);
    fireEvent.change(view.getByLabelText('Marker'), { target: { value: 'QUESTION' } });
    const needs = view.getByLabelText('Needs');
    expect(needs).toHaveProperty('disabled', false);
    expect(needs).toHaveProperty('value', 'answer');
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Send' })); });
    expect(send).toHaveBeenCalledWith(expect.objectContaining({
      kind: 'reply', replyTo: question.envelope.id, marker: 'QUESTION', needs: 'answer',
    }));
  });

  it('scopes the reply marker to the exact parent while keeping the room draft independent', async () => {
    const send = vi.fn();
    const view = render(<Harness onPayload={send} />);
    const marker = view.getByLabelText('Marker');
    view.rerender(<Harness target={question} onPayload={send} />);
    expect(marker).toHaveProperty('value', 'ANSWER');
    fireEvent.change(marker, { target: { value: 'PROGRESS' } });
    view.rerender(<Harness target={{ ...question }} onPayload={send} />);
    expect(marker).toHaveProperty('value', 'PROGRESS');
    expect(view.queryByText(/Answering/)).toBeNull();
    view.rerender(<Harness target={nextQuestion} onPayload={send} />);
    expect(marker).toHaveProperty('value', 'ANSWER');
    view.rerender(<Harness target={{ ...nextQuestion, waiting: false }} onPayload={send} />);
    expect(marker).toHaveProperty('value', 'ANSWER');
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Send' })); });
    expect(send).toHaveBeenCalledWith({
      kind: 'reply', replyTo: 'second', marker: 'ANSWER', body: 'Ready to publish.',
    });
    view.rerender(<Harness onPayload={send} />);
    expect(marker).toHaveProperty('value', 'PROGRESS');
  });

  it('links a standalone answer only to an explicitly selected question and keeps the typed text', async () => {
    const send = vi.fn();
    const attach = vi.fn();
    const view = render(<Harness targets={[question, nextQuestion]} onAttach={attach} onPayload={send} />);
    expect(view.queryByLabelText('Attach to question')).toBeNull();
    fireEvent.change(view.getByLabelText('Marker'), { target: { value: 'ANSWER' } });
    const picker = view.getByLabelText('Attach to question');
    expect(picker).toHaveProperty('value', '');
    expect(view.getByText(/This answer is unlinked/)).toBeTruthy();
    expect(attach).not.toHaveBeenCalled();
    expect(view.getByRole('button', { name: 'Send' })).toHaveProperty('disabled', true);
    fireEvent.change(picker, { target: { value: 'second' } });
    expect(attach).toHaveBeenCalledWith('second');
    view.rerender(<Harness target={nextQuestion} onPayload={send} />);
    expect(view.queryByLabelText('Attach to question')).toBeNull();
    expect(view.queryByText(/This answer is unlinked/)).toBeNull();
    await act(async () => { fireEvent.click(view.getByRole('button', { name: 'Send' })); });
    expect(send).toHaveBeenCalledWith({
      kind: 'reply', replyTo: 'second', marker: 'ANSWER', body: 'Ready to publish.',
    });
    view.rerender(<Harness targets={[question]} onPayload={send} />);
    expect(view.queryByText(/This answer is unlinked/)).toBeNull();
  });

  it('keeps an answer as a draft until it has a parent, even on keyboard submit', async () => {
    const send = vi.fn();
    const view = render(<Harness onPayload={send} />);
    fireEvent.change(view.getByLabelText('Marker'), { target: { value: 'ANSWER' } });
    expect(view.queryByLabelText('Attach to question')).toBeNull();
    expect(view.getByText(/Use Answer on a question/)).toBeTruthy();
    expect(view.getByRole('button', { name: 'Send' })).toHaveProperty('disabled', true);
    await act(async () => { fireEvent.submit(view.getByRole('form', { name: 'Send envelope' })); });
    expect(send).not.toHaveBeenCalled();
  });
});
