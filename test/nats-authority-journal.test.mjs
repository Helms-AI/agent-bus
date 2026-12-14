import assert from 'node:assert/strict';
import { test } from 'node:test';
import { provisionNatsStreams, serveNatsAuthority } from '../lib/adapters/nats-authority.mjs';
import { subjects } from '../lib/adapters/nats-subjects.mjs';
import { openJetStream } from '../lib/nats-client.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS authority refuses startup on incompatible records in a disposable journal',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const writer = await openJetStream({ servers: broker.servers });
      try {
        const initial = 'a'.repeat(64);
        const next = 'b'.repeat(64);
        const first = { v: 1, kind: 'protocol', previous: initial, ref: { sequence: 1, revision: next } };
        const fixtures = [
          { namespace: 'fixture_version', records: [{ v: 2, kind: 'fixture' }], error: /unsupported event/ },
          { namespace: 'fixture_kind', records: [{ v: 1, kind: 'fixture' }], error: /unsupported NATS event kind/ },
          { namespace: 'fixture_binding', records: [
            { v: 1, kind: 'binding', endpoint: 'endpoint', principal: 'agent' },
            { v: 1, kind: 'binding', endpoint: 'endpoint', principal: 'alternate' },
          ], error: /invalid NATS session binding/ },
          { namespace: 'fixture_fence_shape', records: [
            { ...first, ref: { sequence: 0, revision: next } },
          ], error: /do not form a chain/ },
          { namespace: 'fixture_fence_order', records: [
            first, { ...first, ref: { sequence: 1, revision: initial } },
          ], error: /strictly monotonic/ },
          { namespace: 'fixture_fence_continuity', records: [
            first, { ...first, ref: { sequence: 2, revision: 'c'.repeat(64) } },
          ], error: /do not form a chain/ },
        ];
        for (const fixture of fixtures) {
          const config = { servers: broker.servers, namespace: fixture.namespace };
          const path = subjects(config.namespace);
          await provisionNatsStreams({ config });
          for (const record of fixture.records) {
            await writer.js.publish(path.events, Buffer.from(JSON.stringify(record)));
          }
          const signal = AbortSignal.timeout(1_000);
          let ready = false;
          await assert.rejects(serveNatsAuthority({
            config, signal, onReady: () => { ready = true; },
          }), { code: 'invalid_log', message: fixture.error });
          assert.equal(ready, false);
          assert.equal((await writer.jsm.streams.info(path.stream)).state.messages, fixture.records.length);
        }
      } finally {
        await writer.close();
      }
    } finally {
      await broker.stop();
    }
  });
