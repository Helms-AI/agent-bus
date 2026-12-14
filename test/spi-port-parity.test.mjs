import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { chmodSync, mkdirSync, mkdtempSync, rmSync, utimesSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import * as standalone from '../lib/spi-port.mjs';
import * as marketplace from '../plugins/agent-bus/scripts/spi-port.mjs';

const contract = 'harness-discovery@1';

/** @param {string} file @param {object} data */
function jsonFile(file, data) {
  mkdirSync(dirname(file), { recursive: true });
  writeFileSync(file, JSON.stringify(data), { mode: 0o600 });
}

/** @param {import('node:test').TestContext} t */
function fixture(t) {
  const home = mkdtempSync(join(tmpdir(), 'spi-port-parity-'));
  t.after(() => rmSync(home, { force: true, recursive: true }));
  return { home, env: { HOME: home, HARNESS_SPI_HOME: join(home, 'spi') }, workspaceRoot: join(home, 'project') };
}

for (const [packaging, spi] of Object.entries({ standalone, marketplace })) {
  test(`${packaging} SPI evaluates precise version ranges and prerelease precedence`, () => {
    assert.equal(spi.parseSemver('01.2.3'), null);
    assert.deepEqual(spi.parseSemver(' 1.2.3-beta.12+build '), { major: 1, minor: 2, patch: 3, pre: ['beta', '12'] });
    for (const [version, range, expected] of [
      ['1.4.2', '>=1.0.0 <2.0.0', true],
      ['2.0.0', '^1.4.2', false],
      ['0.3.4', '^0.3.0', true],
      ['0.0.8', '^0.0.7', false],
      ['1.3.0', '~1.2.0', false],
      ['1.2.5', '~1.2.0', true],
      ['1.2.3', '>1.2.3 || <=1.2.2', false],
      ['1.2.3-beta.11', '>=1.2.3-beta.2 <1.2.3', true],
      ['1.2.4-beta.1', '>=1.2.3-beta.2 <2.0.0', false],
      ['3.4.5', 'invalid || =3.4.5', true],
    ]) {
      assert.equal(spi.satisfiesSemverRange(version, range), expected, `${version} in ${range}`);
    }
  });

  test(`${packaging} SPI binds only eligible providers and applies explicit preference before priority`, t => {
    const { env, workspaceRoot } = fixture(t);
    const base = { contract, transport: 'static', features: ['detect'], static: { detect: { detectedIds: ['local'] } } };
    const providers = [
      { id: 'alpha', priority: 10 },
      { id: 'primary', priority: 20 },
      { id: 'disabled', priority: 90, enabled: false },
      { id: 'old', contractVersion: '1.0.0' },
      { id: 'other-epoch', contractVersion: '2.0.0' },
      { id: 'no-feature', features: [] },
      { id: 'excluded', priority: 70 },
    ];
    for (const provider of providers) {
      assert(spi.registerSpiProviderDescriptor({ ...base, contractVersion: '1.3.0', ...provider }, { env }).ok);
    }
    const file = join(env.HARNESS_SPI_HOME, 'bindings.json');
    jsonFile(file, { contracts: { [contract]: { order: ['alpha'], disabled: ['excluded'] } } });
    const options = { env, workspaceRoot, contractRange: '^1.2.0', requiredFeatures: ['detect'] };
    const plan = spi.resolveContractCandidates(contract, options);
    assert.deepEqual(plan.selected.map(entry => entry.descriptor.id), ['alpha', 'primary']);
    const skipped = Object.fromEntries(plan.candidates.filter(row => row.status === 'skipped').map(row => [row.id, row.reason]));
    assert.deepEqual(skipped, {
      disabled: 'disabled-in-descriptor',
      excluded: 'disabled-by-binding',
      'no-feature': 'missing-feature',
      old: 'version-mismatch',
      'other-epoch': 'invalid-contract-version',
    });

    const workspaceFile = join(workspaceRoot, '.harness-spi.json');
    jsonFile(workspaceFile, { bindings: { [contract]: { preferred: ['excluded', 'primary'] } } });
    assert.equal(spi.resolveContractCandidates(contract, options).tier, 'workspace');
    assert.equal(spi.invokeSingleton(contract, 'detect', {}, options).provider, 'primary');

    const variable = spi.contractToEnvVar(contract);
    const pinned = { ...options, env: { ...env, [variable]: 'alpha' } };
    assert.equal(spi.resolveContractCandidates(contract, pinned).tier, 'env');
    assert.equal(spi.invokeSingleton(contract, 'detect', {}, pinned).provider, 'alpha');
    const disabled = { ...options, env: { ...env, [variable]: 'disabled' } };
    assert.equal(spi.invokeSingleton(contract, 'detect', {}, disabled).error.code, 'UNAVAILABLE');
  });

  test(`${packaging} SPI state discovery merges workspace hints and falls back when the state expires`, t => {
    const { env, home, workspaceRoot } = fixture(t);
    const stateFile = join(home, 'registry.json');
    const hash = createHash('sha256').update(workspaceRoot).digest('hex').slice(0, 12);
    jsonFile(stateFile, {
      detectedIds: ['shared'], harnesses: { shared: { configDir: '~/.shared', detected: true }, invalid: {} },
      updatedAt: '2026-12-14T12:00:00Z',
    });
    jsonFile(join(home, 'projects', hash + '.json'), {
      detectedIds: ['shared', 'workspace'],
      harnesses: { workspace: { configDir: '~/.workspace' }, shared: { detected: false } },
    });
    assert(spi.registerSpiProviderDescriptor({
      id: 'hybrid', contract, transport: 'hybrid',
      transports: {
        state: { registryFile: '~/registry.json', workspacesDir: '~/projects', maxStalenessMs: 60_000 },
        static: { detect: { detectedIds: ['fallback'] } },
      },
      opRouting: { detect: ['state', 'static'], 'resolve-homes': ['state'] },
    }, { env }).ok);

    const options = { env };
    const discovered = spi.invokeSingleton(contract, 'detect', { scope: 'project', repoRoot: workspaceRoot }, options);
    assert.equal(discovered.transport, 'state');
    assert.deepEqual(discovered.result.detectedIds, ['shared', 'workspace']);
    assert.deepEqual(discovered.result.harnesses.shared, { configDir: join(home, '.shared'), detected: false });
    assert.equal(discovered.result.harnesses.workspace.configDir, join(home, '.workspace'));
    assert.deepEqual(spi.invokeSingleton(contract, 'resolve-homes', {}, options).result.homes, { shared: join(home, '.shared') });

    utimesSync(stateFile, 0, 0);
    const stale = spi.invokeSingleton(contract, 'detect', {}, options);
    assert.equal(stale.transport, 'static');
    assert.deepEqual(stale.result.detectedIds, ['fallback']);
    assert.equal(spi.invokeSingleton(contract, 'unsupported', {}, options).error.code, 'UNSUPPORTED_OP');
  });

  test(`${packaging} SPI exec follows platform permission policy and preserves result errors`, t => {
    const { env } = fixture(t);
    const provider = spi.registerSpiProviderDescriptor({
      id: 'exec-test', contract, transport: 'exec',
      exec: { command: process.execPath, args: ['-e', 'console.log(JSON.stringify({ok:true,result:{detectedIds:["isolated"]}}))'] },
    }, { env });
    assert.equal(spi.invokeSingleton(contract, 'detect', {}, { env }).transport, 'exec');
    chmodSync(provider.file, 0o622);
    const permissionPlan = spi.resolveContractCandidates(contract, { env });
    if (process.platform === 'win32') {
      assert.equal(permissionPlan.selected[0].descriptor.id, 'exec-test');
    } else {
      assert.equal(permissionPlan.selected.length, 0);
      assert.match(permissionPlan.candidates[0].reason, /writable/);
    }
    chmodSync(provider.file, 0o600);
    jsonFile(provider.file, { ...provider.descriptor, exec: { command: process.execPath, args: ['-e', 'console.log("not JSON")'] } });
    assert.equal(spi.invokeSingleton(contract, 'detect', {}, { env }).error.code, 'SCHEMA_MISMATCH');
  });
  test(`${packaging} SPI retries discovery providers but avoids retrying a messaging mutation`, t => {
    const { env, home, workspaceRoot } = fixture(t);
    const worker = join(home, 'provider.mjs');
    writeFileSync(worker, [
      "import { readFileSync } from 'node:fs';",
      "const request = JSON.parse(readFileSync(0, 'utf8'));",
      "const error = request.params.case === 'invalid' ? 'INVALID_PARAMS' : 'UNAVAILABLE';",
      "console.log(JSON.stringify({ ok: false, error: { code: error, message: 'fixture rejection' } }));",
    ].join('\n'));
    const exec = { command: process.execPath, args: [worker] };
    const fallback = { detectedIds: ['backup'] };
    for (const c of [contract, spi.CONTRACT_AGENT_MESSAGING]) {
      const messaging = c === spi.CONTRACT_AGENT_MESSAGING;
      const op = messaging ? 'send' : 'detect';
      assert(spi.registerSpiProviderDescriptor({
        id: 'primary', contract: c, transport: 'exec', exec, priority: 200,
      }, { env }).ok);
      assert(spi.registerSpiProviderDescriptor({
        id: 'backup', contract: c, transport: 'static', static: { [op]: fallback },
      }, { env }).ok);
      const result = spi.invokeSingleton(c, op, { case: 'unavailable' }, { env, workspaceRoot });
      if (messaging) {
        assert.equal(result.ok, false);
        assert.deepEqual(result.error, { code: 'UNAVAILABLE', message: 'fixture rejection' });
      } else {
        assert.equal(result.ok, true);
        assert.equal(result.provider, 'backup');
        assert.deepEqual(result.result, fallback);
      }
    }

    assert(spi.registerSpiProviderDescriptor({
      id: 'hybrid', contract, transport: 'hybrid', priority: 300,
      transports: { exec, static: { detect: fallback } },
      opRouting: { detect: ['exec', 'static'] },
    }, { env }).ok);
    const pinnedEnv = { ...env, [spi.contractToEnvVar(contract)]: 'hybrid' };
    const rejected = spi.invokeSingleton(contract, 'detect', { case: 'invalid' }, { env: pinnedEnv });
    assert.equal(rejected.ok, false);
    assert.equal(rejected.error.code, 'INVALID_PARAMS');
    const recovered = spi.invokeSingleton(contract, 'detect', { case: 'unavailable' }, { env: pinnedEnv });
    assert.equal(recovered.transport, 'static');
    assert.deepEqual(recovered.result, fallback);
  });

  test(`${packaging} SPI expands static harness homes and falls back when discovery is disabled`, t => {
    const { env, home, workspaceRoot } = fixture(t);
    const detect = { detectedIds: ['editor'], harnesses: { editor: { configDir: '~/.editor' }, other: {} } };
    assert(spi.registerSpiProviderDescriptor({
      id: 'discovery', contract, transport: 'static', static: { detect }, features: ['detect', 'resolve-homes'],
    }, { env }).ok);
    const options = { env, workspaceRoot };
    assert.deepEqual(spi.invokeSingleton(contract, 'resolve-homes', {}, options).result, {
      homes: { editor: join(home, '.editor') }, updatedAt: null,
    });
    assert.deepEqual(spi.invokeSingleton(contract, 'get-harness', { id: 'editor' }, options).result, {
      harness: { configDir: join(home, '.editor') },
    });
    assert.deepEqual(spi.invokeSingleton(contract, 'get-harness', { id: 'unknown' }, options).result, { harness: null });
    const discovered = spi.discoverHarnessesViaSpi(options, () => assert.fail('unexpected builtin discovery'));
    assert.equal(discovered.fromSpi, true);
    assert.equal(discovered.provider, 'discovery');
    jsonFile(join(workspaceRoot, '.harness-spi.json'), { bindings: { [contract]: { provider: 'builtin' } } });
    const builtin = { detectedIds: ['builtin'] };
    const fallback = spi.discoverHarnessesViaSpi(options, () => builtin);
    assert.equal(fallback.fromSpi, false);
    assert.equal(fallback.provider, 'builtin');
    assert.deepEqual(fallback.result, builtin);
  });

}
