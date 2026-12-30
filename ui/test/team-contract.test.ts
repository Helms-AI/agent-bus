// @vitest-environment node
import { describe, expect, it } from 'vitest';
import type { OperatorResourceResult, OperatorToolDescriptor } from '../server/operator-client';
import {
  TEAM_ACTIVITY_URI,
  OPERATOR_CONTRACT_VERSION,
  OPERATOR_FEATURES,
  TEAM_TOOLS,
  TeamClient,
  TeamContractError,
  decodeActivity,
  decodeInviteCandidates,
  decodeRoster,
  decodeRosterParticipant,
  decodeTeamActivity,
  decodeTeamMember,
  degradedRoster,
  groupRoster,
  type TeamPort,
} from '../server/team-contract';

const working = { state: 'working', label: 'running tests', since: '2026-12-14T10:00:00.000Z', source: 'reported' };
const idle = { state: 'idle', label: null, since: '2026-12-14T09:48:00.000Z', source: 'derived' };

const rosterWire = {
  room: 'team-room',
  revision: 'abc',
  participants: [
    { address: 'casey', status: 'member', kind: 'operator', name: 'Casey Doe', activity: idle },
    { address: 'builder', status: 'member', kind: 'agent', name: 'builder', owner: 'casey', activity: working },
    { address: 'stray', status: 'invited', kind: 'agent', name: 'stray', owner: null, activity: idle },
    { address: 'ghost', status: 'invited', kind: 'unknown', name: 'ghost', owner: null, activity: null },
  ],
};

class FakePort implements TeamPort {
  readonly calls: { name: string; args: Record<string, unknown> }[] = [];
  constructor(
    private readonly replies: Record<string, unknown>,
    private readonly tools: readonly string[] = Object.values(TEAM_TOOLS),
    private readonly resource = '{}',
  ) {}
  async callTool<T>(name: string, args: Record<string, unknown>): Promise<T> {
    this.calls.push({ name, args });
    return this.replies[name] as T;
  }
  async listTools(): Promise<readonly OperatorToolDescriptor[]> {
    return this.tools.map((name) => ({ name, inputSchema: {} }));
  }
  async readResource(uri: string): Promise<OperatorResourceResult> {
    return { contents: this.resource ? [{ uri, mimeType: 'application/json', text: this.resource }] : [] };
  }
}

describe('team contract decoders', () => {
  it('decodes a roster into a discriminated union', () => {
    const roster = decodeRoster(rosterWire);
    expect(OPERATOR_CONTRACT_VERSION).toBe('1.2.0');
    expect(OPERATOR_FEATURES).toContain('room-updates');
    expect(OPERATOR_FEATURES).toContain('room-receipts');
    expect(OPERATOR_FEATURES).toContain('participant-ownership');
    expect(roster.participants.map((p) => p.kind)).toEqual(['operator', 'agent', 'agent', 'unknown']);
    const agent = roster.participants[1];
    expect(agent?.kind === 'agent' && agent.owner).toBe('casey');
    expect(agent?.activity?.label).toBe('running tests');
    expect(Object.isFrozen(roster.participants)).toBe(true);
  });

  it('groups agents under their verified operator and keeps unowned rows apart', () => {
    const grouped = groupRoster(decodeRoster(rosterWire));
    expect(grouped.groups).toHaveLength(1);
    expect(grouped.groups[0]?.operator?.name).toBe('Casey Doe');
    expect(grouped.groups[0]?.agents.map((a) => a.address)).toEqual(['builder']);
    expect(grouped.unassigned.map((p) => p.address)).toEqual(['stray', 'ghost']);
    const orphanGroup = groupRoster(decodeRoster({ ...rosterWire, participants: [rosterWire.participants[1]] }));
    expect(orphanGroup.groups[0]?.operator).toBeNull();
  });

  it('rejects malformed and ambiguous answers', () => {
    const bad: unknown[] = [
      null,
      [],
      { ...rosterWire, participants: 'x' },
      { ...rosterWire, participants: [rosterWire.participants[1], rosterWire.participants[1]] },
      { ...rosterWire, room: '' },
      { ...rosterWire, room: 'bad\nroom' },
    ];
    for (const value of bad) expect(() => decodeRoster(value)).toThrow(TeamContractError);
    const agentWithoutOwner = { address: 'a', status: 'member', kind: 'agent', name: 'a', activity: idle };
    expect(() => decodeRosterParticipant(agentWithoutOwner)).toThrow(/agent owner/);
    expect(() => decodeRosterParticipant({ ...agentWithoutOwner, kind: 'robot', owner: null })).toThrow(/kind/);
    expect(() => decodeRosterParticipant({ ...agentWithoutOwner, owner: null, status: 'left' })).toThrow(/status/);
    expect(() => decodeActivity({ ...working, state: 'sleeping' })).toThrow(/state/);
    expect(() => decodeActivity({ ...working, source: 'guess' })).toThrow(/source/);
    expect(decodeActivity({ state: 'active', source: 'derived' })).toEqual({ state: 'active', label: null, since: null, source: 'derived' });
  });

  it('decodes invite candidates and team activity', () => {
    const candidates = decodeInviteCandidates({
      room: 'team-room',
      truncated: false,
      operators: [{
        address: 'riley', handle: 'riley', name: 'Riley Roe', room_status: 'none', activity: idle,
        agents: [{ address: 'riley-bot', name: 'riley-bot', room_status: 'invited', activity: working }],
      }],
    });
    expect(candidates.operators[0]?.agents[0]?.roomStatus).toBe('invited');
    expect(() => decodeInviteCandidates({ room: 'r', operators: [] })).toThrow(TeamContractError);
    expect(() => decodeInviteCandidates({
      room: 'r', truncated: false,
      operators: [{ address: 'a', handle: 'a', name: 'a', room_status: 'member', activity: idle, agents: [] }],
    })).toThrow(/room status/);

    const snapshot = decodeTeamActivity({
      revision: 'r1',
      participants: [
        { address: 'casey', kind: 'operator', name: 'Casey', activity: idle },
        { address: 'builder', kind: 'agent', name: 'builder', owner: 'casey', activity: working },
      ],
    });
    expect(snapshot.participants[1]).toMatchObject({ kind: 'agent', owner: 'casey' });
    expect(() => decodeTeamMember({ address: 'a', kind: 'agent', name: 'a', activity: idle })).toThrow(/owner/);
    expect(() => decodeTeamMember({ address: 'a', kind: 'unknown', name: 'a', activity: idle })).toThrow(/kind/);
  });

  it('builds a degraded roster from room_members on older servers', () => {
    const roster = degradedRoster('team-room', [
      { address: 'casey', status: 'member' },
      { address: 'casey', status: 'member' },
      { address: 'gone', status: 'left' },
      { address: 'stray', status: 'invited' },
    ]);
    expect(roster.revision).toBe('');
    expect(roster.participants).toEqual([
      { kind: 'unknown', address: 'casey', name: 'casey', status: 'member', owner: null, activity: null },
      { kind: 'unknown', address: 'stray', name: 'stray', status: 'invited', owner: null, activity: null },
    ]);
    expect(groupRoster(roster).unassigned).toHaveLength(2);
  });
});

