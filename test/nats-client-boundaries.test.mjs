import assert from 'node:assert/strict';
import { randomBytes } from 'node:crypto';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { NatsConnectionPool, NatsKvClient, natsPoolKey } from '../lib/kv-nats.mjs';
import { openJetStream, openNats, validateNatsConfig } from '../lib/nats-client.mjs';
import { binary, freePort, startBrokerOnConfig } from './helpers/nats-server.mjs';

test('NATS config rejects invalid endpoints, authentication mixtures and transport bounds', () => {
  for (const [config, message] of [
    [{ servers: [] }, /nonempty list/],
    [{ servers: ['invalid-url'] }, /Invalid NATS server URL/],
    [{ servers: ['https://localhost:4222'] }, /configure credentials separately/],
    [{ servers: ['nats://account@localhost:4222'] }, /configure credentials separately/],
    [{ servers: ['nats://localhost:4222/path'] }, /configure credentials separately/],
    [{ servers: ['nats://localhost:4222?query=1'] }, /configure credentials separately/],
    [{ servers: ['nats://localhost:4222#section'] }, /configure credentials separately/],
    [{ token_env: 'invalid-name' }, /environment variable name/],
    [{ user_env: 'TEST_USER' }, /supply both username and password/],
    [{ token_env: 'TEST_TOKEN', creds_file_env: 'TEST_CREDS' }, /one NATS authentication method/],
    [{ provision: 'false' }, /provision must be a boolean/],
    [{ namespace: 'invalid.namespace' }, /Invalid Agent Bus NATS namespace/],
    [{ bucket: 'invalid.bucket' }, /Invalid JetStream bucket/],
    [{ tls: null }, /Invalid NATS TLS/],
    [{ tls: [] }, /Invalid NATS TLS/],
    [{ tls: { unexpected: 'somewhere' } }, /Invalid NATS TLS/],
    [{ tls: { cert_file: 'fixture.crt' } }, /Invalid NATS TLS/],
    [{ timeout_ms: 0 }, /NATS timeout/],
    [{ rpc_timeout_ms: 120_001 }, /NATS timeout/],
    [{ replicas: 6 }, /JetStream replicas/],
  ]) {
    assert.throws(() => validateNatsConfig(config), { code: 'bad_config', message });
  }

  const allowed = {
    servers: ['nats://localhost:4222/', 'tls://localhost:4223'],
    provision: false,
    namespace: 'isolated',
    bucket: 'disposable',
    tls: { ca_file: 'fixture.crt', cert_file: 'client.crt', key_file: 'client.key' },
    timeout_ms: 1,
    rpc_timeout_ms: 120_000,
    replicas: 5,
  };
  assert.equal(validateNatsConfig(allowed), allowed);
});

test('NATS validates reply inbox and missing auth before dialing', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'agent-bus-credentials-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const credsPath = join(dir, 'absent.creds');
  await assert.rejects(openNats({ inbox_prefix: '_INBOX.>' }), {
    code: 'bad_config', message: /Invalid NATS reply inbox prefix/,
  });
  await assert.rejects(openNats({ token_env: 'TEST_TOKEN' }, { env: {} }), {
    code: 'credential_missing', message: /TEST_TOKEN/,
  });
  await assert.rejects(openNats({ creds_file_env: 'TEST_CREDS' }, { env: { TEST_CREDS: credsPath } }), {
    code: 'ENOENT',
  });
});

test('NATS pool keys distinguish auth material, certificate configuration and connection policy', t => {
  const dir = mkdtempSync(join(tmpdir(), 'agent-bus-pool-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const credentialFile = join(dir, 'fixture.creds');
  const config = { creds_file_env: 'TEST_CREDS', tls: { ca_file: 'fixture.crt' } };
  const env = { TEST_CREDS: credentialFile };
  const missing = natsPoolKey(config, { env });
  writeFileSync(credentialFile, 'first fixture value');
  const original = natsPoolKey(config, { env });
  assert.notEqual(original, missing);
  writeFileSync(credentialFile, 'second fixture value');
  assert.notEqual(natsPoolKey(config, { env }), original);
  assert.notEqual(natsPoolKey(config, { env }), natsPoolKey(config, { env: {} }));
  assert.notEqual(natsPoolKey(config, { env }), natsPoolKey({ ...config, tls: {} }, { env }));
  const tokenConfig = { token_env: 'TEST_TOKEN' };
  assert.notEqual(natsPoolKey(tokenConfig, { env: { TEST_TOKEN: 'first value' } }),
    natsPoolKey(tokenConfig, { env: { TEST_TOKEN: 'second value' } }));
  assert.throws(() => new NatsConnectionPool({ open: null }), { code: 'bad_config' });
  assert.throws(() => new NatsKvClient({}), { code: 'bad_config' });
});

test('token-authenticated core NATS and JetStream use the disposable broker', { skip: !binary }, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'agent-bus-token-auth-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const port = await freePort();
  const auth = randomBytes(24).toString('hex');
  const configFile = join(dir, 'broker.conf');
  writeFileSync(configFile, JSON.stringify({
    host: '127.0.0.1',
    port,
    jetstream: { store_dir: join(dir, 'data') },
    authorization: { token: auth },
  }), { mode: 0o600 });
  const broker = await startBrokerOnConfig(configFile);
  try {
    const config = {
      servers: ['nats://127.0.0.1:' + port],
      token_env: 'TEST_TOKEN',
      inbox_prefix: '_INBOX.fixture',
    };
    const env = { TEST_TOKEN: auth };
    const core = await openNats(config, { env });
    try {
      await core.nc.flush();
      assert.equal(core.nc.isClosed(), false);
    } finally {
      await core.close();
    }
    assert.equal(core.nc.isClosed(), true);

    const stream = await openJetStream(config, { env });
    try {
      const bucket = 'fixture_bucket';
      const kv = await stream.kv(bucket, { create: true, history: 2 });
      await kv.put('fixture', Buffer.from('retained'));
      const recovered = await (await stream.kv(bucket)).get('fixture');
      assert.equal(recovered?.string(), 'retained');
    } finally {
      await stream.close();
    }
  } finally {
    await broker.stop();
  }
});
