import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { afterEach, expect, it, vi } from 'vitest';
import type { MentionMember } from '../src/domain/mentions';
import type { EnvelopeRecord } from '../src/domain/types';
import { Envelope } from '../src/molecules/Envelope';
import { QuestionStatus } from '../src/molecules/QuestionStatus';
import { Composer, EMPTY_DRAFT, type ComposerProps } from '../src/organisms/Composer';
import { fixtureTime } from './fixtures/operator-snapshot';

const question: EnvelopeRecord = {
  id: 'root', seq: 1, ts: fixtureTime, from: 'lead', fromAlias: 'Lead', actorKind: 'agent',
  operator: { handle: 'owner', name: 'Owner' }, signatureState: 'none', to: 'room:notes', room: 'notes',
  thread: 'draft', marker: 'QUESTION', subject: '', body: '', needs: 'answer', replyTo: null,
  refs: [], ttl: null, expiresAt: '2026-12-14T12:01:00Z', via: [], protocol: null, fields: {},
  handled: false, held: false, timedOut: false,
};
const answer: EnvelopeRecord = {
  ...question, id: 'response', seq: 2, ts: '2026-12-14T12:02:00Z', marker: 'ANSWER', subject: 'Re: Update',
  body: 'Changes accepted. '.repeat(15), from: 'reviewer', needs: 'none', replyTo: question.id,
};
const members: readonly MentionMember[] = [
  { label: 'Lead', address: 'lead', kind: 'agent', active: true, names: ['lead'] },
  { label: 'Reader', address: 'reviewer', kind: 'operator', active: false, names: ['reader', 'reviewer'] },
];

function Draft(props: Partial<ComposerProps>): JSX.Element {
  const [draft, setDraft] = useState(EMPTY_DRAFT);
  return <Composer scopeKey="notes" placeholder="Write here" defaultTo="notes" room="notes"
    markers={['PROGRESS', 'QUESTION', 'ANSWER']} draft={draft} members={members}
    replyingTo={null} sentenceLimit={3} sentenceLimitFromConfig isMac onDraftChange={setDraft}
    onClearReply={vi.fn()} onSubmit={vi.fn()} {...props} />;
}

afterEach(() => {
  window.getSelection()?.removeAllRanges();
  cleanup();
  vi.unstubAllGlobals();
});

it('keeps row navigation separate from selection, parent links and acknowledgment', () => {
  const props = { displayName: '', selected: true, onSelect: vi.fn(), onAck: vi.fn(), onJumpParent: vi.fn(),
    canAck: true, showHeld: true, rootSubject: 'Re: Update' };
  const message: EnvelopeRecord = { ...answer, needs: 'ack', timedOut: true, refs: ['summary.md'], held: true };
  const ui = render(<Envelope {...props} envelope={message} />);
  expect(ui.getByText('for @owner')).toBeTruthy();
  for (const label of ['Timed out', 'Needs ack', 'Held for quiet hours', '1 ref']) expect(ui.getByText(label)).toBeTruthy();
  expect(ui.getByText(/^Expires /)).toBeTruthy();
  const jump = ui.getByLabelText('Jump to parent message from root');
  expect(jump.textContent).toContain('Re: Update');
  fireEvent.click(jump);
  expect(props.onJumpParent).toHaveBeenCalledWith('root');
  fireEvent.click(ui.getByText('Ack'));
  expect(props.onAck).toHaveBeenCalledWith('response');
  const body = ui.getByText(/Changes accepted/);
  const selection = window.getSelection();
  selection?.selectAllChildren(body);
  fireEvent.click(body);
  expect(props.onSelect).not.toHaveBeenCalled();
  selection?.removeAllRanges();
  fireEvent.click(ui.getByText('Details'));
  expect(props.onSelect).toHaveBeenCalledExactlyOnceWith('response');
  ui.rerender(<Envelope {...props} envelope={message} reply parentLabel="Lead" ackBusy />);
  expect(ui.getByText('Ack').hasAttribute('disabled')).toBe(true);
  expect(ui.getByLabelText('Jump to parent message from Lead').textContent).not.toContain('Re: Update');
});

