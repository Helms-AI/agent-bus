import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import {
  defaultTargets,
  deriveMachineAgentId,
  detectedHarnesses,
  ensureDefaultAgentId,
  readEvent,
  runSync,
  syncHarness,
} from './harness-detection-sync.mjs';

function makeTempEnv() {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'ab-hd-sync-'));
  const hdHome = path.join(root, '.config', 'harness-detection');
  const abConfig = path.join(root, '.config', 'agent-bus', 'config.json');
  fs.mkdirSync(path.join(hdHome, 'harnesses'), { recursive: true });
  fs.mkdirSync(path.dirname(abConfig), { recursive: true });
  return { root, hdHome, abConfig };
}

test('deriveMachineAgentId produces clean machine-derived identifiers without hardcoded names', () => {
  assert.equal(deriveMachineAgentId('Alice.Dev', 'Workstation.local'), 'alice-dev-workstation');
  assert.equal(deriveMachineAgentId('', ''), 'user-local');
});

test('ensureDefaultAgentId derives when missing and preserves existing value', () => {
  const { root, abConfig } = makeTempEnv();
  try {
    assert.equal(ensureDefaultAgentId(path.join(root, 'missing.json')).status, 'missing-config');

    fs.writeFileSync(abConfig, JSON.stringify({ routes: ['nats'] }), { mode: 0o600 });
    const first = ensureDefaultAgentId(abConfig, 'Bob', 'DevBox.lan');
    assert.equal(first.status, 'derived');
    assert.equal(first.agent, 'bob-devbox');
    assert.equal((fs.statSync(abConfig).mode & 0o777), 0o600);

    const second = ensureDefaultAgentId(abConfig, 'Other', 'Host');
    assert.equal(second.status, 'unchanged');
    assert.equal(second.agent, 'bob-devbox');
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('syncHarness wires idempotently, preserves siblings, handles opencode schema, and removes cleanly', () => {
  const { root } = makeTempEnv();
  try {
    const targets = defaultTargets('/usr/local/bin/agent-bus', root);
    const cursorFile = targets.cursor.file;
    fs.mkdirSync(path.dirname(cursorFile), { recursive: true });
    fs.writeFileSync(cursorFile, JSON.stringify({
      mcpServers: { existing: { command: 'echo', args: ['hi'] } },
    }));

    assert.equal(syncHarness('cursor', targets).status, 'wired');
    assert.equal(syncHarness('cursor', targets).status, 'unchanged');
    assert.equal((fs.statSync(cursorFile).mode & 0o777), 0o600);

    const cursorData = JSON.parse(fs.readFileSync(cursorFile, 'utf8'));
    assert.deepEqual(cursorData.mcpServers.existing, { command: 'echo', args: ['hi'] });
    assert.deepEqual(cursorData.mcpServers['agent-bus'], { command: '/usr/local/bin/agent-bus', args: ['mcp'] });

    // OpenCode uses "mcp" with array command + type "local".
    assert.equal(syncHarness('opencode', targets).status, 'wired');
    const opencodeData = JSON.parse(fs.readFileSync(targets.opencode.file, 'utf8'));
    assert.deepEqual(opencodeData.mcp['agent-bus'], {
      type: 'local',
      command: ['/usr/local/bin/agent-bus', 'mcp'],
      enabled: true,
    });

    // Removal deletes only "agent-bus" and preserves sibling entries.
    assert.equal(syncHarness('cursor', targets, true).status, 'removed');
    assert.equal(syncHarness('cursor', targets, true).status, 'absent');
    const afterRemove = JSON.parse(fs.readFileSync(cursorFile, 'utf8'));
    assert.deepEqual(afterRemove.mcpServers.existing, { command: 'echo', args: ['hi'] });
    assert.equal(afterRemove.mcpServers['agent-bus'], undefined);

    // Unknown harness is skipped safely.
    assert.equal(syncHarness('unknown-harness', targets).status, 'skipped');
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});

test('runSync discovers harnesses from HARNESS_DETECTION_HOME and respects event filtering', () => {
  const { root, hdHome, abConfig } = makeTempEnv();
  try {
    fs.writeFileSync(abConfig, JSON.stringify({ routes: ['nats'] }));
    fs.writeFileSync(path.join(hdHome, 'harnesses', 'gemini-cli.json'), JSON.stringify({ id: 'gemini-cli', detected: true }));
    fs.writeFileSync(path.join(hdHome, 'harnesses', 'pi.json'), JSON.stringify({ id: 'pi', detected: false }));

    assert.deepEqual(detectedHarnesses(hdHome), ['gemini-cli']);

    const output = runSync({
      env: {
        HOME: root,
        HARNESS_DETECTION_HOME: hdHome,
        AGENT_BUS_CONFIG: abConfig,
        AGENT_BUS_BIN: '/usr/local/bin/agent-bus',
      },
      argv: ['node', 'sync'],
      skipDoctor: true,
    });
    assert.equal(output.ok, true);
    assert.equal(output.defaultAgent.status, 'derived');
    assert.equal(output.results.length, 1);
    assert.equal(output.results[0].harness, 'gemini-cli');
    assert.equal(output.results[0].status, 'wired');

    assert.deepEqual(readEvent({ HD_EVENT_JSON: '{"type":"harness_removed","harness":"kiro"}' }, []), {
      type: 'harness_removed',
      harness: 'kiro',
    });
    assert.deepEqual(readEvent({}, ['node', 'sync', '--event-json', '{"type":"harness_installed","harness":"pi"}']), {
      type: 'harness_installed',
      harness: 'pi',
    });
    assert.equal(readEvent({ HD_EVENT_JSON: 'not-json' }, []), null);
  } finally {
    fs.rmSync(root, { recursive: true, force: true });
  }
});
