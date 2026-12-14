import assert from 'node:assert/strict';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import {
  CONTRACT_AGENT_MESSAGING,
  CONTRACT_CONTEXT_PROVIDER,
  CONTRACT_DLP_SANITIZER,
  CONTRACT_HARNESS_DISCOVERY,
  CONTRACT_POLICY_GUARD,
  CONTRACT_VOICE_PROFILE,
  contractProvidersDir,
  invokeSingleton,
  registerAgentBusSpiProviders,
  registerSpiProviderDescriptor,
  resolveVoiceDirectivesViaSpi,
  spiSocketPath,
} from '../lib/spi-port.mjs';

/** @typedef {{root: string, pluginRoot: string, env: { HOME: string, HARNESS_SPI_HOME: string }}} IsolatedRegistry */

/** @param {import('node:test').TestContext} t @returns {IsolatedRegistry} */
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-spi-boundary-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const pluginRoot = join(root, 'plugin');
  mkdirSync(join(pluginRoot, 'scripts'), { recursive: true });
  return { root, pluginRoot, env: { HOME: root, HARNESS_SPI_HOME: join(root, 'spi') } };
}

test('SPI provider installation advertises exec-only and trusted hybrid launch bindings', t => {
  const { pluginRoot, env } = fixture(t);
  assert.equal(registerAgentBusSpiProviders({ pluginRoot, env }).reason, 'spi-provider.mjs missing');
  const wrapper = join(pluginRoot, 'scripts', 'spi-provider.mjs');
  writeFileSync(wrapper, 'export {};');
  const contracts = [
    CONTRACT_AGENT_MESSAGING, CONTRACT_CONTEXT_PROVIDER, CONTRACT_POLICY_GUARD, CONTRACT_DLP_SANITIZER,
  ];
  const fallback = registerAgentBusSpiProviders({ env, pluginRoot, trustedBinary: 'relative-fixture' });
  assert.equal(fallback.ok, true);
  assert.deepEqual(fallback.files.map(file => JSON.parse(readFileSync(file, 'utf8')).contract), contracts);
  const descriptorFile = join(contractProvidersDir(CONTRACT_AGENT_MESSAGING, env), 'agent-bus.json');
  const standalone = JSON.parse(readFileSync(descriptorFile, 'utf8'));
  assert.equal(standalone.transport, 'exec');
  assert.deepEqual(standalone.exec.args, [wrapper]);
  assert.equal(standalone.health.path, wrapper);
  assert(!standalone.features.includes('watch-events'));

  const trusted = registerAgentBusSpiProviders({ env, pluginRoot, trustedBinary: process.execPath });
  assert.deepEqual(trusted.files, fallback.files);
  const hybrid = JSON.parse(readFileSync(descriptorFile, 'utf8'));
  assert.equal(hybrid.transport, 'hybrid');
  assert.deepEqual(hybrid.opRouting.send, ['ipc', 'exec']);
  assert.equal(hybrid.transports.ipc.sessionBound, true);
  assert.equal(hybrid.transports.ipc.socketPath, spiSocketPath(env));
  assert.equal(hybrid.transports.exec.command, process.execPath);
  assert.deepEqual(hybrid.transports.exec.args, ['spi', 'exec']);
  assert(hybrid.features.includes('watch-events'));
  assert.equal(registerAgentBusSpiProviders({
    env: { ...env, HARNESS_SPI_NO_REGISTER: '1' }, pluginRoot,
  }).skipped, true);
});

