import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream push consumers deliver live updates and keep durable ownership separate from binding',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_PUSH';
      const name = 'updates';
      const subject = 'fixture.push.work';
      const delivery = '_INBOX.fixture.push';
      await manager.streams.add({ name: stream, subjects: [subject], storage: StorageType.Memory });
      await manager.consumers.add(stream, {
        durable_name: name,
        deliver_subject: delivery,
        ack_policy: 'explicit',
      });
      await assert.rejects(js.consumers.get(stream, name), /not a pull consumer/);
      const owned = await js.consumers.getPushConsumer(stream, name);
      const bound = await js.consumers.getBoundPushConsumer({ deliver_subject: delivery });
      assert(bound.isPushConsumer());
      assert.equal(bound.isPullConsumer(), false);
      await assert.rejects(bound.info(), /bound consumers cannot info/);
      await assert.rejects(bound.delete(), /bound consumers cannot delete/);
      /** @type {PromiseWithResolvers<{ info: { streamSequence: number }, string(): string, ackAck(): Promise<boolean> }>} */
      const deliveryResult = Promise.withResolvers();
      const consumption = await owned.consume({ callback: message => deliveryResult.resolve(message) });
      const stop = setTimeout(() => deliveryResult.reject(new Error('fixture update did not arrive')), 3_000);
      try {
        await assert.rejects(owned.consume(), /already started/);
        const accepted = await js.publish(subject, Buffer.from('fixture update'));
        const message = await deliveryResult.promise;
        assert.equal(message.info.streamSequence, accepted.seq);
        assert.equal(message.string(), 'fixture update');
        assert.equal(await message.ackAck(), true);
      } finally {
        clearTimeout(stop);
        await consumption.close();
      }
      assert.equal((await owned.info()).num_ack_pending, 0);
      assert.equal((await owned.info(true)).name, name);
      assert.equal(await owned.delete(), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });
