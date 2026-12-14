import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

/** @param {Promise<void>} pending @param {string} label @returns {Promise<void>} */
async function observe(pending, label) {
  const timer = Promise.withResolvers();
  const deadline = setTimeout(() => timer.reject(new Error(label)), 3_500);
  try {
    await Promise.race([timer.promise, pending]);
  } finally {
    clearTimeout(deadline);
  }
}

test('JetStream continuous pull restores its refill loop after reconnect and reports consumer deletion',
  { skip: !binary, timeout: 14_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({
        servers: broker.servers, timeout: 2_000, reconnectTimeWait: 10, reconnectJitter: 0,
      });
      try {
        const js = jetstream(connection);
        const manager = await jetstreamManager(connection);
        const stream = 'FIXTURE_ACTIVE_PULL';
        const subject = 'fixture.live.pull';
        const name = 'worker';
        await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
        await manager.consumers.add(stream, { durable_name: name, ack_policy: 'explicit' });
        const durable = await js.consumers.get(stream, name);
        const first = Promise.withResolvers();
        const second = Promise.withResolvers();
        /** @type {string[]} */
        const seen = [];
        const active = await durable.consume({
          max_messages: 1,
          expires: 1_800,
          idle_heartbeat: 600,
          abort_on_missing_resource: true,
          async callback(message) {
            const value = message.string();
            const receipt = value === 'before' ? first : second;
            try {
              assert.equal(await message.ackAck(), true);
              seen.push(value);
              receipt.resolve();
            } catch (error) {
              receipt.reject(error);
            }
          },
        });
        try {
          await js.publish(subject, Buffer.from('before'));
          await observe(first.promise, 'the pre-reconnect record was not acknowledged');
          const afterConnect = Promise.withResolvers();
          const statuses = connection.status();
          const watching = (async () => {
            for await (const status of statuses) {
              if (status.type === 'reconnect') {
                afterConnect.resolve();
                break;
              }
            }
          })();
          try {
            await connection.reconnect();
            await observe(afterConnect.promise, 'the connection did not recover');
          } finally {
            statuses.stop();
            await watching;
          }
          await js.publish(subject, Buffer.from('after'));
          await observe(second.promise, 'the active consumer did not resume polling');
          assert.deepEqual(seen, ['before', 'after']);
          assert.equal((await durable.info()).num_ack_pending, 0);
          assert.equal(await manager.consumers.delete(stream, name), true);
          await observe(active.closed().then(error => {
            assert.match(error?.message ?? '', /consumer deleted/i);
          }), 'deleting the durable did not end active consumption');
        } finally {
          await active.close();
        }
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
