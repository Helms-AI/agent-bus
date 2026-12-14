import { describe, expect, it } from 'vitest';
import { resolveAction, type ActionName } from '../server/actions';
import type { OperatorAttribution } from '../server/types';

const operator: OperatorAttribution = { handle: 'reviewer', name: 'Reviewer' };
const attribution = ['--as-operator', '--operator-handle', 'reviewer', '--operator-name', 'Reviewer'];

interface InvalidAction {
  readonly action: ActionName;
  readonly payload: Readonly<Record<string, unknown>>;
  readonly reason: string;
}

const invalidActions: readonly InvalidAction[] = [
  { action: 'send', payload: { body: 'Update' }, reason: 'Either "to" or "room" is required' },
  { action: 'send', payload: { to: 42, body: 'Update' }, reason: 'Field "to" must be a string' },
  { action: 'send', payload: { to: 'reviewer', body: '   ' }, reason: 'Field "body" is required' },
  { action: 'send', payload: { room: 'review', body: 'x'.repeat(32769) }, reason: 'Field "body" exceeds max length 32768' },
  { action: 'send', payload: { room: 'contains spaces', body: 'Update' }, reason: 'Invalid room name' },
  { action: 'send', payload: { room: 'review', body: 'Update', subject: 'x'.repeat(201) }, reason: 'Field "subject" exceeds max length 200' },
  { action: 'send', payload: { room: 'review', body: 'Update', marker: 'two words' }, reason: 'Invalid marker' },
  { action: 'send', payload: { room: 'review', body: 'Update', needs: 'other' }, reason: 'Invalid needs value' },
  { action: 'send', payload: { room: 'review', body: 'Update', ttl: 0.5 }, reason: 'Invalid ttl seconds' },
  { action: 'send', payload: { room: 'review', body: 'Update', ttl: 0 }, reason: 'Invalid ttl seconds' },
  { action: 'send', payload: { room: 'review', body: 'Update', ttl: 604801 }, reason: 'Invalid ttl seconds' },
  { action: 'send', payload: { room: 'review', body: 'Update', submissionId: 'wrong' }, reason: 'Invalid submission ID' },
  { action: 'send', payload: { room: 'review', body: 'Update', submissionId: 17 }, reason: 'Invalid submission ID' },
  { action: 'send', payload: { room: 'review', body: 'Update', responders: 'alpha' }, reason: 'Invalid responder mailboxes' },
  { action: 'send', payload: { room: 'review', body: 'Update', responders: [null] }, reason: 'Invalid responder mailboxes' },
  { action: 'send', payload: { room: 'review', body: 'Update', responders: ['two words'] }, reason: 'Invalid responder mailboxes' },
  { action: 'send', payload: { to: 'alpha', room: 'review', body: 'Update', responders: ['beta'] }, reason: 'Request named replies in a room' },
  { action: 'reply', payload: { id: 'item', body: 'Update', marker: 'two words' }, reason: 'Invalid marker' },
  { action: 'reply', payload: { id: 'item', body: 'Update', marker: 'QUESTION', needs: 'ack' }, reason: 'Only a follow-up question can request an answer' },
  { action: 'reply', payload: { id: 'item', body: 'Update', needs: 'answer' }, reason: 'Only a follow-up question can request an answer' },
  { action: 'ack', payload: { id: '--profile' }, reason: 'Invalid id' },
  { action: 'room_create', payload: { name: 'two words' }, reason: 'Invalid room name' },
  { action: 'room_invite', payload: { room: 'two words', member: 'alpha' }, reason: 'Invalid room name' },
  { action: 'room_archive', payload: { room: 'two words' }, reason: 'Invalid room name' },
  { action: 'adapter_pause', payload: { adapter: 'Local' }, reason: 'Invalid adapter name (expected adapter name or ALL)' },
  { action: 'adapter_resume', payload: { adapter: 'Local' }, reason: 'Invalid adapter name (expected adapter name or ALL)' },
  { action: 'extension_pause', payload: { name: 'wire/tap' }, reason: 'Invalid extension name' },
  { action: 'extension_resume', payload: { name: 'wire/tap' }, reason: 'Invalid extension name' },
  { action: 'extension_restart', payload: { name: 'wire/tap' }, reason: 'Invalid extension name' },
  { action: 'extension_unquarantine', payload: { name: 'wire/tap' }, reason: 'Invalid extension name' },
  { action: 'presence', payload: { viewing_room: 'two words' }, reason: 'Invalid viewing_room' },
  { action: 'presence', payload: { viewing_room: 'review', presence: 'absent' }, reason: 'Invalid presence value' },
];

