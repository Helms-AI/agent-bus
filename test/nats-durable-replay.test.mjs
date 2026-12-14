import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream replays a durable cursor reset without republishing or retaining erased messages',
  { skip: !binary, timeout: 9_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const manager = await jetstreamManager(connection);
        const publisher = manager.jetstream();
        const streamName = 'FIXTURE_DURABLE_REPLAY';
        const name = 'reader';
        const subject = 'fixture.replay.subject';
        await manager.streams.add({
          name: streamName, subjects: [subject], storage: StorageType.Memory,
        });
        await manager.consumers.add(streamName, { durable_name: name, ack_policy: 'explicit' });
        const stream = await manager.streams.get(streamName);
        assert.equal((await stream.best()).name, streamName);
        assert.deepEqual(await stream.alternates(), []);
        const erased = await publisher.publish(subject, 'erased');
        const replayable = await publisher.publish(subject, 'replayable');
        const last = await publisher.publish(subject, 'last');
        assert.equal(await stream.deleteMessage(erased.seq), true);
        assert.equal(await stream.getMessage({ seq: erased.seq }), null);
        const consumer = await stream.getConsumer(name);
        for (const expected of [replayable.seq, last.seq]) {
          const row = await consumer.next({ expires: 1_800 });
          assert(row);
          assert.equal(row.seq, expected);
          assert.equal(await row.ackAck(), true);
        }
        assert.equal((await consumer.info()).ack_floor.stream_seq, last.seq);
        await assert.rejects(stream.resetConsumer(name, -1), /non-negative integer/);
        await stream.resetConsumer(name, replayable.seq);
        const rewound = await stream.getConsumer(name);
        const row = await rewound.next({ expires: 1_800 });
        assert(row);
        assert.equal(row.seq, replayable.seq);
        assert.equal(row.string(), 'replayable');
        assert.equal(await row.ackAck(), true);
        assert.equal((await stream.info()).state.messages, 2);
        assert.equal((await stream.info(true)).state.last_seq, last.seq);
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
