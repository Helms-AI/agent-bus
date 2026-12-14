import { describe, expect, it, vi } from 'vitest';
import { supervisorMetrics } from '../server/extension-metrics.js';
import { resolveAction } from '../server/actions.js';
import type { BusSource } from '../server/bus-source.js';
import { HybridBusSource, buildBusChildEnv, unwrapMcpToolResult } from '../server/bus-source.js';
import { loadConfig, resolveRequestOperator } from '../server/config.js';
import { BusBridgeFacade } from '../server/facade.js';
import { scrubLogLine, scrubText } from '../server/scrub.js';

describe('server security & operator attribution', () => {
  it('defaults to readonly mode and refuses operator mode without configured operator identity', () => {
    const ro = loadConfig({});
    expect(ro.mode).toBe('readonly');
    expect(ro.wiretapPath).toBeNull();

    expect(() => loadConfig({ AGENT_BUS_UI_MODE: 'operator' })).toThrow(/requires AGENT_BUS_OPERATOR_HANDLE/);
  });

  it('never trusts Basic auth usernames or request body handles when proxy trust is off', () => {
    const cfg = loadConfig({
      AGENT_BUS_UI_MODE: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'configured-op',
      AGENT_BUS_OPERATOR_NAME: 'Configured Operator',
    });

    const spoofedHeaders = {
      authorization: `Basic ${Buffer.from('attacker:pass').toString('base64')}`,
      'x-forwarded-user': 'spoofed-header',
    };
    const resolved = resolveRequestOperator(cfg, spoofedHeaders);
    expect(resolved).toEqual({ handle: 'configured-op', name: 'Configured Operator' });

    const { args } = resolveAction(
      'send',
      'operator',
      { to: 'agent-a', body: 'hello', handle: 'spoofed-body', operator_handle: 'spoofed-body' },
      resolved,
    );
    expect(args).toContain('configured-op');
    expect(args).not.toContain('spoofed-body');
    expect(args).not.toContain('attacker');
  });

  it('honours proxy operator header ONLY when AGENT_BUS_UI_TRUST_PROXY=1', () => {
    const untrusted = loadConfig({
      AGENT_BUS_UI_MODE: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'fallback',
      AGENT_BUS_UI_OPERATOR_HEADER: 'x-remote-user',
      AGENT_BUS_UI_TRUST_PROXY: '0',
    });
    expect(resolveRequestOperator(untrusted, { 'x-remote-user': 'alice' })?.handle).toBe('fallback');

    const trusted = loadConfig({
      AGENT_BUS_UI_MODE: 'operator',
      AGENT_BUS_UI_TRUST_PROXY: '1',
      AGENT_BUS_UI_OPERATOR_HEADER: 'x-remote-user',
    });
    expect(resolveRequestOperator(trusted, { 'x-remote-user': 'alice' })).toEqual({
      handle: 'alice',
      name: 'alice',
    });
  });

  it('enforces 403 in readonly mode for all mutating actions and 400 for CLI-only actions', () => {
    const operatorActions = [
      'presence',
      'send',
      'reply',
      'ack',
      'room_create',
      'room_invite',
      'room_archive',
      'adapter_pause',
      'adapter_resume',
      'extension_pause',
      'extension_resume',
      'extension_restart',
      'extension_unquarantine',
      'protocol_reload',
    ];
    for (const action of operatorActions) {
      expect(() => resolveAction(action, 'readonly', {}, null)).toThrow(/requires operator mode/);
    }

    // doctor is allowed in readonly
    const doc = resolveAction('doctor', 'readonly', { offline: true }, null);
    expect(doc.args).toEqual(['doctor', '--offline']);

    // CLI-only actions are rejected even in operator mode
    const op = { handle: 'alice', name: 'Alice' };
    for (const forbidden of [
      'enroll_approve',
      'protocol_publish',
      'extension_dlq_purge',
      'extension_dlq_replay',
      'extension_enable',
      'extension_disable',
      'extension_install',
      'extension_upgrade',
      'extension_uninstall',
      'extension_update_config',
      'records_claim',
    ]) {
      expect(() => resolveAction(forbidden, 'operator', {}, op)).toThrow(/Unknown action/);
    }
  });

  it('passes signed operator attribution flags on pause, resume, extension, and protocol operator actions', () => {
    const op = { handle: 'alice', name: 'Alice' };
    expect(resolveAction('adapter_pause', 'operator', { adapter: 'ALL', reason: 'maintenance' }, op).args).toEqual([
      'pause',
      '--as-operator',
      '--operator-handle',
      'alice',
      '--operator-name',
      'Alice',
      'ALL',
      '--reason',
      'maintenance',
    ]);
    expect(resolveAction('adapter_resume', 'operator', { adapter: 'ALL' }, op).args).toEqual([
      'resume',
      '--as-operator',
      '--operator-handle',
      'alice',
      '--operator-name',
      'Alice',
      'ALL',
    ]);
    expect(resolveAction('extension_pause', 'operator', { name: 'wiretap' }, op).args).toEqual([
      'extension',
      'pause',
      '--as-operator',
      '--operator-handle',
      'alice',
      '--operator-name',
      'Alice',
      'wiretap',
    ]);
    expect(resolveAction('extension_resume', 'operator', { name: 'wiretap' }, op).args).toEqual([
      'extension',
      'resume',
      '--as-operator',
      '--operator-handle',
      'alice',
      '--operator-name',
      'Alice',
      'wiretap',
    ]);
    expect(resolveAction('protocol_reload', 'operator', {}, op).args).toEqual([
      'protocol',
      'reload',
      '--as-operator',
      '--operator-handle',
      'alice',
      '--operator-name',
      'Alice',
    ]);

    // Every operator-mode action requires a resolved operator identity (never falls back to bridge agent)
    const payloads: ReadonlyArray<[string, Record<string, unknown>]> = [
      ['presence', { viewing_room: 'ops' }],
      ['send', { to: 'alpha', body: 'hi' }],
      ['reply', { id: 'env-1', body: 'ok' }],
      ['ack', { id: 'env-1' }],
      ['room_create', { name: 'ops' }],
      ['room_invite', { room: 'ops', member: 'alpha' }],
      ['room_archive', { room: 'ops' }],
      ['adapter_pause', { adapter: 'ALL' }],
      ['adapter_resume', { adapter: 'ALL' }],
      ['extension_pause', { name: 'wiretap' }],
      ['extension_resume', { name: 'wiretap' }],
      ['extension_restart', { name: 'audit-bridge' }],
      ['extension_unquarantine', { name: 'audit-bridge' }],
      ['protocol_reload', {}],
    ];
    for (const [action, payload] of payloads) {
      expect(() => resolveAction(action, 'operator', payload, null)).toThrow(/operator identity is required/);
      const { args } = resolveAction(action, 'operator', payload, op);
      expect(args).toContain('--as-operator');
      expect(args).toContain('alice');
    }
  });

  it('never calls identity_ensure or mutating tools during readonly refreshAll', async () => {
    const called: string[] = [];
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        called.push(name);
        if (name === 'status') return { version: '2.3.1', agent: 'console', adapters: { nats: { paused: false } }, routes: ['nats'] };
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const cfg = loadConfig({ AGENT_BUS_UI_MODE: 'readonly' });
    const facade = new BusBridgeFacade(cfg, mockSource);
    await facade.refreshAll();

    expect(called).not.toContain('identity_ensure');
    expect(called).toContain('status');
    expect(called).toContain('identity_list');
    expect(facade.getSnapshot().mode).toBe('readonly');
    expect(facade.getSnapshot().status.identity).toBeNull();
  });

  it('scrubs tokens and auth headers cleanly', () => {
    const fakeTok = ['ab', '_', '0123456789abcdef', '0123456789abcdef'].join('');
    const fakeBearer = ['Bearer ', 'syntheticTokenValue12345'].join('');
    const raw = `Authorization: ${fakeBearer} token=${fakeTok}`;
    const scrubbed = scrubText(raw);
    expect(scrubbed).not.toContain('syntheticTokenValue12345');
    expect(scrubbed).not.toContain(fakeTok);
  });

  it('joins operator attribution dynamically at snapshot read time after identities refresh (G1)', async () => {
    let identitiesLoaded = false;
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'status') return { version: '2.3.2', adapters: { local: { paused: false } }, routes: ['local'] };
        if (name === 'inbox') {
          return [
            {
              id: 'env-op-early',
              ts: '2026-12-10T18:00:00Z',
              from: 'ryan-a0532c1405',
              to: 'ops-triage',
              room: 'ops-triage',
              marker: 'PROGRESS',
              subject: 'Status check',
              body: 'Ingested before identity_list loaded',
              session_auth: { id: 'sess1', sig: 'sig123' },
            },
          ];
        }
        if (name === 'identity_list') {
          if (!identitiesLoaded) return [];
          return [
            {
              address: 'ryan-a0532c1405',
              alias: 'ryan',
              host: 'console',
              actor_kind: 'operator',
              operator: { handle: 'ryan', name: 'Ryan Helms' },
              lease_active: true,
            },
          ];
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const cfg = loadConfig({ AGENT_BUS_UI_MODE: 'readonly' });
    const facade = new BusBridgeFacade(cfg, mockSource);

    // First refresh: inbox ingested while identity_list is empty
    await facade.refreshAll();
    const before = facade.getSnapshot().envelopes.find((e) => e.id === 'env-op-early');
    expect(before?.actorKind).toBe('agent');

    // Second refresh: identity_list returns operator -> snapshot joins operator dynamically!
    identitiesLoaded = true;
    await facade.refreshAll();
    const after = facade.getSnapshot().envelopes.find((e) => e.id === 'env-op-early');
    expect(after?.actorKind).toBe('operator');
    expect(after?.operator?.handle).toBe('ryan');
  });

  it('reports signed vs verified signatureState truthfully without fabricating verification (G2)', async () => {
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'status') return { version: '2.3.2', adapters: { local: { paused: false } }, routes: ['local'] };
        if (name === 'inbox') {
          return [
            { id: 'e-none', ts: '2026-12-10T18:00:00Z', from: 'a', room: 'team', to: 'team', marker: 'NOTE', subject: 'A', body: 'a' },
            {
              id: 'e-signed',
              ts: '2026-12-10T18:00:01Z',
              from: 'a',
              room: 'team', to: 'team',
              marker: 'NOTE',
              subject: 'B',
              body: 'b',
              session_auth: { id: 's1', sig: 'rawsig' },
            },
            {
              id: 'e-verified',
              ts: '2026-12-10T18:00:02Z',
              from: 'a',
              room: 'team', to: 'team',
              marker: 'NOTE',
              subject: 'C',
              body: 'c',
              session_auth: { id: 's1', sig: 'rawsig', verified: true },
            },
          ];
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const facade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await facade.refreshAll();
    const byId = new Map(facade.getSnapshot().envelopes.map((e) => [e.id, e]));
    expect(byId.get('e-none')?.signatureState).toBe('none');
    expect(byId.get('e-signed')?.signatureState).toBe('signed');
    expect(byId.get('e-verified')?.signatureState).toBe('verified');
  });

  it('wires v2.3.3 paused_all no-echo rule, no_register, config provenance, nats_grants role, and lazy archived rooms', async () => {
    const calls: Array<{ name: string; args: Record<string, unknown> | undefined }> = [];
    const fakeUserCfg = ['/', 'Us', 'ers/dev/.config/agent-bus/config.json'].join('');
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string, args?: Record<string, unknown>) => {
        calls.push({ name, args });
        if (name === 'status') {
          return {
            version: '2.3.3',
            agent: '',
            backbone: { type: 'nats', namespace: 'prod', stream: 'ABUS_prod', servers: ['tls://bus.example:4222'], primary_routes: ['nats'] },
            routes: ['nats'],
            rooms: { open: 1, archived: 1 },
            paused_all: true,
            paused: {
              ALL: { paused_at: '2026-12-10T14:02:00Z', paused_by: 'alice', reason: 'maintenance window' },
            },
            adapters: {
              local: { paused: true, paused_by_all: true, paused_at: '2026-12-10T14:02:00Z', pause_reason: 'maintenance window' },
              nats: { paused: true, paused_by_all: true, paused_at: '2026-12-10T14:02:00Z', pause_reason: 'maintenance window' },
            },
          };
        }
        if (name === 'room_list') {
          if (args?.['state'] === 'archived') {
            return [{ name: 'old-ops', owner: 'alpha', state: 'archived', archived_at: '2026-12-10T10:00:00Z' }];
          }
          return [{ name: 'live-ops', owner: 'alpha', state: 'open' }];
        }
        if (name === 'config_explain') {
          return {
            effective: { wire_codec: 'auto', root: fakeUserCfg },
            provenance: { wire_codec: fakeUserCfg, root: 'built-in' },
            sources: [fakeUserCfg],
          };
        }
        if (name === 'nats_grants') {
          return {
            role: args?.['role'],
            namespace: 'prod',
            publish: { allow: ['$JS.API.STREAM.INFO.ABUS_prod'] },
            subscribe: { allow: ['_INBOX.extension.>', 'prod.events'] },
          };
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const facade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await facade.refreshAll();
    const snap = facade.getSnapshot();

    // Readonly passes no_register: true to status and room_list and never eagerly fetches archived rooms
    expect(calls.find((c) => c.name === 'status')?.args).toEqual({ no_register: true, transport_only: true });
    expect(calls.filter((c) => c.name === 'room_list')).toHaveLength(1);
    expect(calls.find((c) => c.name === 'room_list')?.args).toEqual({ no_register: true });
    expect(snap.status.identity).toBeNull();
    expect(snap.wiretapConfigured).toBe(false);
    expect(snap.archivedRoomsCount).toBe(1);

    // No-echo pause rule: ALL carries badge + since + by + reason; per-adapter carries pausedViaAll and blank fields
    const allAdapter = snap.adapters.find((a) => a.adapter === 'ALL');
    const natsAdapter = snap.adapters.find((a) => a.adapter === 'nats');
    expect(allAdapter).toMatchObject({ paused: true, pausedViaAll: false, pausedBy: 'alice', reason: 'maintenance window' });
    expect(natsAdapter).toEqual({
      adapter: 'nats',
      paused: true,
      pausedViaAll: true,
      pausedSince: null,
      pausedBy: null,
      reason: null,
    });

    // Config explain uses provenance and scrubs home paths
    const cfgRows = await facade.getConfigExplain();
    expect(cfgRows.find((r) => r.key === 'wire_codec')).toEqual({
      key: 'wire_codec',
      value: 'auto',
      source: '~/.config/agent-bus/config.json',
    });
    expect(cfgRows.find((r) => r.key === 'root')?.value).toBe('~/.config/agent-bus/config.json');

    // NATS grants passes role='extension', bridge=false in readonly and derives 5 KV buckets
    const topo = await facade.getNatsTopology();
    expect(calls.find((c) => c.name === 'nats_grants')?.args).toEqual({
      role: 'extension',
      namespace: 'prod',
      bridge: false,
    });
    expect(topo.stream).toBe('ABUS_prod');
    expect(topo.buckets.map((b) => b.name)).toEqual([
      'ABDIR_prod',
      'ABPROTO_prod',
      'ABROOM_prod',
      'ABREC_prod',
      'ABNONCE_prod',
    ]);
    expect(topo.grants.find((g) => g.subject === '_INBOX.extension.>')?.broad).toBe(true);
    expect(topo.grants.find((g) => g.subject === '$JS.API.STREAM.INFO.ABUS_prod')?.publish).toBe(true);

    // Lazy archived rooms fetch
    const archived = await facade.getArchivedRooms();
    expect(archived.map((r) => r.name)).toEqual(['old-ops']);
    expect(calls.find((c) => c.name === 'room_list' && c.args?.['state'] === 'archived')?.args).toEqual({
      state: 'archived',
      no_register: true,
    });
  });

  it('distinguishes absent members array (membersKnown=false) from explicit empty members array (H3)', async () => {
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'status') return { version: '2.3.3', adapters: { local: { paused: false } }, routes: ['local'] };
        if (name === 'room_list') {
          return [
            { name: 'unlisted-members', owner: 'alpha', state: 'open' },
            { name: 'explicit-empty', owner: 'alpha', state: 'open', members: [] },
          ];
        }
        if (name === 'room_members') {
          throw new Error('forbidden for unregistered bridge');
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const facade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await facade.refreshAll();
    const byName = new Map(facade.getSnapshot().rooms.map((r) => [r.name, r]));
    expect(byName.get('unlisted-members')?.membersKnown).toBe(false);
    expect(byName.get('explicit-empty')?.membersKnown).toBe(true);
    expect(byName.get('explicit-empty')?.members).toEqual([]);
  });

  it('calls protocol_status with agents=true and distinguishes older revisions from missing receipts', async () => {
    const calls: Array<{ name: string; args: Record<string, unknown> | undefined }> = [];
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string, args?: Record<string, unknown>) => {
        calls.push({ name, args });
        if (name === 'status') return { version: '2.3.5', adapters: { local: { paused: false } }, routes: ['local'] };
        if (name === 'protocol_show') return { sequence: 2, revision: 'rev-2', bundle: { id: 'agent-bus' } };
        if (name === 'protocol_versions') {
          return [
            { sequence: 2, revision: 'rev-2', actor: 'pub-1', at: '2026-12-10T18:05:00Z' },
            { sequence: 1, revision: 'rev-1', actor: 'pub-1', at: '2026-12-10T18:00:00Z' },
          ];
        }
        if (name === 'protocol_status') {
          return {
            active: { sequence: 2, revision: 'rev-2' },
            coverage: [
              { session: 'alpha-1111', agent: 'alpha', lease_active: true, status: 'loaded', last_revision: 'rev-2' },
              { session: 'beta-2222', agent: 'beta', lease_active: true, status: 'pending', last_revision: null },
              { session: 'gamma-3333', agent: 'gamma', lease_active: true, status: 'pending', last_revision: 'rev-1' },
            ],
          };
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const facade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await facade.refreshAll();
    expect(calls.find((c) => c.name === 'protocol_status')?.args).toEqual({ agents: true });
    const adoption = facade.getSnapshot().protocol.adoption;
    expect(adoption).toEqual([
      { identity: 'alpha-1111', sequenceHeld: 2, state: 'current', lagging: false },
      { identity: 'beta-2222', sequenceHeld: null, state: 'unconfirmed', lagging: false },
      { identity: 'gamma-3333', sequenceHeld: 1, state: 'behind', lagging: true },
    ]);
  });

  it('normalizes real Go enroll_pending, enroll_auto_status, records, extension_detail, service, and updates truthfully', async () => {
    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'status') return { version: '2.3.6', adapters: { nats: { paused: false } }, routes: ['nats'] };
        if (name === 'enroll_pending') {
          return {
            local: [],
            incoming: [
              {
                id: 'req-uuid-9999',
                agent: 'worker-delta',
                hash: 'abc123',
                words: 'amber-cedar-delta-echo-frost-grove-haven-ivory',
                adapters: ['nats', 'local'],
                ts: '2026-12-11T00:10:00Z',
                granted: false,
              },
            ],
          };
        }
        if (name === 'enroll_auto_status') {
          return { paused: false, env_off: false, rules: [{ index: 0, agent: 'ci-*' }, { index: 1, agent: 'qa-*' }] };
        }
        if (name === 'records') {
          return [
            {
              id: 'rec-1001',
              state: 'claimed',
              marker: 'HANDOFF',
              subject: 'Ship Cycle 4 parity',
              from: 'alpha-1111',
              target: { issue: 'ref-36', from: 'subject' },
              claimed_by: 'beta-2222',
              lease_until: '2026-12-11T01:00:00Z',
              updated_at: '2026-12-11T00:20:00Z',
              attempts: 1,
              envelope: { id: 'rec-1001', refs: ['doc:web-ui'] },
            },
          ];
        }
        if (name === 'service_status') {
          return { running: true, healthy: true, started_at: '2026-12-11T00:00:00Z' };
        }
        if (name === 'update_status') {
          return { version: '2.3.6', update_available: false, staged_version: null };
        }
        if (name === 'extension_health') {
          return { ok: false, extensions: { slack: { ok: false, detail: 'socket token revoked', metrics: { messages: 0 } } } };
        }
        if (name === 'extension_dlq') {
          return [
            { id: 'dlq-1', seq: 7, error: { code: 'rate_limited', message: '429 retry after 30s' }, at: '2026-12-11T00:12:00Z', attempts: 2 },
            { id: 'dlq-2', seq: 7, error: { message: 'timeout' }, at: '2026-12-11T00:13:00Z', attempts: 2 },
          ];
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    const facade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await facade.refreshAll();
    const snap = facade.getSnapshot();

    // Enrollment: no fabricated 'cli' host, real adapters, truthful autoApprove state
    expect(snap.enrollment.autoApprove).toEqual({ state: 'on', ruleCount: 2 });
    expect(snap.enrollment.pending).toHaveLength(1);
    expect(snap.enrollment.pending[0]).toMatchObject({
      id: 'req-uuid-9999',
      requester: 'worker-delta',
      host: null,
      fingerprint: 'amber-cedar-delta-echo-frost-grove-haven-ivory',
      adapters: ['nats', 'local'],
    });

    // Records: no fabricated 'default' sink; parses target object + marker + subject + from
    expect(snap.records[0]).toMatchObject({
      id: 'rec-1001',
      marker: 'HANDOFF',
      subject: 'Ship Cycle 4 parity',
      from: 'alpha-1111',
      targetIssue: 'ref-36',
      targetFrom: 'subject',
      claimedBy: 'beta-2222',
      refs: ['doc:web-ui'],
    });

    // Service & Updates: ISO started_at separated from duration uptime; latestVersion null when unchecked
    expect(snap.service).toEqual({
      state: 'running',
      startedAt: '2026-12-11T00:00:00Z',
      uptime: null,
      healthy: true,
      supervisorId: null,
      failedExtensions: [],
    });
    expect(snap.updates).toEqual({
      currentVersion: '2.3.6',
      latestVersion: null,
      updateAvailable: false,
    });

    // Extension detail: reads SlackExtension detail error, v2.3.9 subprocess code fallback, and preserves DLQ ids
    const extDetail = await facade.getExtensionDetail('slack');
    expect(extDetail.metrics).toBeUndefined();
    expect(extDetail.health['Last error']).toBe('socket token revoked');
    expect(extDetail.dlq.map((d) => d.id)).toEqual(['dlq-1', 'dlq-2']);

    const subMock: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'extension_health') {
          return { ok: false, extensions: { 'sub-pin': { ok: false, code: 'digest_mismatch', circuit: 'closed' } } };
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };
    const subFacade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), subMock);
    const subDetail = await subFacade.getExtensionDetail('sub-pin');
    expect(subDetail.health['Last error']).toBe('digest_mismatch');

    // MCP isError structured reports for unhealthy extension_health and failing doctor are preserved
    expect(
      unwrapMcpToolResult('extension_health', {
        isError: true,
        content: [{ type: 'text', text: JSON.stringify({ ok: false, extensions: { slack: { ok: false, detail: 'missing token' } } }) }],
      }),
    ).toEqual({ ok: false, extensions: { slack: { ok: false, detail: 'missing token' } } });
    expect(
      unwrapMcpToolResult('doctor', {
        isError: true,
        content: [{ type: 'text', text: JSON.stringify({ checks: [{ id: 'nats', level: 'fail', text: 'unreachable' }] }) }],
      }),
    ).toEqual({ checks: [{ id: 'nats', level: 'fail', text: 'unreachable' }] });
    expect(() =>
      unwrapMcpToolResult('status', {
        isError: true,
        content: [{ type: 'text', text: JSON.stringify({ error: { message: 'boom' } }) }],
      }),
    ).toThrow(/boom/);

    // buildBusChildEnv aligns MCP + CLI sessions to the same signed operator session in operator mode
    const opCfg = loadConfig({
      AGENT_BUS_UI_MODE: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'ryan',
      AGENT_BUS_OPERATOR_NAME: 'Ryan Helms',
    });
    const opChildEnv = buildBusChildEnv(opCfg, {});
    expect(opChildEnv['AGENT_BUS_ACTOR_KIND']).toBe('operator');
    expect(opChildEnv['AGENT_BUS_OPERATOR_HANDLE']).toBe('ryan');
    expect(opChildEnv['AGENT_BUS_SESSION_ID']).toBe('ui-operator-ryan');
    expect(opChildEnv['AGENT_BUS_NO_REGISTER']).toBeUndefined();

    const roChildEnv = buildBusChildEnv(loadConfig({}), {});
    expect(roChildEnv['AGENT_BUS_NO_REGISTER']).toBe('1');
    expect(roChildEnv['AGENT_BUS_ACTOR_KIND']).toBeUndefined();
  });

  it('normalizes v2.4–v2.5.1 supervised extensions, drops host paths/env_vars, enforces operator-only logs, and propagates held + ABEXT buckets (Cycle 7)', async () => {
    const fakePathA = ['/', 'Us', 'ers/alice/.local/state/ext/data'].join('');
    const fakePathB = ['/', 'ho', 'me/ops/secret/pkg'].join('');
    const fakeTok = ['ab', '_', 'fedcba9876543210', '0123456789abcdef'].join('');

    const mockSource: BusSource = {
      kind: 'mcp',
      start: async () => {},
      stop: async () => {},
      onResourceUpdated: () => () => {},
      callTool: vi.fn(async (name: string) => {
        if (name === 'status') {
          return {
            version: '2.5.1',
            agent: 'ryan-op',
            backbone: { type: 'nats', namespace: 'bus', stream: 'ABUS_bus', servers: ['tls://bus.example:4222'] },
            routes: ['nats'],
            adapters: { nats: { paused: false } },
          };
        }
        if (name === 'inbox') {
          return [
            {
              id: 'env-held-1',
              ts: '2026-12-11T04:00:00Z',
              from: 'alpha-1111',
              to: 'ryan-op',
              marker: 'PROGRESS',
              subject: 'Quiet hours update',
              body: 'Delivered once quiet hours end.',
              held: true,
              handled: false,
            },
          ];
        }
        if (name === 'extension_list') {
          return {
            'audit-bridge': {
              name: 'audit-bridge',
              type: 'subprocess',
              driver: 'subprocess',
              runtime: 'node',
              mode: 'bridge',
              fsm_state: 'ready',
              installed: true,
              enabled: true,
              paused: false,
              version: '0.4.0',
              release_tag: 'v0.4.0',
              repository: 'example/audit-bridge',
              supervisor_id: 'sup-node-01',
              rooms: ['ops-*'],
              markers: ['DECISION'],
              checkpoint: { seq: 0 },
              last_seq: 684,
              dlq_count: 0,
              restarts_total: 0,
              consecutive_failures: 0,
              data_dir: fakePathA,
              install_dir: fakePathB,
              env_vars: ['SENSITIVE_API_KEY', 'PRIVATE_WEBHOOK'],
            },
          };
        }
        if (name === 'extension_supervisor_status') {
          return {
            namespace: 'bus',
            buckets: {
              registry: 'ABEXT_REGISTRY_bus',
              blobs: 'ABEXT_BLOBS_bus',
              state: 'ABEXT_STATE_bus',
              leases: 'ABEXT_LEASES_bus',
              checkpoint: 'ABEXT_CHECKPOINT_bus',
              dlq: 'ABEXT_DLQ_bus',
            },
            nodes: [
              {
                supervisor_id: 'sup-node-01',
                version: '2.5.1',
                namespace: 'bus',
                capabilities: [
                  { driver: 'subprocess', runtime: 'native', available: true },
                  { driver: 'subprocess', runtime: 'node', available: true, version: '24.24.0' },
                  { driver: 'wasm', runtime: 'wasm', available: false },
                ],
                active_leases: ['audit-bridge'],
                updated_at: '2026-12-11T05:00:00Z',
              },
            ],
            extensions: {
              'relay-worker': {
                name: 'relay-worker',
                driver: 'subprocess',
                runtime: 'python3',
                mode: 'replicate',
                fsm_state: 'quarantined',
                enabled: true,
                paused: false,
                version: '1.2.0',
                supervisor_id: 'sup-node-01',
                last_seq: 42,
                dlq_count: 2,
                restarts_total: 4,
                consecutive_failures: 4,
                last_error: `crash loop opening ${fakePathA}/spool`,
              },
            },
          };
        }
        if (name === 'extension_health') {
          return {
            ok: true,
            source: 'supervisor',
            extensions: {
              'audit-bridge': {
                ok: true,
                detail: 'Worker summary',
                metric_order: ['untrusted', 'latency_ms.mean', 'latency_ms.mean', 'messages'],
                metrics: {
                  messages: 25,
                  latency_ms: { mean: 13.5, min: 0, notes: 'private', nested: { x: 1 } },
                  invalid: [7],
                  'bad label': 3,
                },
                delivered: 16,
                acked: 16,
                nacked: 2,
                in_flight: 1,
                queued_inbound: 3,
                written: 99,
              },
            },
          };
        }
        if (name === 'extension_logs') {
          return {
            ok: true,
            name: 'audit-bridge',
            supervisor_id: 'sup-node-01',
            fsm_state: 'ready',
            lines: [
              `booted with ${fakeTok}`,
              `read config at ${fakePathA}/config.json and ${fakePathB}/entry.mjs`,
            ],
          };
        }
        if (name === 'service_status') {
          return {
            status: 'running',
            started_at: '2026-12-11T04:00:00Z',
            healthy: true,
            supervisor_id: 'sup-node-01',
            failed_extensions: { 'broken-tap': `failed reading ${fakePathB}` },
          };
        }
        if (name === 'nats_grants') {
          return { namespace: 'bus', publish: [], subscribe: [] };
        }
        return [];
      }) as BusSource['callTool'],
      runCli: vi.fn(async () => ({})) as BusSource['runCli'],
    };

    // 1. Readonly mode rejects getExtensionLogs with 403
    const roFacade = new BusBridgeFacade(loadConfig({ AGENT_BUS_UI_MODE: 'readonly' }), mockSource);
    await roFacade.refreshAll();
    await expect(roFacade.getExtensionLogs('audit-bridge')).rejects.toMatchObject({
      statusCode: 403,
      code: 'readonly_mode',
    });

    // 2. Operator mode returns scrubbed logs, drops host paths & env_vars, merges last_seq + null lag + supervisors + ABEXT buckets
    const opFacade = new BusBridgeFacade(
      loadConfig({
        AGENT_BUS_UI_MODE: 'operator',
        AGENT_BUS_OPERATOR_HANDLE: 'ryan',
        AGENT_BUS_OPERATOR_NAME: 'Ryan Helms',
      }),
      mockSource,
    );
    await opFacade.refreshAll();
    const snap = opFacade.getSnapshot();
    const serialized = JSON.stringify(snap);

    expect(serialized).not.toContain('SENSITIVE_API_KEY');
    expect(serialized).not.toContain('PRIVATE_WEBHOOK');
    expect(serialized).not.toContain('env_vars');
    expect(serialized).not.toContain('data_dir');
    expect(serialized).not.toContain('install_dir');
    expect(serialized).not.toContain(fakePathA);
    expect(serialized).not.toContain(fakePathB);

    const audit = snap.extensions.find((e) => e.name === 'audit-bridge');
    expect(audit).toMatchObject({
      runtime: 'node',
      driver: 'subprocess',
      state: 'ready',
      checkpoint: 684,
      lag: null,
      supervised: true,
      installed: true,
      version: '0.4.0',
      repository: 'example/audit-bridge',
    });
    const relay = snap.extensions.find((e) => e.name === 'relay-worker');
    expect(relay).toMatchObject({
      state: 'quarantined',
      restartsTotal: 4,
      consecutiveFailures: 4,
      dlqCount: 2,
    });
    expect(relay?.lastError).toContain('~/');

    expect(snap.supervisors).toEqual([
      {
        supervisorId: 'sup-node-01',
        version: '2.5.1',
        runtimes: ['native', 'node 24.24.0'],
        activeLeases: ['audit-bridge'],
        updatedAt: '2026-12-11T05:00:00Z',
      },
    ]);

    expect(snap.envelopes.find((e) => e.id === 'env-held-1')?.held).toBe(true);
    expect(snap.service.supervisorId).toBe('sup-node-01');
    expect(snap.service.failedExtensions).toEqual([
      { name: 'broken-tap', reason: 'failed reading ~/secret/pkg' },
    ]);

    // Health omits Acked / In flight, uses Delivered instead of Events written, keeps Nacked & Queued inbound (>0)
    const detail = await opFacade.getExtensionDetail('audit-bridge');
    expect(detail.metrics).toEqual([
      { name: 'latency_ms.mean', value: 13.5 },
      { name: 'messages', value: 25 },
      { name: 'latency_ms.min', value: 0 },
    ]);
    expect(detail.health).toEqual({
      Delivered: '16',
      Nacked: '2',
      'Queued inbound': '3',
    });

    // NATS topology appends reported ABEXT_* buckets
    const topo = await opFacade.getNatsTopology();
    expect(topo.buckets.map((b) => b.name)).toContain('ABEXT_REGISTRY_bus');
    expect(topo.buckets.map((b) => b.name)).toContain('ABEXT_DLQ_bus');

    // Operator logs scrub tokens and embedded home paths
    const logs = await opFacade.getExtensionLogs('audit-bridge');
    expect(logs.lines[0]).toBe('booted with [REDACTED]');
    expect(logs.lines[1]).toBe('read config at ~/.local/state/ext/data/config.json and ~/secret/pkg/entry.mjs');
    const fakeWinPath = ['C:', `${'Us'}ers`, 'bob', 'app.log'].join('\\');
    expect(scrubLogLine(`path ${fakeWinPath}`)).toBe('path ~/app.log');
  });
});