it('links a subjectless question and avoids duplicate reply subjects', () => {
  const onJumpParent = vi.fn();
  const ui = render(<Envelope displayName="Reviewer" onSelect={vi.fn()} selected={false}
    envelope={answer} question={question} onJumpParent={onJumpParent} />);
  expect(ui.getByText('@lead')).toBeTruthy();
  fireEvent.click(ui.getByText('Answer to'));
  expect(onJumpParent).toHaveBeenCalledWith('root');
  ui.rerender(<Envelope displayName="Reviewer" onSelect={vi.fn()} selected={false}
    envelope={answer} question={{ ...question, subject: 'Update' }} />);
  expect(ui.getByText('Update')).toBeTruthy();
  expect(ui.queryByText('Re: Update')).toBeNull();
});

it('skips missing answer bodies and limits late answer previews without losing the exact link', () => {
  const props = { question, messages: new Map([[answer.id, answer]]), onAnswer: vi.fn(), waiting: false };
  const ui = render(<QuestionStatus {...props} answers={null} />);
  expect(ui.container.textContent).toBe('');
  const answers = { latestId: answer.id, count: 2, answerIds: ['unavailable', answer.id] };
  ui.rerender(<QuestionStatus {...props} answers={answers} />);
  expect(ui.getByText('Late answer from @reviewer')).toBeTruthy();
  expect(ui.getByText(/Changes accepted/).textContent).toBe(answer.body.slice(0, 200) + '…');
  fireEvent.click(ui.getByLabelText('Go to answer from @reviewer to question'));
  expect(props.onAnswer).toHaveBeenCalledWith(answer.id);
  ui.rerender(<QuestionStatus {...props} preview={false} answers={answers} />);
  expect(ui.queryByText(/Changes accepted/)).toBeNull();
});

it('inserts an offline mention at the caret and preserves the rest of the text', () => {
  const ui = render(<Draft />);
  const body = ui.getByLabelText('Envelope body');
  if (!(body instanceof HTMLTextAreaElement)) throw Error('Expected a multiline editor');
  fireEvent.input(body, { target: { value: 'Ask @ about this' } });
  body.setSelectionRange(5, 5);
  fireEvent.click(body);
  expect(ui.getByText('operator · offline')).toBeTruthy();
  fireEvent.keyDown(body, { key: 'ArrowUp' });
  expect(body.getAttribute('aria-activedescendant')).toBe('mention-1');
  fireEvent.keyDown(body, { key: 'Tab', shiftKey: true });
  expect(body.value).toBe('Ask @ about this');
  const reader = ui.getByText('@Reader');
  expect(fireEvent.mouseDown(reader)).toBe(false);
  fireEvent.click(reader);
  expect(body.value).toBe('Ask @Reader about this');
  expect(body.selectionStart).toBe('Ask @Reader'.length);
  expect(ui.queryByRole('listbox')).toBeNull();
  expect(document.activeElement).toBe(body);
  fireEvent.click(body);
  fireEvent.keyDown(body, { key: 'ArrowLeft' });
  expect(ui.queryByRole('listbox')).toBeNull();
  fireEvent.click(body);
  fireEvent.blur(body);
  expect(ui.queryByRole('listbox')).toBeNull();
});

it('refits the editor on width changes and releases the observer on unmount', () => {
  const disconnect = vi.fn();
  let notify!: () => void;
  class Observer implements ResizeObserver {
    constructor(callback: ResizeObserverCallback) { notify = () => callback([], this); }
    observe = vi.fn();
    unobserve = vi.fn();
    disconnect = disconnect;
  }
  vi.stubGlobal('ResizeObserver', Observer);
  const ui = render(<Draft />);
  const body = ui.getByLabelText('Envelope body');
  if (!(body instanceof HTMLTextAreaElement)) throw Error('Expected a multiline editor');
  Object.defineProperty(body, 'scrollHeight', { value: 120 });
  notify();
  expect(body.style.height).toBe('0px');
  Object.defineProperty(body, 'clientWidth', { value: 230 });
  notify();
  expect(body.style.height).toBe('120px');
  ui.unmount();
  expect(disconnect).toHaveBeenCalledOnce();
});

