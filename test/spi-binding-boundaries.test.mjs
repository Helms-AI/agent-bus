import assert from 'node:assert/strict';
import { chmodSync, mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import {
  CONTRACT_AGENT_MESSAGING,
  CONTRACT_HARNESS_DISCOVERY,
  invokeSingleton,
  registerSpiProviderDescriptor,
  resolveContractCandidates,
} from '../lib/spi-port.mjs';

/** @typedef {{root: string, env: {HOME: string, HARNESS_SPI_HOME: string}, workspaceRoot: string}} BindingFixture */

/** @param {import('node:test').TestContext} t @returns {BindingFixture} */
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-spi-binding-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const workspaceRoot = join(root, 'workspace');
  mkdirSync(workspaceRoot);
  return { root, env: { HOME: root, HARNESS_SPI_HOME: root }, workspaceRoot };
}

test('SPI honors explicit user pins, preferences and workspace precedence', t => {
  const { root, env, workspaceRoot } = fixture(t);
  const contract = CONTRACT_HARNESS_DISCOVERY;
  for (const [id, priority] of [['alpha', 10], ['zulu', 10], ['preferred', 50]]) {
    registerSpiProviderDescriptor({
      id, contract, transport: 'static', priority, static: { detect: { id } },
    }, { env });
  }
  const configFile = join(root, 'bindings.json');
  const workspaceFile = join(workspaceRoot, '.harness-spi.json');
  const options = { env, workspaceRoot };
  assert.deepEqual(resolveContractCandidates(contract, options).selected.map(entry => entry.descriptor.id),
    ['preferred', 'alpha', 'zulu']);
  writeFileSync(configFile, JSON.stringify({ contracts: { [contract]: { preferred: ['missing', 'zulu'] } } }));
  const preferred = invokeSingleton(contract, 'detect', {}, options);
  assert.equal(preferred.provider, 'zulu');
  assert.equal(preferred.tier, 'user-binding');

  writeFileSync(configFile, JSON.stringify({ contracts: { [contract]: { provider: 'alpha' } } }));
  assert.equal(invokeSingleton(contract, 'detect', {}, options).provider, 'alpha');
  writeFileSync(workspaceFile, JSON.stringify({ bindings: { [contract]: { provider: 'preferred' } } }));
  const pinned = invokeSingleton(contract, 'detect', {}, options);
  assert.equal(pinned.provider, 'preferred');
  assert.equal(pinned.tier, 'workspace');

  writeFileSync(workspaceFile, '{malformed fixture');
  assert.equal(invokeSingleton(contract, 'detect', {}, options).provider, 'alpha');
  assert.equal(resolveContractCandidates('invalid contract', options).directive, 'invalid-contract');
});

test('SPI excludes a group-writable exec provider and preserves static discovery', t => {
  if (process.platform === 'win32') {
    t.skip('POSIX file modes are required');
    return;
  }
  const { env } = fixture(t);
  const contract = CONTRACT_HARNESS_DISCOVERY;
  const exec = registerSpiProviderDescriptor({
    id: 'unsafe-mode', contract, transport: 'exec', exec: { command: process.execPath },
  }, { env });
  chmodSync(exec.file, 0o660);
  registerSpiProviderDescriptor({
    id: 'static-fixture', contract, transport: 'static', static: { detect: { installed: [] } },
  }, { env });
  const resolved = resolveContractCandidates(contract, { env });
  assert.deepEqual(resolved.selected.map(entry => entry.descriptor.id), ['static-fixture']);
  assert.equal(resolved.candidates.find(entry => entry.id === 'unsafe-mode')?.reason,
    'invalid-permissions: group/world writable');
  assert.deepEqual(invokeSingleton(contract, 'detect', {}, { env }).result, { installed: [] });
});

test('a failed Agent Messaging exec send does not retry through another provider', t => {
  const { env } = fixture(t);
  const contract = CONTRACT_AGENT_MESSAGING;
  registerSpiProviderDescriptor({
    id: 'primary', contract, priority: 200, transport: 'exec', exec: {
      command: process.execPath,
      args: ['-e', 'process.stdout.write(JSON.stringify({ok:false,error:{code:"UNAVAILABLE",message:"fixture unavailable"}}))'],
    },
  }, { env });
  registerSpiProviderDescriptor({
    id: 'alternate', contract, transport: 'static', static: { send: { id: 'unexpected-duplicate' } },
  }, { env });
  assert.deepEqual(resolveContractCandidates(contract, { env }).selected.map(entry => entry.descriptor.id),
    ['primary', 'alternate']);
  const result = invokeSingleton(contract, 'send', { body: 'fixture' }, { env });
  assert.equal(result.ok, false);
  assert.equal(result.provider, null);
  assert.equal(result.error.message, 'fixture unavailable');
});