test('SPI exec reports transport and framing failures and strips inherited session bindings', t => {
  const { root, env } = fixture(t);
  const command = process.execPath;
  const contract = CONTRACT_HARNESS_DISCOVERY;
  const binding = 'HARNESS_SPI_SESSION_BINDING';
  const script = `
    const { readFileSync } = require('node:fs');
    const request = JSON.parse(readFileSync(0, 'utf8'));
    process.stdout.write(JSON.stringify({ ok: true, result: {
      request, inheritedBinding: Object.hasOwn(process.env, '${binding}')
    }}));
  `;
  assert.throws(() => registerSpiProviderDescriptor({
    id: 'provider', contract, transport: 'exec', exec: { command, env: { [binding]: 'fixture' } },
  }, { env }), /never be persisted/);
  registerSpiProviderDescriptor({
    id: 'provider', contract, transport: 'hybrid',
    transports: { ipc: {}, exec: { command, args: ['-e', script] } },
    opRouting: { detect: ['ipc', 'exec'] },
  }, { env });
  const params = { scope: 'project' };
  const response = invokeSingleton(contract, 'detect', params,
    { env: { ...env, [binding]: 'fixture' }, workspaceRoot: root, caller: 'fixture-caller', timeoutMs: 2_000 });
  assert.equal(response.ok, true);
  assert.equal(response.transport, 'exec');
  assert.deepEqual(response.result.request.params, params);
  assert.deepEqual(response.result.request.context, { caller: 'fixture-caller', workspace: root, deadlineMs: 2_000 });
  assert.equal(response.result.request.contract, contract);
  assert.equal(response.result.request.spi, '0.2');
  assert.equal(response.result.inheritedBinding, false);

  for (const [args, code] of [
    [['-e', 'void 0'], 'INTERNAL'],
    [['-e', 'process.stdout.write("{")'], 'SCHEMA_MISMATCH'],
    [['-e', 'process.stdout.write(JSON.stringify({ ok: false }))'], 'INTERNAL'],
    [['-e', 'process.stdout.write(JSON.stringify({ ok: false, error: { code: "INVALID_PARAMS" } }))'], 'INVALID_PARAMS'],
  ]) {
    registerSpiProviderDescriptor({ id: 'provider', contract, transport: 'exec', exec: { command, args } }, { env });
    assert.equal(invokeSingleton(contract, 'detect', {}, { env }).error.code, code);
  }
  registerSpiProviderDescriptor({
    id: 'provider', contract, transport: 'exec', exec: { command: join(root, 'missing-executable') },
  }, { env });
  assert.equal(invokeSingleton(contract, 'detect', {}, { env }).error.retryable, true);
});

test('SPI static discovery derives harness homes and state providers expose explicit operations', t => {
  const { root, env } = fixture(t);
  const contract = CONTRACT_HARNESS_DISCOVERY;
  registerSpiProviderDescriptor({
    id: 'inventory', contract, transport: 'static',
    static: { detect: { harnesses: { local: { configDir: '~/fixture' }, absent: {} } } },
  }, { env });
  const home = join(root, 'fixture');
  assert.deepEqual(invokeSingleton(contract, 'resolve-homes', {}, { env }).result, {
    homes: { local: home }, updatedAt: null,
  });
  assert.deepEqual(invokeSingleton(contract, 'get-harness', { id: 'local' }, { env }).result,
    { harness: { configDir: home } });
  assert.deepEqual(invokeSingleton(contract, 'get-harness', { id: 'missing' }, { env }).result,
    { harness: null });

  registerSpiProviderDescriptor({
    id: 'inventory', contract, transport: 'state', state: { registryFile: '~/inventory.json' },
  }, { env });
  assert.match(invokeSingleton(contract, 'inspect', {}, { env }).error.message, /missing state file/);
  writeFileSync(join(root, 'inventory.json'), JSON.stringify({ inspect: { location: '~/fixture' } }));
  assert.deepEqual(invokeSingleton(contract, 'inspect', {}, { env }).result, { location: home });

  registerSpiProviderDescriptor({ id: 'inventory', contract, transport: 'state' }, { env });
  assert.match(invokeSingleton(contract, 'inspect', {}, { env }).error.message, /not configured/);
});

test('SPI voice guidance preserves provider and fallback attribution for reviewed output', t => {
  const { env } = fixture(t);
  const styled = { ...env, AGENT_BUS_COMMUNICATION_STYLE: 'review' };
  assert.equal(resolveVoiceDirectivesViaSpi({ env }).result.systemPrompt, '');
  const fallback = resolveVoiceDirectivesViaSpi({ env: styled }, () => ({ systemPrompt: 'Use fixtures.' }));
  assert.equal(fallback.fromSpi, false);
  assert.match(fallback.result.systemPrompt, /Report the finding.*Use fixtures\./);
  registerSpiProviderDescriptor({
    id: 'voice', contract: CONTRACT_VOICE_PROFILE, transport: 'static',
    features: ['get-profile', 'render-directives'],
    static: { 'render-directives': { systemPrompt: 'Use fixtures.' } },
  }, { env });
  const resolved = resolveVoiceDirectivesViaSpi({ env: styled });
  assert.equal(resolved.provider, 'voice');
  assert.equal(resolved.fromSpi, true);
  assert.equal(resolved.result.systemPrompt, fallback.result.systemPrompt);
});