it('retains failed private drafts and normalizes optional fields on keyboard submission', async () => {
  const onSubmit = vi.fn<ComposerProps['onSubmit']>().mockResolvedValueOnce({ ok: false, error: null })
    .mockResolvedValueOnce({ ok: true, error: null });
  const ui = render(<Draft onSubmit={onSubmit} room={null} defaultTo="editor" notices={['Preview only']} />);
  expect(ui.getByText('Preview only')).toBeTruthy();
  const body = ui.getByLabelText('Envelope body');
  if (!(body instanceof HTMLTextAreaElement)) throw Error('Expected a multiline editor');
  fireEvent.input(body, { target: { value: 'Please review the changes.' } });
  expect(ui.getByText(/Longest sentence: 4 words/)).toBeTruthy();
  fireEvent.click(ui.getByText('Envelope options'));
  fireEvent.input(ui.getByLabelText('To'), { target: { value: '  review  ' } });
  fireEvent.input(ui.getByLabelText('Subject'), { target: { value: '  Draft ' } });
  fireEvent.input(ui.getByLabelText('TTL (seconds)'), { target: { value: ' 30 ' } });
  fireEvent.change(ui.getByLabelText('Needs'), { target: { value: 'answer' } });
  expect(ui.getByText(/Expected replies/).textContent).toContain('review');
  fireEvent.keyDown(body, { key: 'Enter', metaKey: true, isComposing: true });
  expect(onSubmit).not.toHaveBeenCalled();
  await act(async () => { fireEvent.keyDown(body, { key: 'Enter', metaKey: true }); });
  expect(ui.getByRole('alert').textContent).toContain('The bus did not accept the envelope.');
  expect(body.value).toBe('Please review the changes.');
  expect(onSubmit).toHaveBeenCalledWith({ kind: 'send', to: 'review', room: null, marker: 'PROGRESS',
    subject: 'Draft', body: body.value, needs: 'answer', ttl: '30' });
  fireEvent.input(ui.getByLabelText('To'), { target: { value: ' ' } });
  await act(async () => { fireEvent.keyDown(body, { key: 'Enter', ctrlKey: true }); });
  expect(onSubmit).toHaveBeenLastCalledWith(expect.objectContaining({ to: 'editor' }));
  expect(ui.queryByRole('alert')).toBeNull();
  expect(body.value).toBe('');
});

it('ties reply requests to the parent and lets the author remove a responder before sending', () => {
  const ui = render(<Draft self={question.from}
    replyingTo={{ envelope: { ...question, subject: 'Review', timedOut: true }, waiting: true, displayName: 'Lead' }} />);
  expect(ui.getByText('Timed out')).toBeTruthy();
  expect(ui.getByText('Review')).toBeTruthy();
  fireEvent.change(ui.getByLabelText('Marker'), { target: { value: 'QUESTION' } });
  fireEvent.input(ui.getByLabelText('Envelope body'), { target: { value: '@Reader @Lead' } });
  const reader = ui.getByLabelText('@Reader');
  fireEvent.click(reader);
  expect(ui.getByLabelText('Needs').hasAttribute('disabled')).toBe(true);
  fireEvent.click(reader);
  expect(ui.getByLabelText('Needs').hasAttribute('disabled')).toBe(false);
  expect(ui.getByRole('alert').textContent).toContain('Choose who should reply');
  fireEvent.change(ui.getByLabelText('Needs'), { target: { value: 'none' } });
  expect(ui.queryByRole('alert')).toBeNull();
});
