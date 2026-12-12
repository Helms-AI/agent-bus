import assert from 'node:assert/strict';
import test from 'node:test';
import { OperatorMentionGroup } from '../plugins/agent-bus/scripts/operator-mention-group.mts';

// Supply the listener at the host boundary. It owns message admission, cursor
// progress and duplicate suppression. Only the group knows about profiles.
class Listener {
  constructor(options) {
    assert.ok(options.operator.pinned);
    this.options = options;
    this.cursor = options.cursor;
  }

  async resume() {
    const { operator, onMention, detail = 'full' } = this.options;
    if (!operator.connected) throw new Error('offline');
    if (this.cursor || detail === 'off') return 0;
    await onMention(detail === 'full'
      ? { detail, message: { id: 'same', body: operator.name }, replyExpected: true }
      : { detail, count: 1 });
    this.cursor = 'cursor-' + operator.name;
    return 1;
  }

  async onMessageReceived(event) {
    return event.source === this.options.source ? this.resume() : 0;
  }
}

function connection(id) {
  const operator = {
    name: id, connected: true, pinned: false, replies: [], endpoint: 'person', actorKind: 'operator',
    pinProvider() { this.pinned = true; return this; },
    async invoke(op) {
      assert.ok(this.pinned);
      assert.equal(op, 'status');
      const { connected, actorKind, endpoint } = this;
      return { ok: true, provider: 'fixture', result: { connected, actorKind, endpoint } };
    },
    async reply(input) {
      this.replies.push(input);
      return { ok: true, provider: 'fixture', result: { delivered: true } };
    },
  };
  return {
    operator, endpoint: 'person',
    scope: { id, profile: id, namespace: 'shared', extra: 'private' },
  };
}

test('identical message IDs and namespace names retain the originating port and parent', async () => {
  const east = connection('east');
  const west = connection('west');
  const notices = [];
  const group = new OperatorMentionGroup({
    Listener, connections: [east, west], onMention: notice => { notices.push(notice); },
  });
  assert.equal(await group.onMessageReceived('east', { source: 'wrong' }), 0);
  assert.equal(await group.onMessageReceived('east', { source: 'urn:agent-bus:inbox:person', id: 'west' }), 1);
  assert.equal(group.cursor('east'), 'cursor-east');
  assert.equal(group.cursor('west'), undefined);
  assert.deepEqual((await group.resumeAll()).map(row => row.delivered), [0, 1]);
  assert.deepEqual(notices[0].scope, { id: 'east', profile: 'east', namespace: 'shared' });
  assert.equal(notices[1].message.body, 'west');
  assert.deepEqual(east.operator.replies, []);
  const input = { body: 'Confirmed.', submissionId: 'stable', replyTo: 'wrong', room: 'wrong' };
  await assert.rejects(group.reply({ ...notices[1] }, input), /original/);
  notices[1].message.id = 'changed';
  await group.reply(notices[1], input);
  assert.deepEqual(west.operator.replies, [{ body: 'Confirmed.', submissionId: 'stable', replyTo: 'same' }]);
  east.operator.actorKind = 'agent';
  await assert.rejects(group.reply(notices[0], input), /mailbox/);
  east.operator.actorKind = 'operator';
  east.operator.endpoint = 'another';
  await assert.rejects(group.reply(notices[0], input), /mailbox/);
  assert.deepEqual(east.operator.replies, []);
});

test('a disconnected profile, failed display or closed session cannot redirect a reply', async () => {
  const stop = new AbortController();
  const east = connection('east');
  const west = connection('west');
  east.operator.connected = false;
  const notices = [];
  const group = new OperatorMentionGroup({
    Listener, connections: [{ ...east, detail: 'counts' }, { ...west, signal: stop.signal }],
    onMention: notice => {
      notices.push(notice);
      if (notices.length === 1) throw new Error('display failed');
    },
  });
  const input = { body: 'Confirmed.', submissionId: 'stable' };
  assert.deepEqual((await group.resumeAll()).map(row => row.ok), [false, false]);
  await assert.rejects(group.reply(notices[0], input), /original/);
  assert.equal(await group.resume('west'), 1);
  east.operator.connected = true;
  assert.equal(await group.resume('east'), 1);
  await assert.rejects(group.reply(notices[2], input), /original/);
  stop.abort();
  await assert.rejects(group.reply(notices[1], input), { name: 'AbortError' });
  await assert.rejects(group.resume('missing'), /Unknown/);
  assert.deepEqual(west.operator.replies, []);
  assert.deepEqual(east.operator.replies, []);
});

test('connection IDs and operator ports must be distinct', () => {
  const east = connection('east');
  const create = second => new OperatorMentionGroup({ Listener, connections: [east, second], onMention() {} });
  assert.throws(() => create(connection('east')), /Duplicate/);
  assert.throws(() => create({ ...connection('west'), operator: east.operator }), /Duplicate/);
  assert.throws(() => create({ ...connection('west'), operator: {} }), /pinProvider/);
});
