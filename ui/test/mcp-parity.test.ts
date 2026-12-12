import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { expect, it, vi } from 'vitest';
import { ACTIONS } from '../server/actions';
import { HybridBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BusBridgeFacade } from '../server/facade';
import { INVITE_PASSWORD_ENV, invitationFor } from '../src/domain/invitation';

// Go validates this same sample against the MCP registry and its live input
// schemas. Exercise the facade directly so a CLI fallback cannot hide drift.
it('matches the MCP contract for console actions, read requests and remote invitations', async () => {
  const config = loadConfig({ AGENT_BUS_UI_MODE: 'readonly' });
  const source = new HybridBusSource(config);
  const probe = vi.spyOn(source, 'callTool').mockImplementation(async (name) => {
    if (name === 'status') return { backbone: { type: 'nats', namespace: 'bus' } };
    if (name === 'room_list') return [{ name: 'team', state: 'open' }];
    return [];
  });
  const reader = new BusBridgeFacade(config, source);
  await reader.refreshAll();
  await reader.runDoctor(true);
  await reader.getConfigExplain();
  await reader.getArchivedRooms();
  await reader.getNatsTopology();
  await reader.getExtensionDetail('traffic');
  const operator = loadConfig({ AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'reviewer' });
  await new BusBridgeFacade(operator, source).getExtensionLogs('traffic');

  const reads = probe.mock.calls.map(([name, args]) => args ? { name, args } : { name });
  const fixture: unknown = JSON.parse(readFileSync(resolve(import.meta.dirname, '../../internal/mcp/testdata/console.json'), 'utf8'));
  expect(fixture).toStrictEqual({
    actions: Object.fromEntries(Object.keys(ACTIONS).map(name => [name, name === 'presence' ? 'identity_set_presence' : name])),
    reads: reads.sort((a, b) => a.name.localeCompare(b.name)),
    password_env: INVITE_PASSWORD_ENV,
    invitation: invitationFor({ server: 'tls://broker.example.test:4222', namespace: 'bus', room: 'team' }),
  });
});