describe('worker measurement validation', () => {
  it('accepts only bounded numeric fields and excludes nested data, arrays and free text', () => {
    const measurements = supervisorMetrics({
      messages: 0, value: Number.POSITIVE_INFINITY, missing: null, list: [23],
      nested: { first: 1, further: { second: 2 } }, detail: 'ignored', 'bad label': 8,
      ...Object.fromEntries(Array.from({ length: 60 }, (_, i) => [`gauge_${i}`, i])),
    }, ['nested.first', 'missing', 'bad label', 'messages']);
    expect(measurements).toHaveLength(24);
    expect(measurements.slice(0, 3)).toEqual([
      { name: 'nested.first', value: 1 }, { name: 'messages', value: 0 }, { name: 'gauge_0', value: 0 },
    ]);
    expect(supervisorMetrics(null)).toEqual([]);
  });
});

describe('operator event isolation', () => {
  it('keeps a second connection and a reconnect bound to their own operator after an action', async () => {
    const config = loadConfig({ AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'default' });
    const source = new HybridBusSource(config);
    vi.spyOn(source, 'callTool').mockResolvedValue([]);
    vi.spyOn(source, 'runCli').mockResolvedValue({});
    const facade = new BusBridgeFacade(config, source);
    const actor = { handle: 'sender', name: 'Sender', email: 'sender@example.test' };
    const viewer = { handle: 'second', name: 'Second' };
    const frames: string[] = [];
    const sink = { write(frame: string): boolean { frames.push(frame); return true; } };
    const close = facade.subscribeEvents(sink, 0, viewer);
    await facade.executeAction('adapter_resume', { adapter: 'ALL' }, actor);
    await facade.executeAction('adapter_resume', { adapter: 'ALL' }, actor);
    close();
    const closeReplay = facade.subscribeEvents(sink, 1, viewer);
    closeReplay();
    expect(frames).toHaveLength(4);
    for (const frame of frames) {
      expect(frame).toContain('"actingOperator":{"handle":"second"');
      expect(frame).not.toContain('sender@example.test');
    }
  });
});

