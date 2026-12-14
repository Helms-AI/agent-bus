import assert from 'node:assert/strict';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream filtered mirror copies only its configured source and preserves sequence metadata',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_SOURCE';
      const mirror = 'FIXTURE_MIRROR';
      const matching = 'fixture.feed.review';
      const other = 'fixture.feed.other';
      await manager.streams.add({ name: stream, subjects: ['fixture.feed.>'], storage: StorageType.Memory });
      await manager.streams.add({
        name: mirror,
        storage: StorageType.Memory,
        allow_direct: true,
        mirror: { name: stream, filter_subject: matching },
      });
      const admitted = await js.publish(matching, Buffer.from('retained'));
      await js.publish(other, Buffer.from('excluded'));
      let copied;
      for (let attempt = 0; attempt < 60; attempt += 1) {
        copied = await manager.direct.getMessage(mirror, { last_by_subj: matching });
        if (copied) break;
        await delay(25);
      }
      assert(copied, 'filtered copy did not reach the mirror');
      assert.equal(copied.seq, admitted.seq);
      assert.equal(copied.subject, matching);
      assert.equal(copied.string(), 'retained');
      assert.equal(await manager.direct.getMessage(mirror, { last_by_subj: other }), null);
      assert.equal((await manager.streams.info(mirror)).state.messages, 1);

      const updated = await manager.streams.update(stream, {
        description: 'fixture source retained',
        metadata: { schema: 'fixture' },
      });
      assert.equal(updated.config.description, 'fixture source retained');
      assert.equal(updated.config.metadata.schema, 'fixture');
      assert.equal((await manager.streams.info(stream)).state.messages, 2);
      await assert.rejects(manager.streams.purge(stream, { keep: 1, seq: 2 }), /mutually exclusive/);
      assert.equal(await manager.streams.delete(mirror), true);
      assert.equal(await manager.streams.delete(stream), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });

test('JetStream consumer administration updates durable filters and resumes a paused consumer',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    const connection = await connect({ servers: broker.servers, timeout: 2_000 });
    try {
      const js = jetstream(connection);
      const manager = await jetstreamManager(connection);
      const stream = 'FIXTURE_FILTERS';
      const name = 'reviewer';
      const oldFilter = 'fixture.filters.old';
      const newFilter = 'fixture.filters.new';
      await manager.streams.add({ name: stream, subjects: ['fixture.filters.>'], storage: StorageType.Memory });
      await manager.consumers.addOrUpdate(stream, {
        durable_name: name,
        ack_policy: 'explicit',
        filter_subject: oldFilter,
        metadata: { scope: 'fixture' },
      });
      const updated = await manager.consumers.update(stream, name, {
        filter_subjects: [newFilter], description: 'updated fixture filter',
      });
      assert.deepEqual(updated.config.filter_subjects, [newFilter]);
      assert.equal(updated.config.description, 'updated fixture filter');
      assert.equal(updated.config.filter_subject, undefined);
      const paused = await manager.consumers.pause(stream, name, new Date(Date.now() + 20_000));
      assert.equal(paused.paused, true);
      assert.equal((await manager.consumers.info(stream, name)).paused, true);
      assert.equal((await manager.consumers.resume(stream, name)).paused, false);
      await js.publish(oldFilter, Buffer.from('ignored'));
      await js.publish(newFilter, Buffer.from('accepted'));
      const consumer = await js.consumers.get(stream, name);
      const item = await consumer.next({ expires: 2_000 });
      assert(item);
      assert.equal(item.subject, newFilter);
      assert.equal(item.string(), 'accepted');
      assert.equal(await item.ackAck(), true);
      assert.equal(await consumer.delete(), true);
    } finally {
      await connection.close();
      await broker.stop();
    }
  });
