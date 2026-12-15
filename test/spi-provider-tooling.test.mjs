import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHmac, randomBytes } from 'node:crypto';
import { test } from 'node:test';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { handleSpiRequest } from '../plugins/agent-bus/scripts/spi-provider.mjs';

const script = fileURLToPath(new URL('../plugins/agent-bus/scripts/spi-provider.mjs', import.meta.url));

/**
 * @param {string} contract
 * @param {string} op
 * @param {object} [params]
 * @param {NodeJS.ProcessEnv} [env]
 */
function call(contract, op, params = {}, env = {}) {
  const reply = handleSpiRequest({ id: 'fixture', spi: '0.2', contract, op, params }, env);
  assert.equal(reply.id, 'fixture');
  assert.equal(reply.spi, '0.2');
  return reply;
}

test('SPI exec reports malformed requests without invoking a provider', () => {
  const empty = spawnSync(process.execPath, [script], { input: ' \n ', encoding: 'utf8' });
  assert.equal(empty.status, 0, empty.stderr);
  assert.equal(empty.stdout, '');
  const malformed = spawnSync(process.execPath, [script], { input: '{invalid}\n{\n', encoding: 'utf8' });
  assert.equal(malformed.status, 0, malformed.stderr);
  const replies = malformed.stdout.trim().split('\n').map(line => JSON.parse(line));
  assert.equal(replies.length, 2);
  for (const reply of replies) {
    assert.equal(reply.spi, '0.2');
    assert.equal(reply.id, 'parse-error');
    assert.equal(reply.ok, false);
    assert.equal(reply.error.code, 'INVALID_REQUEST');
    assert.equal(reply.error.retryable, false);
  }
});

test('SPI validates required parameters and rejects unknown operations in every fallback contract', () => {
  for (const [contract, ops] of [
    ['policy-guard@1', ['evaluate-command', 'evaluate-network', 'evaluate-file-write']],
    ['dlp-sanitizer@0.1', ['scan-payload', 'redact-payload']],
    ['agent-messaging@1', ['webhook-verify']],
  ]) {
    for (const op of ops) {
      const rejected = call(contract, op);
      assert.equal(rejected.ok, false, op);
      assert.equal(rejected.error?.code, 'INVALID_PARAMS', op);
      assert.equal(rejected.error?.retryable, false, op);
    }
  }
  for (const contract of ['policy-guard@1', 'dlp-sanitizer@0.1', 'context-provider@1', 'agent-messaging@1']) {
    assert.equal(call(contract, 'fixture.unsupported').error?.code, 'UNSUPPORTED_OP');
  }
  assert.equal(call('context-provider@1', 'collect', { maxTokens: 1.5 }).error?.code, 'INVALID_PARAMS');
  for (const op of ['scan-payload', 'redact-payload']) {
    assert.equal(call('dlp-sanitizer@0.1', op, { payload: ['invalid type'] }).error?.code, 'INVALID_PARAMS');
  }
});

test('policy fallback rejects malformed URLs and protects sensitive file paths without opening them', () => {
  const policy = 'policy-guard@1';
  assert.equal(call(policy, 'evaluate-network', { url: 'not a URL' }).result?.decision, 'deny');
  assert.equal(call(policy, 'evaluate-network', { url: 'http://example.test/' }).result?.decision, 'ask');
  assert.equal(call(policy, 'evaluate-network', { url: 'http://localhost/' }).result?.decision, 'allow');
  for (const path of ['.env.development', 'fixture.key', 'fixture.p12', 'fixture.pfx', 'fixture.pem']) {
    assert.equal(call(policy, 'evaluate-file-write', { path }).result?.ruleId, 'agent-bus-secret-file-write');
  }
  for (const path of ['settings.json', 'settings.local.json', '.mcp.json']) {
    assert.equal(call(policy, 'evaluate-file-write', { path }).result?.decision, 'ask');
  }
});

test('DLP recursively redacts sensitive fields and preserves existing redactions', () => {
  const contract = 'dlp-sanitizer@0.1';
  const payload = { entries: [
    { privateKey: 'synthetic field', publicNote: 'keep this' },
    { privateKey: '[redacted]' },
    { shared_secret: null },
    'plain string',
  ] };
  const scan = call(contract, 'scan-payload', { payload, failOnSeverity: 'critical' });
  assert.equal(scan.result?.decision, 'deny');
  assert.equal(scan.result?.findingCount, 1);
  assert.equal(scan.result?.findings[0]?.path, 'payload.entries[0].privateKey');
  assert.equal(scan.result?.findings[0]?.matchPreview, '***');
  const redacted = call(contract, 'redact-payload', { payload, replacement: '[fixture masked]' });
  assert.equal(redacted.result?.changed, true);
  assert.deepEqual(redacted.result?.redactedPayload, {
    entries: [
      { privateKey: '[fixture masked]', publicNote: 'keep this' },
      { privateKey: '[redacted]' },
      { shared_secret: null },
      'plain string',
    ],
  });
  assert.equal(payload.entries[0].privateKey, 'synthetic field');
  const clean = call(contract, 'redact-payload', { text: 'plain text' });
  assert.equal(clean.result?.clean, true);
  assert.equal(clean.result?.changed, false);
});

