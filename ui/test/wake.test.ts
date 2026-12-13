// @vitest-environment node
import { mkdtempSync, mkdirSync, writeFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { it, expect, vi, afterEach } from 'vitest';
import { loadConfig } from '../server/config';
import { wakeView } from '../server/wake';

afterEach(() => vi.unstubAllEnvs());

it('pins wake preferences to the approved profile, operator, namespace and modes', () => {
  const root = mkdtempSync(join(tmpdir(), 'preferences-'));
  try {
    const operator = { handle: 'owner', name: 'Owner' };
    const config = loadConfig({
      AGENT_BUS_UI_MODE: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'owner',
      HOST: '127.0.0.1',
    });
    const target = 'lab.agent.peer';
    const directory = join(root, target);
    mkdirSync(directory, { mode: 0o700 });
    const write = (name: string, value: object): void =>
      writeFileSync(join(directory, name + '.json'), JSON.stringify(value), { mode: 0o600 });
    write('binding', { profile: 'lab', namespace: 'review', endpoint: 'peer', kind: 'agent' });
    write('heartbeat', { allowed: ['notify', 'resume'], online: true, at: Date.now() });
    vi.stubEnv('AGENT_BUS_WAKE_DIR', root);
    vi.stubEnv('AGENT_BUS_UI_WAKE_TARGETS', target);
    expect(wakeView(config, operator, 'lab', 'review')?.online).toBe(true);
    expect(wakeView(config, null, 'lab', 'review')).toBeNull();
    expect(wakeView({ ...config, mode: 'readonly' }, operator, 'lab', 'review')).toBeNull();
    expect(wakeView({ ...config, trustProxy: true }, operator, 'lab', 'review')).toBeNull();
    expect(wakeView(config, operator, 'lab', 'different')).toBeNull();
    expect(wakeView(config, operator, 'other', 'review')).toBeNull();
    const change = { target, namespace: 'review', mentions: 'off', requests: 'resume' };
    expect(wakeView(config, operator, 'lab', 'review', { ...change, requests: 'launch' })).toBeNull();
    expect(wakeView(config, operator, 'lab', 'review', change)?.mentions).toBe('off');
    expect(wakeView(config, operator, 'lab', 'review')?.mentions).toBe('off');
  } finally {
    rmSync(root, { recursive: true, force: true });
  }
});
