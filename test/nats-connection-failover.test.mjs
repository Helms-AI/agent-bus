import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS migrates a live subscription to the configured failover endpoint',
  { skip: !binary, timeout: 12_000 }, async () => {
    const primary = await startJetStreamServer();
    try {
      const secondary = await startJetStreamServer();
      try {
        const client = await connect({
          servers: primary.servers,
          timeout: 1_500,
          reconnectTimeWait: 10,
          reconnectJitter: 0,
        });
        try {
          const worker = await connect({ servers: secondary.servers, timeout: 1_500 });
          try {
            const subject = 'fixture.subscription';
            /** @type {string[]} */
            const received = [];
            const subscription = client.subscribe(subject, {
              callback(error, message) {
                assert.ifError(error);
                received.push(message.string());
                assert(message.respond(Buffer.from('received')));
              },
            });
            try {
              await client.flush();
              assert.equal(client.getServer(), new URL(primary.servers[0]).host);
              assert.equal((await client.request(subject, Buffer.from('primary'), { timeout: 1_000 })).string(), 'received');
              const statuses = client.status();
              const timer = setTimeout(() => statuses.stop(), 3_000);
              try {
                client.setServers(secondary.servers);
                let reconnected = false;
                for await (const status of statuses) {
                  if (status.type === 'reconnect') {
                    reconnected = true;
                    break;
                  }
                }
                assert(reconnected, 'client did not reach the replacement endpoint');
              } finally {
                clearTimeout(timer);
                statuses.stop();
              }
              await client.flush();
              assert.equal(client.getServer(), new URL(secondary.servers[0]).host);
              assert.equal((await worker.request(subject, Buffer.from('secondary'), { timeout: 1_000 })).string(), 'received');
              assert.deepEqual(received, ['primary', 'secondary']);
              assert.equal(subscription.getReceived(), 2);
              assert.equal(subscription.getSubject(), subject);
              assert.equal(subscription.isClosed(), false);
              await subscription.drain();
              assert(subscription.isClosed());
            } finally {
              subscription.unsubscribe();
            }
          } finally {
            await worker.close();
          }
        } finally {
          await client.close();
        }
      } finally {
        await secondary.stop();
      }
    } finally {
      await primary.stop();
    }
  });
