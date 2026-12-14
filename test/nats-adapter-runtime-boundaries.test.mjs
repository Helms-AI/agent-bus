import assert from 'node:assert/strict';
import { test } from 'node:test';
import { NatsAdapter } from '../lib/adapters/nats.mjs';
import { binary, natsFixture } from './helpers/nats-server.mjs';

test('NATS enrollment permits an empty grant only for anonymous loopback development', async () => {
  const local = new NatsAdapter({
    agent: 'operator', config: { servers: ['nats://127.0.0.1:4222'] }, env: {},
  });
  assert.deepEqual(await local.mint({ agent: 'fixture' }), { credentials: {} });
  const configuredLogin = new NatsAdapter({
    agent: 'operator', config: { user_env: 'FIXTURE_USER', password_env: 'FIXTURE_PASS' }, env: {},
  });
  await assert.rejects(configuredLogin.mint({ agent: 'fixture' }), { code: 'credential_missing' });
  const remoteConfig = { servers: ['tls://broker.example.test:4222'] };
  const remote = new NatsAdapter({ agent: 'operator', config: remoteConfig, env: {} });
  await assert.rejects(remote.mint({ agent: 'fixture' }), { code: 'credential_missing' });
  await assert.rejects(remote.onEnroll({ config: remoteConfig }), { code: 'grant_malformed' });
  await assert.rejects(new NatsAdapter().rpc('health'), { code: 'no_agent' });
});

test('NATS adapter health reports authority outage and reopens the scoped connection after recovery',
  { skip: !binary, timeout: 8_000 }, async () => {
    const fixture = await natsFixture();
    const adapter = new NatsAdapter({
      agent: 'agent-a',
      config: { ...fixture.configs, rpc_timeout_ms: 650 },
      env: fixture.envFor('agent-a'),
    });
    const reopened = adapter.reopen();
    try {
      assert.deepEqual(reopened.toJSON(), adapter.toJSON());
      assert.equal((await adapter.health()).ok, true);
      await fixture.stopAuthority();
      const failed = await adapter.health();
      assert.equal(failed.ok, false);
      assert.equal(failed.code, 'nats_unavailable');
      assert.match(failed.detail ?? '', /unable to reach the NATS authority/);
      await fixture.startAuthority();
      assert.equal((await reopened.health()).ok, true);
      assert.notEqual((await adapter.connect()).nc, (await reopened.connect()).nc);
    } finally {
      await Promise.all([adapter.close(), reopened.close()]);
      await fixture.cleanup();
    }
  });