test('webhook verification checks timestamps and uses only the referenced synthetic credential', () => {
  const contract = 'agent-messaging@1';
  const op = 'webhook-verify';
  const payload = '{"fixture":true}';
  const hmacKey = randomBytes(16).toString('hex');
  const secretRef = 'FIXTURE_WEBHOOK_KEY';
  const current = String(Math.floor(Date.now() / 1000));
  const mac = createHmac('sha256', hmacKey).update(`${current}.${payload}`).digest('hex');
  const signature = `sha256=${mac}`;
  const params = { payload, signature, headers: { 'x-agent-bus-timestamp': current }, secretRef };
  assert.equal(call(contract, op, params).result?.valid, false);
  const env = { [secretRef]: hmacKey };
  const verified = call(contract, op, params, env);
  assert.equal(verified.result?.valid, true);
  assert.equal(verified.result?.keyId, secretRef);
  assert.doesNotMatch(JSON.stringify(verified), new RegExp(hmacKey));
  assert.equal(call(contract, op, { ...params, timestamp: 'invalid' }, env).result?.reason, 'invalid timestamp');
  assert.equal(call(contract, op, { ...params, timestamp: '1' }, env).result?.reason, 'timestamp outside skew window');
  assert.equal(call(contract, op, { ...params, signature: signature.slice(0, -1) }, env).result?.reason, 'signature mismatch');
});

test('SPI exec falls back to disconnected status when a local fixture returns unusable output', (t) => {
  const home = mkdtempSync(join(tmpdir(), 'agent-bus-spi-tooling-'));
  t.after(() => rmSync(home, { recursive: true, force: true }));
  const companion = join(home, 'fixture-provider');
  writeFileSync(companion, `#!${process.execPath}
if (process.argv[2] === '--version') {
  console.log(JSON.stringify({ version: '2.16.0', wire_version: '1.4.0' }));
} else {
  let request = '';
  process.stdin.on('data', chunk => { request += chunk; });
  process.stdin.on('end', () => {
    const value = JSON.parse(request);
    if (value.id === 'malformed') console.log('not valid wire JSON');
    else if (value.id === 'foreign') {
      console.log(JSON.stringify({ spi: '0.2', id: value.id, provider: 'unrelated', ok: true,
                                   result: { connected: true } }));
    }
  });
}
`, { mode: 0o700 });
  const input = ['malformed', 'foreign', 'empty'].map(id => JSON.stringify({
    spi: '0.2', id, contract: 'agent-messaging@1', op: 'status', params: {},
  })).join('\n');
  const result = spawnSync(process.execPath, [script], {
    cwd: home, encoding: 'utf8', input,
    env: { HOME: home, USERPROFILE: home, PATH: '', AGENT_BUS_BIN: companion, AGENT_BUS_NO_REGISTER: '1' },
  });
  assert.equal(result.status, 0, result.stderr);
  const replies = result.stdout.trim().split('\n').map(line => JSON.parse(line));
  assert.deepEqual(replies.map(reply => reply.id), ['malformed', 'foreign', 'empty']);
  for (const reply of replies) {
    assert.equal(reply.provider, 'agent-bus');
    assert.equal(reply.result.connected, false);
  }
});

test('SPI DLP honors severity escalation for legacy fields and guard accepts benign commands', () => {
  const fixtureMaterial = randomBytes(16).toString('hex');
  const text = ['token', fixtureMaterial].join(': ');
  const contract = 'dlp-sanitizer@0.1';
  const review = call(contract, 'scan-payload', { fields: { note: text }, failOnSeverity: 'critical' });
  assert.equal(review.result?.decision, 'ask');
  assert.equal(review.result?.findings[0]?.path, 'fields.note');
  assert.doesNotMatch(JSON.stringify(review), new RegExp(fixtureMaterial));
  const deny = call(contract, 'scan-payload', { fields: { note: text } });
  assert.equal(deny.result?.decision, 'deny');
  const redacted = call(contract, 'redact-payload', { text });
  assert.equal(redacted.result?.changed, true);
  assert.doesNotMatch(redacted.result?.redactedText, new RegExp(fixtureMaterial));

  const command = call('policy-guard@1', 'evaluate-command', { command: 'printf fixture' });
  assert.equal(command.result?.decision, 'allow');
  const url = new URL('https://example.test/');
  url.username = 'fixture';
  const embedded = call('policy-guard@1', 'evaluate-network', { url: url.href });
  assert.equal(embedded.result?.ruleId, 'agent-bus-url-embedded-credentials');
});
