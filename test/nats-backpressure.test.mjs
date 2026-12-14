import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS reports a slow iterator and rejects invalid payloads without dropping queued messages',
  { skip: !binary, timeout: 8_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const subject = 'fixture.backpressure';
        const expected = ['one', 'two', 'three', 'four'];
        const info = connection.info;
        assert(info);
        const prior = connection.stats().outMsgs;
        assert.throws(() => connection.publish(subject, Buffer.alloc(info.max_payload + 1)), /max_payload size exceeded/);
        assert.throws(() => connection.publish(subject, 42), /strings or Uint8Array/);
        assert.throws(() => connection.publish('bad subject', Buffer.alloc(0)), /subject/i);
        assert.equal(connection.stats().outMsgs, prior);
        assert.equal(connection.respondMessage({ subject, data: Buffer.alloc(0) }), false);

        const queue = connection.subscribe(subject, { slow: 1, max: expected.length });
        const statuses = connection.status();
        const stop = setTimeout(() => statuses.stop(), 2_000);
        try {
          await connection.flush();
          for (const text of expected) connection.publishMessage({ subject, data: Buffer.from(text) });
          await connection.flush();
          let alerted = false;
          for await (const event of statuses) {
            if (event.type === 'slowConsumer') {
              assert.equal(event.sub, queue);
              assert(event.pending > 1);
              alerted = true;
              break;
            }
          }
          assert(alerted, 'pending messages did not produce a slow consumer status');
          const delivered = [];
          for await (const entry of queue) delivered.push(entry.string());
          assert.deepEqual(delivered, expected);
          assert.equal(queue.getProcessed(), expected.length);
        } finally {
          clearTimeout(stop);
          statuses.stop();
          queue.unsubscribe();
        }
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
