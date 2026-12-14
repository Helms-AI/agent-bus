import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, headers, jetstream, jetstreamManager, Kvm, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

/** @template T @param {AsyncIterable<T>} source @returns {Promise<T[]>} */
async function collect(source) {
  const rows = [];
  for await (const item of source) rows.push(item);
  return rows;
}

test('JetStream durable consumers resume acknowledged work after reconnect', { skip: !binary, timeout: 12_000 }, async () => {
  const broker = await startJetStreamServer();
  const connection = await connect({ servers: broker.servers, timeout: 2_000 });
  try {
    const js = jetstream(connection);
    const manager = await jetstreamManager(connection);
    const stream = 'FIXTURE_DURABLE';
    const durable = 'reviewer';
    await manager.streams.add({ name: stream, subjects: ['fixture.work.>'], storage: StorageType.Memory });
    const created = await manager.consumers.add(stream, {
      durable_name: durable,
      ack_policy: 'explicit',
      filter_subject: 'fixture.work.review',
    });
    assert.equal(created.name, durable);
    const first = await js.publish('fixture.work.review', Buffer.from('first'));
    await js.publish('fixture.work.excluded', Buffer.from('excluded'));
    const second = await js.publish('fixture.work.review', Buffer.from('second'));
    const third = await js.publish('fixture.work.review', Buffer.from('third'));
    const consumer = await js.consumers.get(stream, durable);
    const item = await consumer.next({ expires: 2_000 });
    assert(item);
    assert.equal(item.string(), 'first');
    assert.equal(item.info.streamSequence, first.seq);
    assert.equal(item.info.deliveryCount, 1);
    item.working();
    assert.equal(await item.ackAck(), true);

    const before = connection.stats();
    assert(before.inMsgs > 0 && before.outMsgs > 0);
    assert(before.inBytes > 0 && before.outBytes > 0);
    const status = connection.status();
    const timer = setTimeout(() => status.stop(), 4_000);
    try {
      await connection.reconnect();
      let reconnected = false;
      for await (const event of status) {
        if (event.type === 'reconnect') {
          reconnected = true;
          break;
        }
      }
      assert(reconnected, 'reconnect did not complete');
    } finally {
      clearTimeout(timer);
      status.stop();
    }
    await connection.flush();

    const reopened = await js.consumers.get(stream, durable);
    assert.equal((await reopened.info()).ack_floor.stream_seq, first.seq);
    const available = await reopened.fetch({ max_messages: 2, expires: 2_500 });
    const received = await collect(available);
    assert.deepEqual(received.map(message => [message.info.streamSequence, message.string()]),
      [[second.seq, 'second'], [third.seq, 'third']]);
    for (const message of received) assert.equal(await message.ackAck(), true);
    assert.equal((await reopened.info()).num_ack_pending, 0);
    assert.equal((await reopened.info()).ack_floor.stream_seq, third.seq);
    const known = await manager.consumers.list(stream).next();
    assert.deepEqual(known.map(info => info.name), [durable]);
    assert.equal(await manager.consumers.delete(stream, durable), true);
    assert.equal((await manager.consumers.list(stream).next()).length, 0);
    await connection.drain();
    assert(connection.isClosed());
  } finally {
    if (!connection.isClosed()) await connection.close();
    await broker.stop();
  }
});