describe('operator bridge projections', () => {
  it('merges enrollment request shapes without displaying duplicates or granted rows', async () => {
    const config = loadConfig({});
    const source = new HybridBusSource(config);
    let auto: object = { env_off: true, paused: true, rules: [{}, {}] };
    vi.spyOn(source, 'callTool').mockImplementation(async name => {
      if (name === 'enroll_pending') {
        return {
          incoming: [null, { id: 'shared', requester: 'reviewer', adapters: ['nats', 42, ' '] }],
          pending: [{ id: 'shared', requester: 'duplicate' }, { id: 'approved', granted: true }],
          requests: [
            { request_id: 'remote', from: 'worker', words: 'sample fingerprint', created_at: '2026-12-11T00:00:00Z' },
          ],
          local: [{ id: 'local', expires_at: '2026-12-11T01:00:00Z' }, { agent: 'missing-id' }],
        };
      }
      if (name === 'enroll_auto_status') return auto;
      return [];
    });
    const facade = new BusBridgeFacade(config, source);
    await facade.refreshAll();
    expect(facade.getSnapshot().enrollment).toEqual({
      autoApprove: { state: 'env_off', ruleCount: 2 },
      pending: [
        { id: 'shared', requester: 'reviewer', host: null, fingerprint: '', adapters: ['nats'], requestedAt: null, expiresAt: null },
        {
          id: 'remote', requester: 'worker', host: null, fingerprint: 'sample fingerprint',
          adapters: [], requestedAt: '2026-12-11T00:00:00Z', expiresAt: null,
        },
        { id: 'local', requester: 'unknown', host: null, fingerprint: '', adapters: [], requestedAt: null, expiresAt: '2026-12-11T01:00:00Z' },
      ],
    });
    auto = { paused: true, enabled: true, rules: [{}] };
    await facade.refreshAll();
    expect(facade.getSnapshot().enrollment.autoApprove).toEqual({ state: 'paused', ruleCount: 1 });
    auto = { enabled: true };
    await facade.refreshAll();
    expect(facade.getSnapshot().enrollment.autoApprove).toEqual({ state: 'on', ruleCount: 0 });
    auto = {};
    await facade.refreshAll();
    expect(facade.getSnapshot().enrollment.autoApprove).toEqual({ state: 'off', ruleCount: 0 });
  });

  it('shows immediate adapter pauses and removes each overlay on resume', async () => {
    const config = loadConfig({ AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'reviewer' });
    const source = new HybridBusSource(config);
    vi.spyOn(source, 'callTool').mockImplementation(async name => name === 'status'
      ? { identity: { mailbox: 'reviewer' }, adapters: { local: {}, nats: {} } }
      : []);
    const run = vi.spyOn(source, 'runCli').mockResolvedValue({});
    const facade = new BusBridgeFacade(config, source);
    const operator = { handle: 'reviewer', name: 'Reviewer' };
    await facade.refreshAll();

    await facade.executeAction('adapter_pause', { adapter: 'local', reason: ' Maintenance ' }, operator);
    await facade.executeAction('adapter_pause', { adapter: 'nats' }, operator);
    expect(facade.getSnapshot().adapters.slice(1)).toEqual([
      expect.objectContaining({ adapter: 'local', paused: true, pausedBy: '@reviewer', reason: 'Maintenance' }),
      expect.objectContaining({ adapter: 'nats', paused: true, pausedBy: '@reviewer', reason: null }),
    ]);
    expect(run).toHaveBeenCalledWith(
      ['pause', '--as-operator', '--operator-handle', 'reviewer', '--operator-name', 'Reviewer', 'local', '--reason', 'Maintenance'],
      { envExtra: { AGENT_BUS_OPERATOR_HANDLE: 'reviewer', AGENT_BUS_OPERATOR_NAME: 'Reviewer', AGENT_BUS_ACTOR_KIND: 'operator' } },
    );

    await facade.executeAction('adapter_resume', { adapter: 'local' }, operator);
    expect(facade.getSnapshot().adapters.slice(1).map(({ adapter, paused }) => [adapter, paused])).toEqual([['local', false], ['nats', true]]);
    await facade.executeAction('adapter_resume', { adapter: 'ALL' }, operator);
    expect(facade.getSnapshot().adapters.every(adapter => !adapter.paused)).toBe(true);
  });
});

