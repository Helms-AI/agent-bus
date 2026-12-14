// @vitest-environment node
import { appendFileSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BusBridgeFacade } from '../server/facade';
import { WiretapTailer } from '../server/wiretap';

const ts = '2026-01-02T10:30:00Z';
const room = 'build';
const envelope = { id: 'check', from: 'reader', body: 'Ready', room, to: room, ts };
let bridge: BusBridgeFacade;
let dir: string;

function setup(path?: string): CliBusSource {
  const config = loadConfig({
    AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'reader', AGENT_BUS_UI_WIRETAP: path,
  });
  const source = new CliBusSource(config);
  vi.spyOn(source, 'callTool').mockResolvedValue([]);
  vi.spyOn(source, 'runCli').mockResolvedValue({});
  bridge = new BusBridgeFacade(config, source);
  return source;
}

beforeEach(() => {
  vi.useFakeTimers();
  dir = mkdtempSync(join(tmpdir(), 'console-bridge-'));
});
afterEach(async () => {
  await bridge?.stop();
  vi.restoreAllMocks();
  vi.useRealTimers();
  rmSync(dir, { recursive: true, force: true });
});

describe('wiretap reconciliation', () => {
  it('keeps the sequence watermark across invalid rows, rotation and alternate event shapes', () => {
    expect(new WiretapTailer(dir).poll()).toEqual([]);
    const path = join(dir, 'log');
    const tap = new WiretapTailer(path);
    const rows = [
      null, [], { kind: 'post' }, { kind: 'create' }, { kind: 'members' }, { kind: 'archive' },
      { kind: 'unknown' }, { kind: 'protocol' },
      { seq: 1, ts, payload: { kind: 'create', room, actor: 'reader' } },
      { seq: 1, kind: 'archive', room },
      { seq: 2, ts, kind: 'members', payload: { name: room, changes: [['reader','member'],null,{}, { address: 'agent', status: 'invited' }] } },
      { seq: 3, ts, kind: 'archive', name: room },
      { seq: 4, ts, kind: 'protocol', ref: { sequence: 3, revision: 'draft' } },
      { seq: 5, ts, kind: 'protocol', sequence: 4, revision: 'current' },
    ];
    writeFileSync(path, ' \n{\n' + rows.map(row => JSON.stringify(row)).join('\n') + '\n');
    expect(tap.poll()).toEqual([
      { kind: 'protocol', ts: new Date().toISOString(), seq: 0, sequence: 0, revision: '' },
      { seq: 1, ts, kind: 'create', room: { name: room }, actor: 'reader' },
      { seq: 2, ts, kind: 'members', roomName: room, changes: [{ address: 'reader', status: 'member' }, { address: 'agent', status: 'invited' }] },
      { seq: 3, ts, kind: 'archive', roomName: room, at: ts },
      { seq: 4, ts, kind: 'protocol', sequence: 3, revision: 'draft' },
      { seq: 5, ts, kind: 'protocol', sequence: 4, revision: 'current' },
    ]);
    writeFileSync(path, [4, 6].map(seq => JSON.stringify({ seq, kind: 'members', room })).join('\n') + '\n');
    expect(tap.poll()).toEqual([{ seq: 6, ts: new Date().toISOString(), kind: 'members', roomName: room, changes: [] }]);
    expect(tap.watermark).toBe(6);
  });

  it('applies membership deltas, retains prior owners and tracks archives across separate polls', async () => {
    const path = join(dir, 'log');
    writeFileSync(path, [
      { kind: 'create', room: { id: room, purpose: 'Check', private: false, refs: ['doc', 5] }, actor: 'reader' },
      { kind: 'create', room },
      { kind: 'create', room: {} },
      { kind: 'create', room: { name: 'done', state: 'archived', archived_at: ts, members: [] } },
      { kind: 'members', room: { name: room }, changes: [['agent', 'invited']] },
      { kind: 'members', room: 'other', changes: [['new', 'member']] },
      { kind: 'post', envelope },
      { kind: 'post', envelope: { ...envelope, body: 'Duplicate' } },
      { kind: 'archive', room: 'absent' },
      { kind: 'protocol' },
    ].map((row, i) => JSON.stringify({ ...row, seq: i + 1, ts })).join('\n') + '\n');
    const source = setup(path);
    vi.mocked(source.callTool).mockImplementation(async name => {
      if (name === 'identity_list') return [{ address: 'agent', actor_kind: 'operator' }];
      return null;
    });
    await bridge.start();
    expect(bridge.getSnapshot()).toMatchObject({
      rooms: [
        { name: room, purpose: 'Check', owner: 'reader', members: [{ address: 'reader' }, { address: 'agent', status: 'invited' }] },
        { name: 'done', state: 'archived', archivedAt: ts },
        { name: 'other', members: [{ address: 'new' }] },
      ],
      envelopes: [{ body: 'Ready' }],
    });
    appendFileSync(path, [
      { kind: 'members', room, changes: [['agent', 'member']] },
      { kind: 'archive', room: { name: room }, at: ts },
      { kind: 'protocol' },
    ].map((row, i) => JSON.stringify({ ...row, seq: i + 11 })).join('\n') + '\n');
    await vi.advanceTimersByTimeAsync(150);
    expect(bridge.getSnapshot().rooms[0]).toMatchObject({
      state: 'archived', archivedAt: ts, members: [{ address: 'reader' }, { address: 'agent', actorKind: 'operator', status: 'member' }],
    });
    expect(bridge.getSnapshot().archivedRoomsCount).toBe(2);
    expect(vi.mocked(source.callTool).mock.calls.filter(([name]) => name === 'protocol_show')).toHaveLength(2);
  });
});