describe('Console action validation', () => {
  it.each(invalidActions)('returns a structured error for $action with $reason', ({ action, payload, reason }) => {
    expect(() => resolveAction(action, 'operator', payload, operator)).toThrow(
      expect.objectContaining({ message: reason, statusCode: 400, code: 'invalid_payload' }),
    );
  });

  it('preserves the room question, its correlation fields, and exactly one flag per responder', () => {
    const submissionId = '1234567890abcdef1234567890abcdef';
    const result = resolveAction('send', 'operator', {
      room: ' review ', to: 'room:review', marker: 'question', subject: ' Staged changes ',
      body: '  Please review.\n', submissionId, responders: ['alpha', 'beta', 'alpha'],
      thread: 'deployment', reply_to: 'original', needs: 'answer', ttl: '604800',
    }, operator);
    expect(result.def.refreshAfter).toBe(true);
    expect(result.args).toEqual([
      'send', ...attribution, '--to=room:review', '--marker=QUESTION', '--subject=Staged changes',
      '--body=  Please review.\n', '--submission-id', submissionId, '--responder', 'alpha',
      '--responder', 'beta', '--room', 'review', '--thread', 'deployment', '--needs', 'answer',
      '--reply-to', 'original', '--ttl', '604800',
    ]);
  });

  it('applies send defaults, keeps direct answers unadorned, and scopes named follow-ups to the original envelope', () => {
    expect(resolveAction('send', 'operator', { room: 'review', body: 'Status', subject: '  ' }, operator).args).toEqual([
      'send', ...attribution, '--to=review', '--marker=PROGRESS', '--subject=Update', '--body=Status', '--room', 'review',
    ]);
    expect(resolveAction('reply', 'operator', { id: 'original', body: 'Resolved' }, operator).args).toEqual([
      'reply', ...attribution, '--id=original', '--body=Resolved',
    ]);
    expect(resolveAction('reply', 'operator', {
      id: 'original', body: 'Which build?', marker: 'question', needs: 'answer', responders: ['alpha'],
    }, operator).args).toEqual([
      'reply', ...attribution, '--id=original', '--body=Which build?', '--responder', 'alpha', '--marker', 'QUESTION', '--needs', 'answer',
    ]);
  });

  it('clears presence or sets the requested view and honors room visibility and diagnostic defaults', () => {
    expect(resolveAction('presence', 'operator', { presence: 'viewing', viewing_room: 'review', clear_viewing: true }, operator).args)
      .toEqual(['identity', 'presence', ...attribution, '--clear-viewing']);
    expect(resolveAction('presence', 'operator', { viewing_room: 'review' }, operator).args)
      .toEqual(['identity', 'presence', ...attribution, '--viewing-room', 'review', '--presence', 'viewing']);
    expect(resolveAction('presence', 'operator', { presence: 'viewing' }, operator).args)
      .toEqual(['identity', 'presence', ...attribution, '--presence', 'viewing']);
    expect(resolveAction('room_create', 'operator', { name: 'review', purpose: ' Code review ', private: false }, operator).args)
      .toEqual(['room', 'create', ...attribution, 'review', '--purpose', 'Code review', '--public']);
    expect(resolveAction('room_create', 'operator', { name: 'review' }, operator).args)
      .toEqual(['room', 'create', ...attribution, 'review']);
    expect(resolveAction('doctor', 'readonly', {}, null).args).toEqual(['doctor']);
  });
});
