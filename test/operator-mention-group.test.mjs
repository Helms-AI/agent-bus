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
    operator.reads++;
    if (operator.waitFor) await operator.waitFor;
    if (!operator.connected) throw new Error('offline');
    if (operator.held || this.cursor || detail === 'off') return 0;
    if (detail === 'full') {
      await onMention({ detail, message: { id: 'same', body: operator.name }, replyExpected: true });
    } else {
      // Extra fields must not leak through a lower-detail host callback.
      await onMention({ detail, id: 'same', from: 'sender', room: 'review', body: 'private', count: 1 });
    }
    this.cursor = 'cursor-' + operator.name;
    return 1;
  }

  async onMessageReceived(event) {
    return event.source === this.options.source ? this.resume() : 0;
  }
}

function connection(id) {
  const operator = {
    name: id, connected: true, pinned: false, replies: [], reads: 0, endpoint: 'person', actorKind: 'operator',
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

const settle = () => new Promise(resolve => setImmediate(resolve));

test('watch recovers held alerts without another hint, isolates reconnects and never polls disabled profiles', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const east = connection('east');
  const west = connection('west');
  const muted = connection('muted');
  const closeEast = new AbortController();
  const notices = [];
  const results = [];
  east.operator.connected = false;
  west.operator.held = true;
  const group = new OperatorMentionGroup({
    Listener, connections: [
      { ...east, detail: 'counts', signal: closeEast.signal }, { ...west, detail: 'metadata' }, { ...muted, detail: 'off' },
    ],
    onMention: notice => { notices.push(notice); },
  });
  const stop = group.watch({ onResult: result => { results.push(result); } });
  await settle();
  const failed = results.find(row => row.scope.id === 'east');
  assert.equal(failed.ok, false);
  assert.doesNotMatch(failed.error.message, /offline/);
  assert.equal(results.find(row => row.scope.id === 'west').delivered, 0);
  assert.equal(group.cursor('west'), undefined);
  assert.deepEqual(notices, []);
  east.operator.connected = true;
  assert.equal(await group.resume('east'), 1);
  assert.equal(await group.onMessageReceived('east', { source: 'urn:agent-bus:inbox:person' }), 0);
  assert.deepEqual(notices, [
    { detail: 'counts', count: 1, scope: { id: 'east', profile: 'east', namespace: 'shared' } },
  ]);
  closeEast.abort();
  west.operator.held = false;
  t.mock.timers.tick(30_000);
  await settle();
  assert.deepEqual(notices[1], {
    detail: 'metadata', id: 'same', from: 'sender', room: 'review',
    scope: { id: 'west', profile: 'west', namespace: 'shared' },
  });
  assert.equal(group.cursor('east'), 'cursor-east');
  assert.equal(group.cursor('west'), 'cursor-west');
  assert.equal(await group.resume('muted'), 0);
  assert.equal(await group.onMessageReceived('muted', { source: 'urn:agent-bus:inbox:person' }), 0);
  assert.equal(muted.operator.reads, 0);
  assert.equal(east.operator.reads, 3);
  assert.equal(results.length, 3);
  stop();
  t.mock.timers.tick(60_000);
  await settle();
  assert.equal(results.length, 3);
});

test('a slow profile and a rejected host callback neither overlap polls nor stall other profiles', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const east = connection('east');
  const west = connection('west');
  const gate = Promise.withResolvers();
  const reporting = Promise.withResolvers();
  east.operator.waitFor = gate.promise;
  const results = [];
  let failDisplay = true;
  const group = new OperatorMentionGroup({
    Listener, connections: [east, west],
    onMention: () => {
      if (failDisplay) throw new Error('private message text');
    },
  });
  const controller = new AbortController();
  const options = {
    intervalMs: 25, signal: controller.signal,
    async onResult(row) {
      results.push(row);
      if (!row.ok) {
        await reporting.promise;
        throw new Error('private checkpoint error');
      }
    },
  };
  const stop = group.watch(options);
  await settle();
  assert.throws(() => group.watch(options), /already running/);
  assert.equal(results.length, 1);
  assert.equal(results[0].ok, false);
  assert.equal(results[0].cursor, undefined);
  assert.doesNotMatch(results[0].error.message, /private/);
  assert.equal(results[0].error.cause, undefined);
  t.mock.timers.tick(250);
  await settle();
  assert.equal(east.operator.reads, 1);
  assert.equal(west.operator.reads, 1);
  reporting.resolve();
  failDisplay = false;
  await settle();
  t.mock.timers.tick(25);
  await settle();
  assert.equal(results[1].scope.id, 'west');
  assert.equal(results[1].delivered, 1);
  assert.equal(results[1].cursor, 'cursor-west');
  assert.equal(east.operator.reads, 1);
  controller.abort();
  gate.resolve();
  await settle();
  assert.equal(results.length, 2);
  const next = group.watch({ intervalMs: 25, onResult: row => { results.push(row); } });
  stop();
  await settle();
  assert.equal(results.length, 4);
  t.mock.timers.tick(25);
  await settle();
  assert.equal(results.length, 6);
  next();
});

