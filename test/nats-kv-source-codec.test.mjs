import assert from 'node:assert/strict';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { connect, jetstream, Kvm, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

/** @template T @param {AsyncIterable<T>} source @returns {Promise<T[]>} */
async function collect(source) {
  const rows = [];
  for await (const item of source) rows.push(item);
  return rows;
}

test('JetStream KV sourcing preserves encoded keys, values and scoped wildcard filters',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const js = jetstream(connection);
        const manager = new Kvm(js);
        const catalog = 'fixture_original';
        const copied = 'fixture_copy';
        const codec = {
          key: {
            /** @param {string} segment @returns {string} */
            encode: segment => Buffer.from(segment, 'utf8').toString('hex'),
            /** @param {string} segment @returns {string} */
            decode: segment => Buffer.from(segment, 'hex').toString('utf8'),
          },
          value: {
            /** @param {Uint8Array | string} value @returns {Uint8Array} */
            encode: value => Buffer.from(Buffer.from(value).toString('base64'), 'utf8'),
            /** @param {Uint8Array} value @returns {Uint8Array} */
            decode: value => Buffer.from(Buffer.from(value).toString('utf8'), 'base64'),
          },
        };
        const source = await manager.create(catalog, { codec, storage: StorageType.Memory, history: 3 });
        const target = await manager.create(copied, {
          codec, storage: StorageType.Memory, history: 3, sources: [{ name: catalog }],
        });
        await source.put('projects.alpha', 'retained alpha');
        await source.put('teams.beta', 'retained beta');
        await source.put('other.gamma', 'excluded from the filters');
        for (let attempt = 0; attempt < 60; attempt += 1) {
          if ((await target.status()).values >= 3) break;
          await delay(25);
        }
        assert.equal((await target.status()).values, 3);
        const filtered = await collect(await target.keys(['projects.>', 'teams.*']));
        assert.deepEqual(filtered.sort(), ['projects.alpha', 'teams.beta']);
        assert.equal((await target.get('projects.alpha'))?.string(), 'retained alpha');
        const native = await (await js.jetstreamManager()).streams.getMessage('KV_' + copied, {
          last_by_subj: '$KV.' + copied + '.' + codec.key.encode('projects') + '.' + codec.key.encode('alpha'),
        });
        assert.equal(native?.string(), Buffer.from('retained alpha').toString('base64'));
        await source.remove('projects.alpha');
        for (let attempt = 0; attempt < 60; attempt += 1) {
          if ((await target.get('projects.alpha'))?.operation === 'PURGE') break;
          await delay(25);
        }
        assert.equal((await target.get('projects.alpha'))?.operation, 'PURGE');
        assert.deepEqual(await collect(await target.keys(['projects.>', 'teams.*'])), ['teams.beta']);
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
