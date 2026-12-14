import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { connect, headers, jetstream, jetstreamManager, Kvm, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

const encode = value => new TextEncoder().encode(value);
const decode = value => new TextDecoder().decode(value);

/** @template T @param {AsyncIterable<T>} iterable @returns {Promise<T[]>} */
async function collect(iterable) {
  const entries = [];
  for await (const item of iterable) entries.push(item);
  return entries;
}

it('validates NATS header framing while preserving repeated metadata values', () => {
  assert.throws(() => headers(0, 'Invalid'), /code/);
  assert.throws(() => headers(404), /description/);
  const metadata = headers(409, 'Conflict');
  metadata.append('Request-Tag', 'first');
  metadata.append('Request-Tag', 'second ');
  metadata.set('Operation', 'review');
  assert.deepEqual(metadata.keys(), ['Request-Tag', 'Operation']);
  assert.deepEqual(metadata.values('Request-Tag'), ['first', 'second']);
  assert.equal(metadata.get('Operation'), 'review');
  assert.equal(metadata.has('missing'), false);
  assert(decode(metadata.encode()).includes('NATS/1.0 409 Conflict'));
  assert.throws(() => metadata.append('Trace', 'line\nbreak'), /values cannot contain/);
  metadata.delete('Request-Tag');
  assert.equal(metadata.has('Request-Tag'), false);
  assert.equal(metadata.size(), 1);
  assert.equal(metadata.equals(headers(409, 'Conflict')), false);
});

describe('JetStream storage contract', { skip: !binary && 'set AGENT_BUS_NATS_SERVER for JetStream integration' }, () => {
  it('retains KV revisions, rejects stale compare-and-set, and supports watching and restoring deleted keys', { timeout: 15000 }, async t => {
    const broker = await startJetStreamServer();
    t.after(() => broker.stop());
    const nc = await connect({ servers: broker.servers, timeout: 2000 });
    t.after(() => nc.close());
    const manager = new Kvm(nc);
    const bucket = await manager.create('review', { history: 5, storage: StorageType.Memory, description: 'fixture storage' });
    assert.deepEqual(await collect(await bucket.keys()), []);
    assert.deepEqual(await collect(await bucket.history()), []);
    const start = await bucket.create('room.member', encode('{"state":"invited"}'));
    await assert.rejects(bucket.create('room.member', encode('duplicate')));
    assert.throws(() => bucket.update('room.member', encode('bad version'), 0), /version must be greater/);
    const joined = await bucket.update('room.member', encode('{"state":"joined"}'), start);
    await assert.rejects(bucket.update('room.member', encode('stale'), start));

    const previous = await bucket.get('room.member', { revision: start });
    assert.equal(previous.key, 'room.member');
    assert.equal(previous.revision, start);
    assert.deepEqual(previous.json(), { state: 'invited' });
    const opened = await manager.open('review');
    assert.equal((await opened.get('room.member')).revision, joined);
    assert.equal(await opened.get('other.member', { revision: start }), null);

    const watch = await bucket.watch({ key: 'room.>', resumeFromRevision: joined + 1, ignoreDeletes: true });
    try {
      await bucket.delete('room.member');
      const restored = await bucket.create('room.member', encode('restored'));
      const next = await watch[Symbol.asyncIterator]().next();
      assert.equal(next.done, false);
      assert.equal(next.value.revision, restored);
      assert.equal(next.value.operation, 'PUT');
      assert.equal(next.value.string(), 'restored');
      assert.equal(next.value.length, 8);
      assert.deepEqual((await collect(await bucket.history({ key: 'room.member' }))).map(row => row.operation),
        ['PUT', 'PUT', 'DEL', 'PUT']);
    } finally {
      watch.stop();
    }

    await bucket.put('room.extra', encode('extra member'));
    assert.deepEqual((await collect(await bucket.keys('room.>'))).sort(), ['room.extra', 'room.member']);
    await bucket.purge('room.extra');
    assert.deepEqual(await collect(await bucket.keys('room.>')), ['room.member']);
    const status = await bucket.status();
    assert.equal(status.bucket, 'review');
    assert.equal(status.history, 5);
    assert.equal(status.storage, StorageType.Memory);
    assert.equal(status.description, 'fixture storage');
    assert((await manager.list().next()).some(row => row.bucket === 'review'));
    assert.equal(await bucket.destroy(), true);
    await assert.rejects((await manager.open('review')).status());
  });

  it('exposes durable message metadata and de-duplicates publish retries by message ID', { timeout: 10000 }, async t => {
    const broker = await startJetStreamServer();
    t.after(() => broker.stop());
    const nc = await connect({ servers: broker.servers, timeout: 2000 });
    t.after(() => nc.close());
    const js = jetstream(nc);
    const jsm = await jetstreamManager(nc);
    await jsm.streams.add({ name: 'FIXTURE_EVENTS', subjects: ['fixture.events.>'], storage: StorageType.Memory });
    const meta = headers();
    meta.append('Request-Tag', 'primary');
    meta.append('Request-Tag', 'confirmation');
    const accepted = await js.publish('fixture.events.review', encode('{"action":"join"}'), { msgID: 'join-review', headers: meta });
    const duplicate = await js.publish('fixture.events.review', encode('{"action":"join"}'), { msgID: 'join-review', headers: meta });
    assert.equal(accepted.duplicate, false);
    assert.equal(duplicate.duplicate, true);
    assert.equal(duplicate.seq, accepted.seq);
    const stored = await jsm.streams.getMessage('FIXTURE_EVENTS', { seq: accepted.seq });
    assert.equal(stored.subject, 'fixture.events.review');
    assert.deepEqual(stored.json(), { action: 'join' });
    assert.deepEqual(stored.header.values('Request-Tag'), ['primary', 'confirmation']);
    assert.equal((await jsm.streams.info('FIXTURE_EVENTS')).state.messages, 1);
    assert.equal(await jsm.streams.deleteMessage('FIXTURE_EVENTS', accepted.seq, false), true);
    assert.equal((await jsm.streams.info('FIXTURE_EVENTS')).state.messages, 0);
    assert.equal(await jsm.streams.delete('FIXTURE_EVENTS'), true);
  });
});