test('restarting a watch orders checkpoint saves per profile even when the previous save is blocked', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  class AdvancingListener extends Listener {
    async resume() {
      const { operator } = this.options;
      this.cursor = operator.name + '-' + (++operator.reads);
      return 1;
    }
  }
  const group = new OperatorMentionGroup({
    Listener: AdvancingListener, connections: [connection('east'), connection('west')], onMention() {},
  });
  const gate = Promise.withResolvers();
  const started = [];
  const saved = [];
  const stop = group.watch({
    async onResult({ cursor }) {
      started.push(cursor);
      if (cursor === 'east-1') await gate.promise;
      saved.push(cursor);
    },
  });
  await settle();
  stop();
  const restart = group.watch({
    onResult({ cursor }) {
      started.push(cursor);
      saved.push(cursor);
    },
  });
  await settle();
  assert.equal(group.cursor('east'), 'east-2');
  assert.deepEqual(started.filter(id => id.startsWith('east')), ['east-1']);
  assert.deepEqual(saved, ['west-1', 'west-2']);
  gate.resolve();
  await settle();
  assert.deepEqual(saved, ['west-1', 'west-2', 'east-1', 'east-2']);
  restart();
});

test('aborting a connection while displaying a page stops later notices, retries and replies', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const east = connection('east');
  const controller = new AbortController();
  const notices = [];
  const results = [];
  class PageListener extends Listener {
    async resume() {
      this.options.operator.reads++;
      for (const id of ['first', 'second']) {
        await this.options.onMention({ detail: 'full', message: { id, body: id }, replyExpected: false });
      }
      this.cursor = 'page-end';
      return 2;
    }
  }
  const group = new OperatorMentionGroup({
    Listener: PageListener, connections: [{ ...east, signal: controller.signal }],
    onMention: notice => { notices.push(notice); controller.abort(); },
  });
  const stop = group.watch({ intervalMs: 25, onResult: row => { results.push(row); } });
  await settle();
  t.mock.timers.tick(250);
  await settle();
  assert.equal(east.operator.reads, 1);
  assert.deepEqual(notices.map(notice => notice.message.id), ['first']);
  assert.equal(group.cursor('east'), undefined);
  assert.deepEqual(results, []);
  await assert.rejects(group.resume('east'), { name: 'AbortError' });
  await assert.rejects(group.reply(notices[0], { body: 'Hi', submissionId: 'same' }), { name: 'AbortError' });
  assert.deepEqual(east.operator.replies, []);
  stop();
});

test('a disabled watch or an invalid interval never starts a read', async () => {
  const east = connection('east');
  const group = new OperatorMentionGroup({ Listener, connections: [east], onMention() {} });
  const options = { onResult() {} };
  for (const intervalMs of [0, -1, 1.5, Number.NaN, 2 ** 31]) {
    assert.throws(() => group.watch({ ...options, intervalMs }), RangeError);
  }
  group.watch({ ...options, signal: AbortSignal.abort() })();
  await settle();
  assert.equal(east.operator.reads, 0);
});