describe('Console detail projections', () => {
  it('decodes claims from both nested and flat records, keeping identifiers and timestamps distinct', async () => {
    const source = setup();
    const records = [
      null, {}, { envelope: { id: 'a', subject: 'Review', marker: 'note', refs: [null,'doc'], from: 'agent' },
        state: 'claimed', claimer: 'reader', target: { issue: 'change', from: 'ticket' }, lease_until: ts, claimed_at: ts },
      { id: 'b', target: 'build', marker: 'record', subject: 'Build', state: 'done', done_at: ts, refs: ['ref'], from: 'builder' },
      { id: 'c', target: {}, state: 'failed', updated_at: ts, attempts: 2, last_error: 'offline', claimed_by: 'builder' },
      { id: 'd', state: 'skipped', created_at: ts, error: 'duplicate' },
      { id: 'e' }, { id: 'f', state: 'future' },
    ];
    vi.mocked(source.callTool).mockImplementation(async name => name === 'records' ? { records } : []);
    await bridge.refreshAll();
    expect(bridge.getSnapshot().records).toMatchObject([
      { id: 'a', marker: 'NOTE', state: 'claimed', subject: 'Review', from: 'agent', refs: ['doc'], claimedBy: 'reader',
        leaseUntil: ts, updatedAt: ts, targetIssue: 'change', targetFrom: 'ticket' },
      { id: 'b', marker: 'RECORD', state: 'done', subject: 'Build', from: 'builder', refs: ['ref'], targetIssue: 'build', updatedAt: ts },
      { id: 'c', state: 'failed', claimedBy: 'builder', targetIssue: null, attempts: 2, lastError: 'offline', updatedAt: ts },
      { id: 'd', state: 'skipped', lastError: 'duplicate', updatedAt: ts },
      { id: 'e', state: 'pending', marker: 'RECORD', lastError: null },
      { id: 'f', state: 'pending' },
    ]);
  });

  it('joins viewers, historical aliases, read reactions and timeout state without ambiguous aliases', async () => {
    const source = setup();
    vi.mocked(source.callTool).mockImplementation(async name => {
      switch (name) {
        case 'identity_list': return { sessions: [
          null, {}, { mailbox: 'reader', alias: 'Reviewer', online: true, viewing_room: room, operator: { handle: 'reader', email: 'reader@example.test' }, actor_kind: 'operator', metadata: { team: 'build' } },
          { agent: 'builder', lease_active: true, viewing_room: room, presence: 'typing', operator: {} },
          { address: 'first', agent: 'shared' }, { address: 'second', agent: 'shared' },
        ] };
        case 'inbox': return [envelope, { ...envelope, id: 'next', from: 'shared' }];
        case 'requests': return { pending: { requests: [{ envelope: { id: 'check' } }, { envelope_id: 'next' }, {}] } };
        case 'timeouts': return { timeouts: [{ id: 'check' }] };
        case 'room_list': return { rooms: [null, {}, { room, private: false, members: ['reader'], refs: ['doc', 0] }] };
        case 'room_members': return { members: ['builder', {}, { agent: 'first', joined_at: ts }, { id: 'second', actor_kind: 'operator', status: 'invited', at: ts }] };
        case 'reactions': return { reactions: [{}, { target_id: 'check', groups: [
          { emoji: 'other' }, { emoji: 'eyes', actors: [{ address: 'first', at: ts }, { address: 'second', at: 'bad' }, { address: 'first', at: ts }] },
        ] }] };
        default: return [];
      }
    });
    await bridge.refreshAll();
    const snapshot = bridge.getSnapshot();
    expect(snapshot.envelopes.find(e => e.id === 'check')).toMatchObject({
      timedOut: true, actorKind: 'operator', fromAlias: 'Reviewer', seenBy: [{ address: 'first', at: ts }],
      operator: { handle: 'reader', name: 'reader', email: 'reader@example.test' },
    });
    expect(snapshot.envelopes.find(e => e.id === 'next')?.fromAlias).toBe('shared');
    expect(snapshot.openRequestIds).toEqual(['next']);
    expect(snapshot.rooms).toMatchObject([{
      name: room, refs: ['doc'], membersKnown: true, viewers: [{ address: 'reader', presence: 'viewing' }, { address: 'builder', presence: 'typing' }],
      members: [{ address: 'builder' }, { address: 'first', at: ts }, { address: 'second', actorKind: 'operator', status: 'invited' }],
    }]);
  });
});