describe('TeamClient', () => {
  it('reports capabilities so older servers degrade', async () => {
    expect(await new TeamClient(new FakePort({})).capabilities()).toEqual({
      roster: true, inviteCandidates: true, setActivity: true, messageOperator: true,
    });
    expect(await new TeamClient(new FakePort({}, ['room_members'])).capabilities()).toEqual({
      roster: false, inviteCandidates: false, setActivity: false, messageOperator: false,
    });
  });

  it('calls each tool with typed arguments and decodes the answer', async () => {
    const port = new FakePort({
      room_roster: rosterWire,
      room_invite_candidates: { room: 'team-room', operators: [], truncated: false },
      identity_set_activity: { address: 'builder', activity: working },
      message_operator: { envelope: { id: 'm1', thread: 't1' }, delivered: [{ adapter: 'local' }], failed: [] },
    }, undefined, JSON.stringify({ revision: 'r', participants: [] }));
    const team = new TeamClient(port);
    expect((await team.roster('team-room')).revision).toBe('abc');
    await team.inviteCandidates('team-room', '  riley ');
    await team.inviteCandidates('team-room', '   ');
    expect((await team.setActivity('working', ' running   tests ')).activity.state).toBe('working');
    await team.setActivity('idle');
    const receipt = await team.messageOperator({
      to: 'casey', marker: 'QUESTION', subject: 'Review', body: 'Please review.', needs: 'answer', thread: 't1', submissionId: 's1',
    });
    await team.messageOperator({ to: 'casey', marker: 'QUESTION', subject: 'Ping' });
    expect(receipt).toEqual({ id: 'm1', thread: 't1', delivered: 1 });
    expect((await team.teamActivity()).revision).toBe('r');
    expect(port.calls).toEqual([
      { name: 'room_roster', args: { room: 'team-room' } },
      { name: 'room_invite_candidates', args: { room: 'team-room', query: 'riley' } },
      { name: 'room_invite_candidates', args: { room: 'team-room' } },
      { name: 'identity_set_activity', args: { state: 'working', label: 'running tests' } },
      { name: 'identity_set_activity', args: { state: 'idle' } },
      { name: 'message_operator', args: { to: 'casey', marker: 'QUESTION', subject: 'Review', body: 'Please review.', needs: 'answer', thread: 't1', submission_id: 's1' } },
      { name: 'message_operator', args: { to: 'casey', marker: 'QUESTION', subject: 'Ping' } },
    ]);
  });

  it('validates labels locally and rejects bad resources', async () => {
    const team = new TeamClient(new FakePort({}));
    await expect(team.setActivity('typing', 'x')).rejects.toThrow(/working/);
    await expect(team.setActivity('working', 'x'.repeat(49))).rejects.toThrow(TeamContractError);
    await expect(team.setActivity('working', 'evil‮flip')).rejects.toThrow(TeamContractError);
    await expect(team.setActivity('working', '   ')).rejects.toThrow(TeamContractError);
    await expect(new TeamClient(new FakePort({}, undefined, 'not json')).teamActivity()).rejects.toThrow(TeamContractError);
    await expect(new TeamClient(new FakePort({}, undefined, '')).teamActivity()).rejects.toThrow(TeamContractError);
    await expect(new TeamClient(new FakePort({ message_operator: { envelope: null } })).messageOperator({ to: 'a', marker: 'Q', subject: 's' }))
      .rejects.toThrow(TeamContractError);
    expect(TEAM_ACTIVITY_URI).toBe('agent-bus://operator/team-activity');
  });
});
