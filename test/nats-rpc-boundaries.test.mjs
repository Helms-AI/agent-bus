import assert from 'node:assert/strict';
import { test } from 'node:test';
import { NatsAdapter } from '../lib/adapters/nats.mjs';
import { agentToken } from '../lib/adapters/nats-subjects.mjs';
import { openNats } from '../lib/nats-client.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS RPC rejects corrupt authority replies and preserves typed failures without resubmitting',
  { skip: !binary, timeout: 8_000 }, async () => {
    const server = await startJetStreamServer();
    const config = { servers: server.servers, namespace: 'rpc_fixture', rpc_timeout_ms: 1_300 };
    const name = 'fixture';
    const adapter = new NatsAdapter({ agent: name, config });
    try {
      const authority = await openNats(config);
      try {
        /** @type {Array<{code: string, response: Buffer}>} */
        const replies = [
          { code: 'nats_unavailable', response: Buffer.alloc(0) },
          { code: 'bad_response', response: Buffer.from('{missing-fields') },
          { code: 'bad_response', response: Buffer.from(JSON.stringify({ v: 2, result: 'wrong version' })) },
          { code: 'fixture_denied', response: Buffer.from(JSON.stringify({
            v: 1, error: { code: 'fixture_denied', message: 'fixture refused' },
          })) },
        ];
        let received = 0;
        const subscription = authority.nc.subscribe(adapter.paths.rpc + agentToken(name), {
          callback(error, message) {
            assert.ifError(error);
            const position = received;
            assert.deepEqual(message.json(), { v: 1, op: 'fixture', input: { fixture: position } });
            const reply = replies[position];
            assert(reply);
            received += 1;
            assert(message.respond(reply.response));
          },
        });
        try {
          await authority.nc.flush();
          for (const [position, reply] of replies.entries()) {
            await assert.rejects(adapter.rpc('fixture', { fixture: position }), { code: reply.code });
          }
          assert.equal(received, replies.length);
        } finally {
          subscription.unsubscribe();
        }
      } finally {
        await authority.close();
      }
    } finally {
      await adapter.close();
      await server.stop();
    }
  });