test('JetStream direct and batch reads retain subject, timestamp and sequence metadata',
  { skip: !binary, timeout: 12_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_DIRECT';
      await manager.streams.add({
        name: stream, subjects: ['fixture.direct.>'], allow_direct: true, storage: StorageType.Memory,
      });
      const first = await js.publish('fixture.direct.review', Buffer.from('{"action":"open"}'));
      const second = await js.publish('fixture.direct.review', Buffer.from('{"action":"close"}'));
      const info = await manager.streams.get(stream);
      assert.equal((await info.info()).state.messages, 2);
      assert.equal(await manager.streams.find('fixture.direct.review'), stream);
      assert.deepEqual(await manager.streams.names('fixture.direct.review').next(), [stream]);

      const direct = await manager.direct.getMessage(stream, { seq: first.seq });
      assert(direct);
      assert.equal(direct.subject, 'fixture.direct.review');
      assert.equal(direct.stream, stream);
      assert.equal(direct.seq, first.seq);
      assert.equal(direct.time.toISOString(), new Date(direct.timestamp).toISOString());
      assert.deepEqual(direct.json(), { action: 'open' });
      const latest = await manager.direct.getMessage(stream, { last_by_subj: 'fixture.direct.review' });
      assert(latest);
      assert.equal(latest.seq, second.seq);
      assert.equal(latest.string(), '{"action":"close"}');
      assert.equal(await manager.direct.getMessage(stream, { seq: second.seq + 1 }), null);

      const batch = await collect(await manager.direct.getBatch(stream, { seq: first.seq, batch: 2, timeout: 1500 }));
      assert.deepEqual(batch.map(message => message.seq), [first.seq, second.seq]);
      assert.deepEqual(batch.map(message => message.json().action), ['open', 'close']);

      const metadata = headers();
      metadata.set('Trace', 'fixture');
      const third = await js.publish('fixture.direct.review', Buffer.from('{"action":"reopen"}'), {
        headers: metadata,
        expect: { streamName: stream, lastSequence: second.seq },
      });
      await assert.rejects(js.publish('fixture.direct.review', Buffer.from('stale'), {
        expect: { lastSequence: second.seq },
      }));
      const last = await manager.direct.getMessage(stream, { seq: third.seq });
      assert.equal(last?.header.get('Trace'), 'fixture');
      assert.equal((await manager.streams.purge(stream)).purged, 3);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });

test('JetStream KV keeps recent tombstones after compaction and purges only the requested prefix',
  { skip: !binary, timeout: 12_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = new Kvm(js);
      const bucket = await manager.create('lifecycle', {
        history: 6,
        storage: StorageType.File,
        ttl: 60_000,
        markerTTL: 30_000,
        max_bytes: 1_000_000,
        maxValueSize: 1024,
        compression: true,
        metadata: { purpose: 'fixture' },
      });
      await assert.rejects(manager.create('invalid.bucket'), /invalid bucket/i);
      await assert.rejects(bucket.put('invalid.*', Buffer.from('fixture')), /invalid key/i);
      for (const id of ['expired.one', 'expired.two', 'active.one']) {
        await bucket.put(id, Buffer.from('old value'));
        await bucket.put(id, Buffer.from('current value'));
      }
      const status = await bucket.status();
      assert.equal(status.ttl, 60_000);
      assert.equal(status.markerTTL, 30_000);
      assert.equal(status.replicas, 1);
      assert.equal(status.storage, StorageType.File);
      assert.equal(status.backingStore, StorageType.File);
      assert.equal(status.compression, true);
      assert.equal(status.maxBucketSize, 1_000_000);
      assert.equal(status.maxValueSize, 1024);
      assert.equal(status.metadata.purpose, 'fixture');
      assert(status.size > 0);

      const preview = await collect(await bucket.history({ key: 'expired.one', headers_only: true }));
      assert.deepEqual(preview.map(entry => entry.length), [9, 13]);
      assert(preview.every(entry => entry.value.length === 0));
      await bucket.delete('expired.>');
      assert.deepEqual(await collect(await bucket.keys()), ['active.one']);
      assert.equal((await bucket.get('expired.two'))?.operation, 'DEL');
      const compacted = await bucket.purgeDeletes(60_000);
      assert.equal(compacted.purged, 4);
      assert.deepEqual((await collect(await bucket.history({ key: 'expired.one' }))).map(row => row.operation), ['DEL']);
      assert.equal((await bucket.get('active.one'))?.string(), 'current value');
      const recovered = await bucket.create('expired.one', Buffer.from('restored'));
      assert.equal((await bucket.get('expired.one'))?.revision, recovered);
      assert.equal((await bucket.purgeBucket()).success, true);
      assert.deepEqual(await collect(await bucket.keys()), []);
      assert.equal(await bucket.destroy(), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });
