#!/usr/bin/env node
// Portable, idempotent harness-detection push subscriber handler for Agent Bus MCP wiring.
// Zero hardcoded user paths or usernames: derives $HOME, agent-bus binary, default agent ID,
// and detected harnesses directly from the current user's machine.
import { spawnSync } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

export function resolveHome(env = process.env) {
  return env.HOME || os.homedir();
}

export function resolveAgentBusBin(env = process.env, home = resolveHome(env)) {
  const candidates = [
    env.AGENT_BUS_BIN,
    path.join(home, '.local', 'bin', 'agent-bus'),
    '/opt/homebrew/bin/agent-bus',
    '/usr/local/bin/agent-bus',
  ].filter(Boolean);
  for (const candidate of candidates) {
    if (fs.existsSync(candidate)) return candidate;
  }
  const which = spawnSync('which', ['agent-bus'], { encoding: 'utf8', env });
  const found = (which.stdout || '').trim();
  return found || 'agent-bus';
}

export function sanitizeSegment(raw) {
  return String(raw || '')
    .toLowerCase()
    .replace(/[^a-z0-9-]+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 24);
}

export function deriveMachineAgentId(
  username = os.userInfo().username,
  hostname = os.hostname(),
) {
  const user = sanitizeSegment(username) || 'user';
  const host = sanitizeSegment(String(hostname || '').split('.')[0]) || 'local';
  return `${user}-${host}`;
}

export function defaultTargets(bin, home = resolveHome()) {
  return {
    copilot: {
      file: path.join(home, '.copilot', 'mcp-config.json'),
      containerKey: 'mcpServers',
      entry: { command: bin, args: ['mcp'] },
    },
    cursor: {
      file: path.join(home, '.cursor', 'mcp.json'),
      containerKey: 'mcpServers',
      entry: { command: bin, args: ['mcp'] },
    },
    'gemini-cli': {
      file: path.join(home, '.gemini', 'settings.json'),
      containerKey: 'mcpServers',
      entry: { command: bin, args: ['mcp'] },
    },
    kiro: {
      file: path.join(home, '.kiro', 'settings', 'mcp.json'),
      containerKey: 'mcpServers',
      entry: { command: bin, args: ['mcp'] },
    },
    opencode: {
      file: path.join(home, '.config', 'opencode', 'opencode.json'),
      containerKey: 'mcp',
      entry: { type: 'local', command: [bin, 'mcp'], enabled: true },
    },
    pi: {
      file: path.join(home, '.pi', 'mcp.json'),
      containerKey: 'mcpServers',
      entry: { command: bin, args: ['mcp'] },
    },
  };
}

export function readEvent(env = process.env, argv = process.argv) {
  if (env.HD_EVENT_JSON) {
    try { return JSON.parse(env.HD_EVENT_JSON); } catch { return null; }
  }
  const argIdx = argv.indexOf('--event-json');
  if (argIdx >= 0 && argv[argIdx + 1]) {
    try { return JSON.parse(argv[argIdx + 1]); } catch { return null; }
  }
  if (!process.stdin.isTTY) {
    try {
      const stat = fs.fstatSync(0);
      if (stat.isFile() && stat.size > 0) {
        const raw = fs.readFileSync(0, 'utf8').trim();
        return raw ? JSON.parse(raw) : null;
      }
    } catch {
      return null;
    }
  }
  return null;
}

function readJson(filePath) {
  if (!fs.existsSync(filePath)) return {};
  const raw = fs.readFileSync(filePath, 'utf8').trim();
  return raw ? JSON.parse(raw) : {};
}

function writeJsonAtomic(filePath, data) {
  const dir = path.dirname(filePath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  const tmp = `${filePath}.tmp.${process.pid}`;
  fs.writeFileSync(tmp, JSON.stringify(data, null, 2) + '\n', { mode: 0o600 });
  fs.renameSync(tmp, filePath);
}

export function ensureDefaultAgentId(configPath, username, hostname) {
  if (!fs.existsSync(configPath)) return { status: 'missing-config', agent: null };
  const cfg = readJson(configPath);
  if (typeof cfg.agent === 'string' && cfg.agent.trim()) {
    return { status: 'unchanged', agent: cfg.agent.trim() };
  }
  const derived = deriveMachineAgentId(username, hostname);
  cfg.agent = derived;
  writeJsonAtomic(configPath, cfg);
  return { status: 'derived', agent: derived };
}

export function detectedHarnesses(hdHome) {
  const dir = path.join(hdHome, 'harnesses');
  if (!fs.existsSync(dir)) return [];
  const ids = [];
  for (const name of fs.readdirSync(dir)) {
    if (!name.endsWith('.json')) continue;
    try {
      const data = JSON.parse(fs.readFileSync(path.join(dir, name), 'utf8'));
      if (data && data.detected && typeof data.id === 'string') {
        ids.push(data.id);
      }
    } catch {
      // Ignore unreadable cache entries.
    }
  }
  return ids.sort();
}

export function syncHarness(harnessId, targets, remove = false) {
  const spec = targets[harnessId];
  if (!spec) return { harness: harnessId, status: 'skipped' };

  const current = readJson(spec.file);
  const existingMap = current[spec.containerKey];
  const map = existingMap && typeof existingMap === 'object' && !Array.isArray(existingMap)
    ? { ...existingMap }
    : {};

  if (remove) {
    if (!Object.prototype.hasOwnProperty.call(map, 'agent-bus')) {
      return { harness: harnessId, file: spec.file, status: 'absent' };
    }
    delete map['agent-bus'];
    current[spec.containerKey] = map;
    writeJsonAtomic(spec.file, current);
    return { harness: harnessId, file: spec.file, status: 'removed' };
  }

  if (JSON.stringify(map['agent-bus']) === JSON.stringify(spec.entry)) {
    return { harness: harnessId, file: spec.file, status: 'unchanged' };
  }
  map['agent-bus'] = spec.entry;
  current[spec.containerKey] = map;
  writeJsonAtomic(spec.file, current);
  return { harness: harnessId, file: spec.file, status: 'wired' };
}

export function runSync({ env = process.env, argv = process.argv, skipDoctor = false } = {}) {
  const home = resolveHome(env);
  const hdHome = env.HARNESS_DETECTION_HOME || path.join(home, '.config', 'harness-detection');
  const configPath = env.AGENT_BUS_CONFIG || path.join(home, '.config', 'agent-bus', 'config.json');
  const bin = resolveAgentBusBin(env, home);
  const targets = defaultTargets(bin, home);
  const event = readEvent(env, argv);
  const isRemoval = event?.type === 'harness_removed';

  const defaultAgent = ensureDefaultAgentId(configPath);
  const candidates = event?.harness
    ? [event.harness]
    : detectedHarnesses(hdHome).filter((id) => Object.prototype.hasOwnProperty.call(targets, id));

  const results = candidates.map((id) => syncHarness(id, targets, isRemoval));
  let doctor = null;
  if (!skipDoctor) {
    const res = spawnSync(bin, ['--json', 'doctor'], { encoding: 'utf8', env });
    try {
      const parsed = JSON.parse(res.stdout || '{}');
      doctor = { ok: parsed.ok, warn: parsed.warn, fail: parsed.fail, version: parsed.version };
    } catch {
      doctor = { rawExit: res.status };
    }
  }
  return { ok: true, event: event?.type ?? 'manual', bin, defaultAgent, results, doctor };
}

const isEntrypoint = process.argv[1] && path.resolve(process.argv[1]) === path.resolve(new URL(import.meta.url).pathname);
if (isEntrypoint) {
  const output = runSync();
  process.stdout.write(JSON.stringify(output, null, 2) + '\n');
}
