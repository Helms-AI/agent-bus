import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream account advisories describe scoped create and delete actions',
  { skip: !binary, timeout: 8_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const manager = await jetstreamManager(connection);
        const stream = 'FIXTURE_ADVISORY';
        const consumer = 'observer';
        const subject = 'fixture.advisory';
        const initial = await manager.getAccountInfo();
        const events = manager.advisories();
        const stop = setTimeout(() => events.stop(), 2_500);
        try {
          await connection.flush();
          await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
          await manager.consumers.add(stream, { durable_name: consumer, ack_policy: 'explicit' });
          const publisher = manager.jetstream();
          const ack = await publisher.publish(subject, Buffer.from('fixture event'));
          assert.equal(ack.stream, stream);
          const updated = await manager.getAccountInfo();
          assert.equal(updated.streams, initial.streams + 1);
          assert.equal(updated.consumers, initial.consumers + 1);
          assert.equal(await manager.consumers.delete(stream, consumer), true);
          assert.equal(await manager.streams.delete(stream), true);
          const observed = [];
          for await (const event of events) {
            if (event.data.stream !== stream || !event.data.action) continue;
            observed.push({ type: event.kind, action: event.data.action, consumer: event.data.consumer ?? null });
            if (event.kind === 'stream_action' && event.data.action === 'delete') break;
          }
          assert.deepEqual(observed, [
            { type: 'stream_action', action: 'create', consumer: null },
            { type: 'consumer_action', action: 'create', consumer },
            { type: 'consumer_action', action: 'delete', consumer },
            { type: 'stream_action', action: 'delete', consumer: null },
          ]);
          assert.equal(jetstream(connection).apiPrefix, publisher.apiPrefix);
        } finally {
          clearTimeout(stop);
          events.stop();
        }
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
