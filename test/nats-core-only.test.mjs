import assert from 'node:assert/strict';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { openJetStream, openNats } from '../lib/nats-client.mjs';
import { jetstream, jetstreamManager } from '../lib/vendor/nats-sdk.mjs';
import { binary, freePort, startBrokerOnConfig } from './helpers/nats-server.mjs';

test('core NATS remains available when JetStream is disabled and persistence calls fail explicitly',
  { skip: !binary, timeout: 8_000 }, async () => {
    const root = mkdtempSync(join(tmpdir(), 'agent-bus-core-only-'));
    try {
      const port = await freePort();
      const file = join(root, 'broker.conf');
      writeFileSync(file, JSON.stringify({ host: '127.0.0.1', port }), { mode: 0o600 });
      const broker = await startBrokerOnConfig(file);
      try {
        const config = { servers: ['nats://127.0.0.1:' + port], timeout_ms: 1_000 };
        const core = await openNats(config);
        try {
          const js = jetstream(core.nc, { timeout: 1_000 });
          await assert.rejects(jetstreamManager(core.nc, { timeout: 1_000 }), /no responders|not enabled/i);
          await assert.rejects(js.publish('fixture.persist', 'fixture write', { retries: 2 }), /not enabled/i);
          const deferred = await openJetStream(config);
          try {
            await assert.rejects(deferred.kv('missing', { create: true }), /no responders|not enabled/i);
          } finally {
            await deferred.close();
          }
          const subject = 'fixture.core';
          const echo = core.nc.subscribe(subject, {
            callback(error, message) {
              assert.ifError(error);
              assert(message.respond(message.data));
            },
          });
          try {
            await core.nc.flush();
            assert.equal((await core.nc.request(subject, 'core remains available')).string(), 'core remains available');
          } finally {
            echo.unsubscribe();
          }
        } finally {
          await core.close();
        }
      } finally {
        await broker.stop();
      }
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
