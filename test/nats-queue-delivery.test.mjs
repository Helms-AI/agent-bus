import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS queue workers receive one copy while an independent observer receives every message',
  { skip: !binary, timeout: 8_000 }, async () => {
    const broker = await startJetStreamServer();
    const publisher = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const subscribers = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const subject = 'fixture.queue';
        const expected = ['prepare', 'review', 'approve', 'deliver'];
        /** @type {string[]} */
        const queued = [];
        /** @type {string[]} */
        const observed = [];
        const completed = Promise.withResolvers();
        const timer = setTimeout(() => completed.reject(new Error('expected wire deliveries did not arrive')), 2_000);
        /** @param {string[]} messages @returns {(error: Error | null, message: {string(): string}) => void} */
        const record = messages => (error, message) => {
          if (error) {
            completed.reject(error);
            return;
          }
          messages.push(message.string());
          if (queued.length >= expected.length && observed.length >= expected.length) completed.resolve();
        };
        const first = subscribers.subscribe(subject, { queue: 'workers', callback: record(queued) });
        const second = subscribers.subscribe(subject, { queue: 'workers', callback: record(queued) });
        const observer = subscribers.subscribe(subject, { callback: record(observed) });
        try {
          await subscribers.flush();
          for (const item of expected) publisher.publish(subject, Buffer.from(item));
          await publisher.flush();
          await completed.promise;
          await Promise.all([first.drain(), second.drain(), observer.drain()]);
          assert.deepEqual(queued.toSorted(), expected.toSorted());
          assert.deepEqual(observed, expected);
          assert.equal(first.getReceived() + second.getReceived(), expected.length);
          assert.equal(observer.getReceived(), expected.length);
        } finally {
          clearTimeout(timer);
          for (const subscription of [first, second, observer]) subscription.unsubscribe();
        }
      } finally {
        await subscribers.close();
      }
    } finally {
      await publisher.close();
      await broker.stop();
    }
  });
