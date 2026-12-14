import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const launch = fileURLToPath(new URL('../scripts/mcp-launch.cjs', import.meta.url));

/** @param {import('node:test').TestContext} t */
function workspace(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-launch-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return realpathSync(root);
}

/** @param {string} root @param {number} status */
function installFixture(root, status = 0) {
  const files = {
    'package.json': '{"type":"module"}\n',
    'lib/nested/fixture.mjs': 'export const fixture = true;\n',
    'scripts/agent-bus': `console.log(JSON.stringify({ cwd: process.cwd(), action: process.argv[2] })); process.exitCode = ${status};\n`,
  };
  const pin = createHash('sha256');
  for (const [name, contents] of Object.entries(files)) {
    const file = join(root, name);
    mkdirSync(dirname(file), { recursive: true });
    writeFileSync(file, contents);
  }
  for (const name of Object.keys(files).sort()) {
    pin.update(name).update('\0').update(readFileSync(join(root, name))).update('\0');
  }
  return pin.digest('hex');
}

/** @param {string} cwd @param {string} pin @param {NodeJS.ProcessEnv} options @param {boolean} subprocess */
function start(cwd, pin, options = {}, subprocess = false) {
  // Keep the manifest's node -e argument layout while giving V8 the launcher's file name.
  const setup = subprocess ? 'Object.defineProperty(process, "execve", { value: undefined });' : '';
  const environment = { HOME: cwd, USERPROFILE: cwd, PATH: process.env.PATH, ...options };
  const result = spawnSync(process.execPath, [
    '--input-type=commonjs', '-e', `${setup}require(${JSON.stringify(launch)});`, '3.2.1', pin,
  ], { cwd, env: environment, encoding: 'utf8', timeout: 10_000 });
  assert.ifError(result.error);
  return result;
}

test('MCP launcher preserves the project directory with the verified explicit installation', (t) => {
  const cwd = workspace(t);
  const installation = join(cwd, 'installed');
  const pin = installFixture(installation);
  const result = start(cwd, pin, { AGENT_BUS_PLUGIN_ROOT: installation });
  assert.equal(result.status, 0, result.stderr);
  assert.deepEqual(JSON.parse(result.stdout), { cwd, action: 'mcp' });
});

test('MCP launcher finds the matching digest in an alternate version of a local cache', (t) => {
  const cwd = workspace(t);
  const cache = join(cwd, 'harness', 'plugins', 'cache');
  mkdirSync(join(cache, 'missing-package'), { recursive: true });
  const base = join(cache, 'sample', 'agent-bus');
  const pin = installFixture(join(base, '2.9.0'));
  installFixture(join(base, '3.2.1'), 8);
  writeFileSync(join(base, 'README'), 'A cache listing can contain files.\n');
  const result = start(cwd, pin, { CODEX_HOME: join(cwd, 'harness') });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(JSON.parse(result.stdout).action, 'mcp');
});

test('MCP launcher accepts an exact version cache entry and propagates subprocess exit status', (t) => {
  const cwd = workspace(t);
  const harness = join(cwd, 'harness');
  const pin = installFixture(join(harness, 'plugins', 'cache', 'sample', 'agent-bus', '3.2.1'), 7);
  const result = start(cwd, pin, { CLAUDE_CONFIG_DIR: harness }, true);
  assert.equal(result.status, 7, result.stderr);
  assert.deepEqual(JSON.parse(result.stdout), { cwd, action: 'mcp' });
});

test('MCP launcher resolves a harness-specific direct installation', (t) => {
  const cwd = workspace(t);
  const harness = join(cwd, 'harness');
  const pin = installFixture(join(harness, 'config', 'plugins', 'agent-bus'));
  const gemini = start(cwd, pin, { GEMINI_CONFIG_DIR: harness });
  assert.equal(gemini.status, 0, gemini.stderr);
  const data = join(cwd, 'data');
  const opencodePin = installFixture(join(data, 'opencode', 'plugins', 'agent-bus'));
  const opencode = start(cwd, opencodePin, { XDG_DATA_HOME: data });
  assert.equal(opencode.status, 0, opencode.stderr);
});

test('MCP launcher refuses a different digest and does not execute the package', (t) => {
  const cwd = workspace(t);
  const installation = join(cwd, 'installed');
  const pin = installFixture(installation);
  writeFileSync(join(installation, 'lib', 'nested', 'fixture.mjs'), 'export const fixture = false;\n');
  const result = start(cwd, pin, { AGENT_BUS_PLUGIN_ROOT: installation });
  assert.equal(result.status, 1);
  assert.equal(result.stdout, '');
  assert.match(result.stderr, /Install the matching Agent Bus plugin/);
});

test('the generated manifest matches the installed runtime and advertises its launcher arguments', () => {
  const manifestScript = fileURLToPath(new URL('../scripts/build-mcp-manifest.mjs', import.meta.url));
  const result = spawnSync(process.execPath, [manifestScript, '--check'], { encoding: 'utf8' });
  assert.ifError(result.error);
  assert.equal(result.status, 0, result.stderr);
  const manifests = JSON.parse(readFileSync(new URL('../.mcp.json', import.meta.url), 'utf8'));
  const entry = manifests.mcpServers['agent-bus'];
  assert.equal(entry.type, 'stdio');
  assert.equal(entry.command, 'node');
  assert.equal(entry.args[0], '-e');
  assert.equal(entry.args[1], readFileSync(launch, 'utf8'));
  assert.match(entry.args[3], /^[0-9a-f]{64}$/);
});
