import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream byte-bounded pulls reject an oversized item and retain it for a later pull',
  { skip: !binary, timeout: 9_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const manager = await jetstreamManager(connection);
        const js = manager.jetstream();
        const stream = 'FIXTURE_BYTE_BUDGET';
        const name = 'reader';
        const subject = 'fixture.budget';
        await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
        await manager.consumers.add(stream, { durable_name: name, ack_policy: 'explicit' });
        const oversized = await js.publish(subject, Buffer.alloc(1_024, 2));
        const consumer = await js.consumers.get(stream, name);
        const batch = await consumer.fetch({ max_bytes: 512, expires: 1_500 });
        await assert.rejects(async () => {
          for await (const item of batch) assert.fail(`oversized delivery used sequence ${item.seq}`);
        }, { code: 409, message: /message size exceeds maxbytes/i });
        const remaining = await consumer.next({ expires: 1_500 });
        assert(remaining);
        assert.equal(remaining.seq, oversized.seq);
        assert.deepEqual(Buffer.from(remaining.data), Buffer.alloc(1_024, 2));
        assert.equal(await remaining.ackAck(), true);
        assert.equal((await consumer.info()).num_ack_pending, 0);
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