describe('Console topology and configuration diagnostics', () => {
  it('merges grant permissions and retains verified topology when grant inspection is unavailable', async () => {
    const config = loadConfig({ AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'reviewer' });
    const source = new HybridBusSource(config);
    let offline = false;
    const call = vi.spyOn(source, 'callTool').mockImplementation(async name => {
      if (name === 'status') return {
        identity: { mailbox: 'reviewer' },
        backbone: { type: 'nats', namespace: 'review', stream: 'EVENTS_review' },
      };
      if (name === 'nats_grants') {
        if (offline) throw new Error('Grant inspection unavailable');
        return {
          namespace: 'review',
          buckets: ['DIRECTORY', null, { kind: 'ignored' }, { name: 'ARCHIVES', kind: 'object' }],
          permissions: { publish: { allow: ['room.update', false] }, subscribe: ['room.update', '_INBOX.>', null] },
          grants: [null, { subject: 'room.read', subscribe: true }],
        };
      }
      return [];
    });
    const facade = new BusBridgeFacade(config, source);
    expect(await facade.getNatsTopology()).toEqual({ stream: null, buckets: [], grants: [] });
    expect(call).not.toHaveBeenCalled();
    await facade.refreshAll();
    expect(await facade.getNatsTopology()).toEqual({
      stream: 'EVENTS_review',
      buckets: [{ name: 'DIRECTORY', kind: 'kv' }, { name: 'ARCHIVES', kind: 'object' }],
      grants: [
        { subject: 'room.update', publish: true, subscribe: true, broad: false },
        { subject: '_INBOX.>', publish: false, subscribe: true, broad: true },
        { subject: 'room.read', publish: false, subscribe: true, broad: false },
      ],
    });
    expect(call).toHaveBeenCalledWith('nats_grants', { role: 'extension', namespace: 'review', bridge: true });
    offline = true;
    const fallback = await facade.getNatsTopology();
    expect(fallback.stream).toBe('EVENTS_review');
    expect(fallback.buckets.map(bucket => bucket.kind)).toEqual(['directory', 'protocol', 'rooms', 'records', 'nonces']);
    expect(fallback.grants).toEqual([]);
  });

  it('uses inherited config provenance, scrubs sensitive values, and leaves unlabelled rows built-in', async () => {
    const config = loadConfig({});
    const source = new HybridBusSource(config);
    const dotfile = ['', 'ho' + 'me', 'fixture', '.config', 'agent-bus.json'].join('/');
    vi.spyOn(source, 'callTool').mockResolvedValue({
      effective: {
        adapters: { nats: { auth_token: 'demo', token_env: 'BUS_LOGIN', peers: ['editor', 'worker'] } },
        exclusive: false,
      },
      sources: { adapters: dotfile, 'adapters.nats.token_env': 'environment' },
    });
    const facade = new BusBridgeFacade(config, source);
    expect(await facade.getConfigExplain()).toEqual([
      { key: 'adapters.nats.auth_token', value: '[REDACTED]', source: '~/.config/agent-bus.json' },
      { key: 'adapters.nats.token_env', value: 'BUS_LOGIN', source: 'environment' },
      { key: 'adapters.nats.peers', value: '["editor","worker"]', source: '~/.config/agent-bus.json' },
      { key: 'exclusive', value: 'false', source: 'built-in' },
    ]);
  });
});
