import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream direct callback reads the last record for each subject and signals completion',
  { skip: !binary, timeout: 8_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const js = jetstream(connection);
        const manager = await jetstreamManager(connection);
        const stream = 'FIXTURE_MULTI_DIRECT';
        const alpha = 'fixture.latest.alpha';
        const beta = 'fixture.latest.beta';
        await manager.streams.add({
          name: stream, subjects: ['fixture.latest.>'], allow_direct: true, storage: StorageType.Memory,
        });
        await js.publish(alpha, Buffer.from('old alpha'));
        const retained = await js.publish(beta, Buffer.from('retained beta'));
        const replaced = await js.publish(alpha, Buffer.from('new alpha'));

        /** @type {Array<{seq: number, subject: string, value: string}>} */
        const received = [];
        const completion = Promise.withResolvers();
        const timer = setTimeout(() => completion.reject(new Error('direct batch did not finish')), 2_500);
        try {
          await manager.direct.getLastMessagesFor(stream, {
            multi_last: [alpha, beta],
            timeout: 1_800,
            callback(done, message) {
              if (done?.err) {
                completion.reject(done.err);
              } else if (done) {
                completion.resolve();
              } else {
                received.push({ seq: message.seq, subject: message.subject, value: message.string() });
              }
            },
          });
          await completion.promise;
        } finally {
          clearTimeout(timer);
        }
        assert.deepEqual(received.sort((a, b) => a.seq - b.seq), [
          { seq: retained.seq, subject: beta, value: 'retained beta' },
          { seq: replaced.seq, subject: alpha, value: 'new alpha' },
        ]);
        const absent = await manager.direct.getLastMessagesFor(stream, {
          multi_last: ['fixture.latest.absent'], timeout: 1_500,
        });
        for await (const row of absent) assert.fail(`unexpected result at sequence ${row.seq}`);
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
