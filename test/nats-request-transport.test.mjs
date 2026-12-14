import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, headers } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

/** @template {{string(): string}} T @param {AsyncIterable<T>} source @returns {Promise<string[]>} */
async function strings(source) {
  const values = [];
  for await (const message of source) values.push(message.string());
  return values;
}

test('NATS inbox modes keep replies scoped and honor count, sentinel and custom completion',
  { skip: !binary, timeout: 8_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000, inboxPrefix: '_INBOX.fixture' });
    const worker = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const single = worker.subscribe('fixture.request.single', {
        callback(error, message) {
          assert.ifError(error);
          assert.equal(message.reply, '_INBOX.fixture.explicit');
          assert.equal(message.headers?.get('Trace'), 'fixture');
          assert(message.respond(Buffer.from('acknowledged')));
        },
      });
      const many = worker.subscribe('fixture.request.many', {
        callback(error, message) {
          assert.ifError(error);
          assert(message.reply.startsWith('_INBOX.fixture.'));
          for (const value of ['first', 'second', '']) assert(message.respond(Buffer.from(value)));
        },
      });
      try {
        await worker.flush();
        await assert.rejects(connection.request('fixture.request.single', undefined, { reply: '_INBOX.bad' }),
          /mutually exclusive/);
        const meta = headers();
        meta.set('Trace', 'fixture');
        const reply = await connection.request('fixture.request.single', undefined, {
          noMux: true, reply: '_INBOX.fixture.explicit', headers: meta, timeout: 800,
        });
        assert.equal(reply.string(), 'acknowledged');
        for (const noMux of [false, true]) {
          const counted = await connection.requestMany('fixture.request.many', undefined, {
            noMux, strategy: 'count', maxMessages: 2, maxWait: 800,
          });
          assert.deepEqual(await strings(counted), ['first', 'second']);
          const delimited = await connection.requestMany('fixture.request.many', undefined, {
            noMux, strategy: 'sentinel', maxWait: 800,
          });
          assert.deepEqual(await strings(delimited), ['first', 'second', '']);
        }
        const custom = await connection.requestMany('fixture.request.many', undefined, {
          strategy: message => message.string() !== 'second', maxWait: 800,
        });
        assert.deepEqual(await strings(custom), ['first', 'second']);
        await assert.rejects(connection.requestMany('fixture.request.many', undefined, {
          timeout: 800, maxWait: 800,
        }), /less than maxWait/);
        await assert.rejects(connection.request('fixture.request.absent', undefined, {
          noMux: true, timeout: 800,
        }), /no responders/i);
      } finally {
        single.unsubscribe();
        many.unsubscribe();
      }
    } finally {
      await Promise.all([connection.close(), worker.close()]);
      await broker.stop();
    }
  });
