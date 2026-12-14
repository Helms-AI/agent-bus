import assert from 'node:assert/strict';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { createEnvelope } from '../lib/envelope.mjs';
import { NatsAdapter } from '../lib/adapters/nats.mjs';
import { provisionNatsStreams, serveNatsAuthority } from '../lib/adapters/nats-authority.mjs';
import { subjects } from '../lib/adapters/nats-subjects.mjs';
import { openJetStream } from '../lib/nats-client.mjs';
import { binary, freePort, natsFixture, startBrokerOnConfig, startJetStreamServer } from './helpers/nats-server.mjs';

test('NATS authority rejects an incompatible journal or nonce store without replacing it',
  { skip: !binary, timeout: 10_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const config = { servers: broker.servers, namespace: 'fixture_provision' };
      const paths = subjects(config.namespace);
      const connection = await openJetStream(config);
      try {
        const journal = {
          name: paths.stream, subjects: [paths.events], storage: 'file',
          retention: 'limits', discard: 'new', deny_delete: true, deny_purge: true,
        };
        await connection.jsm.streams.add({ ...journal, storage: 'memory' });
        await assert.rejects(provisionNatsStreams({ config }), { code: 'bad_stream', message: /immutable file-backed/ });
        assert.equal((await connection.jsm.streams.info(paths.stream)).config.storage, 'memory');
        assert.equal(await connection.jsm.streams.delete(paths.stream), true);
        await connection.jsm.streams.add(journal);
        const nonceStream = 'ABNONCE_' + config.namespace;
        await connection.jsm.streams.add({
          name: nonceStream, subjects: [config.namespace + '.nonces.*'], storage: 'file',
          retention: 'limits', discard: 'new', max_age: 90_000_000_000,
        });
        await assert.rejects(provisionNatsStreams({ config }), { code: 'bad_stream', message: /protected stream/ });
        assert.equal((await connection.jsm.streams.info(nonceStream)).config.deny_purge, false);
        assert.equal(await connection.jsm.streams.delete(nonceStream), true);
        assert.deepEqual(await provisionNatsStreams({ config }), { event_stream: paths.stream, nonce_stream: nonceStream });
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });

test('NATS authority bounds each history page to the broker budget and advances by message cursor',
  { skip: !binary, timeout: 10_000 }, async () => {
    const root = mkdtempSync(join(tmpdir(), 'agent-bus-nats-page-'));
    try {
      const port = await freePort();
      const file = join(root, 'broker.conf');
      writeFileSync(file, JSON.stringify({
        host: '127.0.0.1', port, max_payload: 4_096, jetstream: { store_dir: join(root, 'data') },
      }), { mode: 0o600 });
      const broker = await startBrokerOnConfig(file);
      try {
        const config = { servers: ['nats://127.0.0.1:' + port], namespace: 'fixture_page', provision: true };
        const controller = new AbortController();
        const readiness = Promise.withResolvers();
        const status = serveNatsAuthority({ config, signal: controller.signal, onReady: readiness.resolve });
        const author = new NatsAdapter({ agent: 'author', config });
        const reader = new NatsAdapter({ agent: 'reader', config });
        try {
          await Promise.race([readiness.promise, status]);
          const sent = [];
          for (let row = 0; row < 6; row += 1) {
            const item = createEnvelope({
              from: 'author', to: 'reader', marker: 'PROGRESS', subject: 'fixture page',
              body: `Record ${row} ` + 'x'.repeat(850),
            });
            await author.send(item);
            sent.push(item.id);
          }
          const first = await reader.rpc('history', { box: 'inbox', limit: 6, address: 'reader' });
          assert.equal(first.more, true);
          assert(first.messages.length > 0 && first.messages.length < sent.length);
          assert.deepEqual(first.messages.map(item => item.envelope.id), sent.slice(0, first.messages.length));
          const rest = await reader.history({ limit: 6 }, first.messages.at(-1).cursor);
          assert.deepEqual(rest.map(item => item.envelope.id), sent.slice(first.messages.length));
          assert.deepEqual((await reader.history()).map(item => item.envelope.id), sent);
          assert.deepEqual((await author.history({ box: 'outbox' })).map(item => item.envelope.id), sent);
        } finally {
          controller.abort();
          await Promise.all([status, author.close(), reader.close()]);
        }
      } finally {
        await broker.stop();
      }
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });

test('NATS authority preserves legitimate archived-room notices and returns typed input errors',
  { skip: !binary, timeout: 10_000 }, async () => {
    const fixture = await natsFixture();
    try {
      const { a, b } = fixture.adapters;
      const name = 'fixture-room';
      await a.createRoom({ name, private: true });
      await a.invite(name, [b.agent]);
      await b.join(name);
      await assert.rejects(a.rpc('update', { name }), { code: 'bad_room', message: /no room updates/ });
      await assert.rejects(a.rpc('update', { name, purpose: 17 }), { code: 'bad_room', message: /purpose/ });
      await assert.rejects(b.rpc('history', { limit: 0 }), { code: 'bad_limit' });
      await assert.rejects(a.rpc('unsupported', { name }), { code: 'bad_operation' });

      const archive = await a.archive(name);
      assert.equal(archive.state, 'archived');
      assert.deepEqual(await a.archive(name), archive);
      const notice = createEnvelope({
        from: a.agent, to: name, room: name, marker: 'ROOM-ARCHIVED', subject: 'fixture notice', body: 'Closed',
      });
      assert.equal((await a.send(notice, { recipients: [b.agent], system: true })).duplicate, false);
      assert.equal((await a.send(notice, { recipients: [b.agent], system: true })).duplicate, true);
      assert.deepEqual((await b.history({ room: name })).map(item => item.envelope.id), [notice.id]);
      await assert.rejects(a.send(createEnvelope({ ...notice, id: 'fixture-new-post', marker: 'PROGRESS' }),
        { recipients: [b.agent] }), { code: 'room_archived' });
    } finally {
      await fixture.cleanup();
    }
  });
