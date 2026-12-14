import assert from 'node:assert/strict';
import { test } from 'node:test';
import { NatsConnectionPool, NatsKvClient } from '../lib/kv-nats.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('a failed pooled NATS handshake rejects concurrent acquisitions and allows a clean retry', async () => {
  const initial = Promise.withResolvers();
  const outage = new Error('fixture connection unavailable');
  let openings = 0;
  let closed = 0;
  const connection = {
    nc: {},
    async close() { closed += 1; },
    async kv() { return 'fixture bucket'; },
  };
  const pool = new NatsConnectionPool({
    async open() {
      openings += 1;
      return openings === 1 ? initial.promise : connection;
    },
  });
  const config = { namespace: 'retry' };
  const key = pool.keyFor(config);
  const first = pool.acquire(config);
  const second = pool.acquire(config);
  assert.equal(pool.refCount(key), 2);
  initial.reject(outage);
  for (const result of await Promise.allSettled([first, second])) {
    assert.equal(result.status, 'rejected');
    assert.equal(result.reason, outage);
  }
  assert.equal(openings, 1);
  assert.equal(pool.size, 0);

  const recovered = await pool.acquire(config);
  assert.equal(openings, 2);
  assert.equal(await recovered.kv('fixture'), 'fixture bucket');
  await pool.release(key);
  await recovered.release();
  assert.equal(closed, 1);
  assert.equal(pool.refCount(key), 0);
});

test('KV listing works through the bucket-only fallback and preserves filtered keys on a real server',
  { skip: !binary }, async () => {
    const server = await startJetStreamServer();
    const pool = new NatsConnectionPool();
    try {
      const stream = await pool.acquire({ servers: server.servers });
      const bucket = 'fallback_fixture';
      const kv = await stream.kv(bucket, { create: true });
      const client = new NatsKvClient({ kv, bucket });
      assert.throws(() => new NatsKvClient({ kv, bucket: '$invalid' }), { code: 'bad_config' });
      await assert.rejects(client.watch('room', null), { code: 'bad_config' });
      await client.putJson('room.one', { open: true });
      await client.putJson('room.two', { open: false });
      await client.putJson('other.one', { open: true });
      assert.deepEqual((await client.listKeys('room.')).sort(), ['room.one', 'room.two']);
      assert.deepEqual(await client.listKeys('*.two'), ['room.two']);
      await client.delete('room.one', { purge: true });
      assert.deepEqual(await client.listKeys('room.'), ['room.two']);
      await stream.release();
    } finally {
      await pool.closeAll();
      await server.stop();
    }
  });