describe('Console runtime reports', () => {
  it('keeps individual pause reasons separate from global and inherited pauses', async () => {
    const source = setup();
    const adapters = { ALL: {}, local: {}, nats: {}, secondary: { paused: true, paused_by: 'reader', reason: 'manual' } };
    vi.mocked(source.callTool).mockImplementation(async name => name === 'status' ? { adapters } : []);
    const actor = { handle: 'reader', name: 'Reader' };
    await bridge.executeAction('adapter_pause', { adapter: 'ALL', reason: ' repair ' }, actor);
    expect(bridge.getSnapshot().adapters).toMatchObject([
      { adapter: 'ALL', paused: true, pausedBy: '@reader', reason: 'repair' },
      { adapter: 'local', pausedViaAll: true, reason: null, pausedBy: null },
      { adapter: 'nats', pausedViaAll: true, reason: null, pausedBy: null },
      { adapter: 'secondary', pausedViaAll: false, reason: 'manual', pausedBy: 'reader' },
    ]);
    await bridge.executeAction('adapter_resume', { adapter: 'ALL', reason: 'done' }, actor);
    expect(bridge.getSnapshot().adapters[1]?.paused).toBe(false);
    await bridge.executeAction('adapter_pause', { adapter: 'local' }, actor);
    expect(bridge.getSnapshot().adapters[1]).toMatchObject({ paused: true, reason: null, pausedBy: '@reader' });
    await bridge.executeAction('adapter_resume', { adapter: 'local' }, actor);
    expect(bridge.getSnapshot().adapters[1]?.paused).toBe(false);
    vi.mocked(source.callTool).mockImplementation(async name => name === 'status' ? {
      adapters, paused: ['nats', { name: 'local', paused_at: ts, paused_by: 'admin' }], paused_all: false,
    } : []);
    await bridge.refreshAll();
    expect(bridge.getSnapshot().adapters[1]).toMatchObject({ paused: true, pausedSince: ts, pausedBy: 'admin' });
    expect(bridge.getSnapshot().adapters[2]?.paused).toBe(true);
    vi.mocked(source.callTool).mockImplementation(async name => name === 'status' ? {
      adapters, paused: { ALL: true, local: { paused: false }, nats: { by: 'admin' } },
    } : []);
    await bridge.refreshAll();
    expect(bridge.getSnapshot().adapters[1]?.pausedViaAll).toBe(true);
    expect(bridge.getSnapshot().adapters[2]).toMatchObject({ pausedViaAll: false, pausedBy: 'admin' });
  });

  it('combines supervisor-only data and typed service updates when the extension list fails', async () => {
    const source = setup();
    vi.mocked(source.callTool).mockImplementation(async name => {
      switch (name) {
        case 'extension_list': throw new Error('catalog offline');
        case 'extension_supervisor_status': return {
          nodes: [
            null, {}, { supervisor_id: 'beta' },
            { supervisor_id: 'alpha', active_leases: ['build', '', null], capabilities: [
              { available: true, runtime: 'swift', version: '6' }, { available: true, driver: 'node' },
              { available: true }, { available: false, runtime: 'other' },
            ] },
          ],
          buckets: { extra: 'extra-bucket', absent: null },
          extensions: { reporter: { fsm_state: 'future', healthy: false }, editor: { fsm_state: 'PAUSED' }, renderer: {} },
        };
        case 'status': return { identity: { legacy: true, principal: 'reader' }, backbone: { type: 'nats', namespace: 'local', servers: ['unconfigured'] } };
        case 'service_status': return { running: true, uptime: ts, failed_extensions: { ' ': 'empty', reporter: 'retrying', reader: 'missing' } };
        case 'update_status': return { version: '1.0.0', staged_version: '1.0.1' };
        case 'nats_grants': return { stream: 'BUS', buckets: ['data'] };
        default: return [];
      }
    });
    await bridge.refreshAll();
    expect(bridge.getSnapshot()).toMatchObject({
      status: { identity: 'reader', endpointHost: 'unconfigured' },
      supervisors: [{ supervisorId: 'alpha', runtimes: ['swift 6', 'node'], activeLeases: ['build'] }, { supervisorId: 'beta' }],
      extensions: [{ name: 'editor', state: 'paused' }, { name: 'renderer', state: 'running' }, { name: 'reporter', state: 'failing' }],
      service: { state: 'running', uptime: null, startedAt: ts, failedExtensions: [{ name: 'reader', reason: 'missing' }, { name: 'reporter', reason: 'retrying' }] },
      updates: { currentVersion: '1.0.0', latestVersion: '1.0.1', updateAvailable: true },
    });
    expect(await bridge.getNatsTopology()).toMatchObject({ stream: 'BUS', buckets: [{ name: 'data' }, { name: 'extra-bucket', kind: 'extensions-extra' }] });
    vi.mocked(source.callTool).mockImplementation(async name => {
      if (name === 'service_status') return { uptime: '2m' };
      if (name === 'update_status') return { version: '1.0.1', latest_version: '1.0.1' };
      if (name === 'extension_list') return [{ name: 'reporter', paused: true }, null];
      return [];
    });
    await bridge.refreshAll();
    expect(bridge.getSnapshot()).toMatchObject({
      extensions: [{ name: 'reporter', state: 'paused' }], service: { state: 'stopped', uptime: '2m', startedAt: null }, updates: { updateAvailable: false },
    });
  });

  it('compares versioned adoption evidence by sequence, delivery, timestamp and usable status', async () => {
    const source = setup();
    vi.mocked(source.callTool).mockImplementation(async name => {
      if (name === 'protocol_show') throw new Error('offline');
      if (name === 'protocol_status') return {
        active: { sequence: '2', bundle: { rules: { NOTE: { description: 'Mark progress' }, EMPTY: {}, ACK: 'Received' } } },
        identities: [
          null, {}, { agent: 'alpha' }, { agent: 'alpha', sequence: '2', status: 'delivered' },
          { agent: 'alpha', sequence: 2, status: 'loaded', at: ts },
          { identity: 'beta', sequence: '1', status: 'ignored', at: ts }, { identity: 'beta', sequence: 1, status: 'loaded', at: ts },
          { address: 'gamma', sequence: 2, status: 'ignored' }, { address: 'gamma', sequence: 2, status: 'loaded', at: ts },
          { address: 'gamma', sequence: 2, status: 'ignored' }, { address: 'gamma' },
          { session: 'delta', sequence: 1, status: 'loaded' }, { session: 'delta', sequence: 1, status: 'delivered' },
          { agent: 'epsilon', sequence: '02' },
        ],
      };
      if (name === 'protocol_versions') return { versions: [{ sequence: '1' }, { sequence: '2' }] };
      return [];
    });
    await bridge.refreshAll();
    expect(bridge.getSnapshot().protocol).toMatchObject({
      head: { sequence: 2, revision: '', markers: ['NOTE', 'EMPTY', 'ACK'], rules: [{ summary: 'Mark progress' }, { summary: 'No rule summary' }, { summary: 'Received' }] },
      versions: [{ sequence: 2, state: 'active' }, { sequence: 1, state: 'superseded' }],
      adoption: [
        { identity: 'alpha', state: 'current' }, { identity: 'beta', state: 'behind' }, { identity: 'gamma', state: 'current' },
        { identity: 'delta', state: 'behind' }, { identity: 'epsilon', state: 'unconfirmed' },
      ],
    });
  });

  it('applies defaults for incomplete messages and keeps valid expiry and protocol fields', async () => {
    const source = setup();
    vi.mocked(source.callTool).mockImplementation(async name => name === 'inbox' ? {
      envelopes: [null, {}, { id: 'draft', room, to: room, ttl: 60, ts, protocol: { sequence: 2 }, fields: { count: 3 } }],
    } : []);
    await bridge.refreshAll();
    expect(bridge.getSnapshot().envelopes).toMatchObject([{
      id: 'draft', from: 'unknown', body: '', expiresAt: '2026-01-02T10:31:00.000Z',
      protocol: { id: 'agent-bus', sequence: 2, revision: '' }, fields: { count: '3' },
    }]);
  });

  it('shares a pending report across callers but never caches an unsuccessful attempt', async () => {
    const source = setup();
    vi.mocked(source.callTool).mockRejectedValueOnce(new Error('offline')).mockResolvedValue({
      checks: [{ level: 'warn', detail: 'slow' }, { level: 'fail', text: 'missing', fix: 'check profile' }, {}],
    });
    const requests = [bridge.runDoctor(), bridge.runDoctor(true)];
    await expect(Promise.allSettled(requests)).resolves.toMatchObject([{ status: 'rejected' }, { status: 'rejected' }]);
    expect(source.callTool).toHaveBeenCalledTimes(1);
    expect(source.callTool).toHaveBeenCalledWith('doctor', {});
    expect(await bridge.runDoctor()).toMatchObject({ checks: [
      { level: 'warn', detail: 'slow' }, { level: 'fail', detail: 'missing', fix: 'check profile' }, { level: 'ok', detail: '' },
    ] });
    expect(source.callTool).toHaveBeenCalledTimes(2);
  });
});
