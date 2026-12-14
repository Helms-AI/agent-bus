import assert from 'node:assert/strict';
import { test } from 'node:test';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream publishes a prepared batch only after commit', { skip: !binary, timeout: 10_000 }, async () => {
  const broker = await startJetStreamServer();
  const connection = await connect({ servers: broker.servers, timeout: 2_000 });
  try {
    const js = jetstream(connection);
    const manager = await jetstreamManager(connection);
    const stream = 'FIXTURE_ATOMIC';
    const subject = 'fixture.atomic';
    await manager.streams.add({
      name: stream,
      subjects: [subject],
      storage: StorageType.Memory,
      allow_atomic: true,
    });
    const batch = await js.startBatch(subject, Buffer.from('pending'));
    await batch.add(subject, Buffer.from('validated'), { ack: true });
    batch.add(subject, Buffer.from('approved'));
    await connection.flush();
    assert.equal((await manager.streams.info(stream)).state.messages, 0);
    const committed = await batch.commit(subject, Buffer.from('finished'));
    assert.equal(committed.count, 4);
    assert.equal((await manager.streams.info(stream)).state.messages, 4);
    const stored = [];
    for (let seq = committed.seq - committed.count + 1; seq <= committed.seq; seq += 1) {
      const message = await manager.streams.getMessage(stream, { seq });
      assert(message);
      stored.push(message.string());
    }
    assert.deepEqual(stored, ['pending', 'validated', 'approved', 'finished']);
    assert.throws(() => batch.add(subject, Buffer.from('late')), /batch publisher is done/);
    await assert.rejects(batch.commit(subject, Buffer.from('duplicate')), /batch publisher is done/);
    assert.equal((await manager.streams.info(stream)).state.messages, 4);
  } finally {
    await connection.close();
    await broker.stop();
  }
});
