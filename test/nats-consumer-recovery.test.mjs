import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, headers, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream pull consumers can retry a failed delivery and terminate an unprocessable one',
  { skip: !binary, timeout: 12_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_RETRY';
      const subject = 'fixture.retry';
      const name = 'reviewer';
      await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
      await manager.consumers.add(stream, {
        durable_name: name, ack_policy: 'explicit', ack_wait: 2_000_000_000, max_deliver: 3,
      });
      const consumer = await js.consumers.get(stream, name);
      assert(consumer.isPullConsumer());
      assert.equal(consumer.isPushConsumer(), false);
      await assert.rejects(consumer.fetch({ expires: 900 }), /at least 1000ms/);
      await assert.rejects(consumer.fetch({ max_messages: 2, max_bytes: 256 }), /mutually exclusive/);
      const meta = headers();
      meta.set('Trace', 'fixture');
      const first = await js.publish(subject, Buffer.from('{"stage":"review"}'), { headers: meta });
      const original = await consumer.next({ expires: 2_000 });
      assert(original);
      assert.equal(original.seq, first.seq);
      assert.equal(original.subject, subject);
      assert.equal(original.redelivered, false);
      assert.equal(original.headers?.get('Trace'), 'fixture');
      assert.deepEqual(original.json(), { stage: 'review' });
      assert(Number.isFinite(original.time.getTime()));
      assert.equal(new Date(original.timestamp).toISOString(), original.time.toISOString());
      original.nak(25);

      const retry = await consumer.next({ expires: 2_000 });
      assert(retry);
      assert.equal(retry.seq, first.seq);
      assert.equal(retry.redelivered, true);
      assert.equal(retry.info.deliveryCount, 2);
      assert.equal(await retry.ackAck(), true);
      assert.equal(await retry.ackAck(), false);

      const terminal = await js.publish(subject, Buffer.from('irrelevant'));
      const last = await consumer.next({ expires: 2_000 });
      assert(last);
      assert.equal(last.seq, terminal.seq);
      last.term('fixture rejected');
      await connection.flush();
      assert.equal((await consumer.info()).num_ack_pending, 0);
      assert.equal(await consumer.next({ expires: 1_000 }), null);
      assert.equal(await consumer.delete(), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });

test('JetStream ordered pulls resume from a stream checkpoint and return filtered headers',
  { skip: !binary, timeout: 12_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_ORDERED';
      const subject = 'fixture.ordered.work';
      await manager.streams.add({ name: stream, subjects: ['fixture.ordered.>'], storage: StorageType.Memory });
      await js.publish(subject, Buffer.from('before checkpoint'));
      await js.publish('fixture.ordered.other', Buffer.from('excluded'));
      const second = await js.publish(subject, Buffer.from('second body'));
      const third = await js.publish(subject, Buffer.from('third body'));
      const consumer = await js.consumers.get(stream, {
        name_prefix: 'checkpoint',
        opt_start_seq: second.seq,
        filter_subjects: subject,
        headers_only: true,
      });
      await assert.rejects(consumer.fetch({ bind: true }), /not supported/);
      const batch = await consumer.fetch({ max_messages: 2, expires: 2_000 });
      const received = [];
      for await (const message of batch) {
        received.push(message.seq);
        assert.equal(message.subject, subject);
        assert.equal(message.data.length, 0);
        assert.match(message.headers?.get('Nats-Msg-Size') ?? '', /^(10|11)$/);
      }
      assert.deepEqual(received, [second.seq, third.seq]);
      assert.match((await consumer.info(true)).name, /^checkpoint_/);
      await assert.rejects(consumer.consume(), /initialized as fetch/);
      assert.equal(await consumer.delete(), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });
