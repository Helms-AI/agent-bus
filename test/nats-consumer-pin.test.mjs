import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream transfers a pinned work group after the operator unpins the durable consumer',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const manager = await jetstreamManager(connection);
        const js = manager.jetstream();
        const stream = 'FIXTURE_PINNED';
        const subject = 'fixture.pinned.work';
        const name = 'reviewer';
        const group = 'review';
        await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
        await assert.rejects(manager.consumers.add(stream, {
          durable_name: name, ack_policy: 'explicit', priority_policy: 'pinned_client', priority_groups: [],
        }), /at least one group/);
        const info = await manager.consumers.add(stream, {
          durable_name: name,
          ack_policy: 'explicit',
          priority_policy: 'pinned_client',
          priority_groups: [group],
        });
        assert.equal(info.config.priority_policy, 'pinned_client');

        await js.publish(subject, 'first worker');
        await js.publish(subject, 'second worker');
        const consumer = await js.consumers.get(stream, name);
        const first = await consumer.next({ expires: 1_800, group });
        assert(first);
        assert.equal(first.string(), 'first worker');
        const pin = first.headers?.get('Nats-Pin-Id');
        assert(pin);
        assert.equal(await first.ackAck(), true);
        await manager.consumers.unpin(stream, name, group);
        const reopened = await js.consumers.get(stream, name);
        const second = await reopened.next({ expires: 1_800, group });
        assert(second);
        assert.equal(second.string(), 'second worker');
        assert(second.headers?.get('Nats-Pin-Id'));
        assert.notEqual(second.headers?.get('Nats-Pin-Id'), pin);
        assert.equal(await second.ackAck(), true);
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
