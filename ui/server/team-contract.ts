// Typed client for the team features of the Agent Bus operator contract 1.2.0.
// Every answer is decoded at runtime before it reaches the caller.
import type { OperatorResourceResult, OperatorToolDescriptor } from './operator-client.js';

/** Operator contract version that introduced these features (see `agent-bus --version --json`). */
export const OPERATOR_CONTRACT_VERSION = '1.2.0';
export const OPERATOR_FEATURES = Object.freeze([
  'participant-ownership',
  'activity',
  'operator-contact',
  'typed-mentions',
  'invite-candidates',
  'room-updates',
  'room-receipts',
] as const);
export type OperatorFeature = (typeof OPERATOR_FEATURES)[number];
export const TEAM_ACTIVITY_URI = 'agent-bus://operator/team-activity';
export const MAX_ACTIVITY_LABEL = 48;

export const TEAM_TOOLS = Object.freeze({
  roster: 'room_roster',
  inviteCandidates: 'room_invite_candidates',
  setActivity: 'identity_set_activity',
  messageOperator: 'message_operator',
} as const);
export type TeamFeature = keyof typeof TEAM_TOOLS;
export type TeamToolName = (typeof TEAM_TOOLS)[TeamFeature];

export type ActivityState = 'active' | 'typing' | 'working' | 'idle' | 'offline';
export type ReportableActivityState = Exclude<ActivityState, 'offline'>;
export type ActivitySource = 'reported' | 'derived';
export type RosterStatus = 'member' | 'invited';
export type RoomStatus = RosterStatus | 'none';
export type Needs = 'none' | 'ack' | 'answer';

export interface Activity {
  readonly state: ActivityState;
  readonly label: string | null;
  readonly since: string | null;
  readonly source: ActivitySource;
}

interface ParticipantBase {
  readonly address: string;
  readonly name: string;
  readonly status: RosterStatus;
}
export interface OperatorParticipant extends ParticipantBase {
  readonly kind: 'operator';
  readonly activity: Activity;
}
export interface AgentParticipant extends ParticipantBase {
  readonly kind: 'agent';
  /** Owning operator mailbox; null when unknown, unverified or ambiguous. */
  readonly owner: string | null;
  readonly activity: Activity;
}
export interface UnknownParticipant extends ParticipantBase {
  readonly kind: 'unknown';
  readonly owner: null;
  readonly activity: null;
}
export type RosterParticipant = OperatorParticipant | AgentParticipant | UnknownParticipant;

export interface Roster {
  readonly room: string;
  readonly revision: string;
  readonly participants: readonly RosterParticipant[];
}

export interface InviteAgent {
  readonly address: string;
  readonly name: string;
  readonly roomStatus: RoomStatus;
  readonly activity: Activity;
}
export interface InviteCandidate {
  readonly address: string;
  readonly handle: string;
  readonly name: string;
  readonly roomStatus: Exclude<RoomStatus, 'member'>;
  readonly activity: Activity;
  readonly agents: readonly InviteAgent[];
}
export interface InviteCandidates {
  readonly room: string;
  readonly operators: readonly InviteCandidate[];
  readonly truncated: boolean;
}

export interface TeamOperator {
  readonly kind: 'operator';
  readonly address: string;
  readonly name: string;
  readonly activity: Activity;
}
export interface TeamAgent {
  readonly kind: 'agent';
  readonly address: string;
  readonly name: string;
  readonly owner: string | null;
  readonly activity: Activity;
}
export type TeamMember = TeamOperator | TeamAgent;
export interface TeamActivitySnapshot {
  readonly revision: string;
  readonly participants: readonly TeamMember[];
}

export interface ActivityReport {
  readonly address: string;
  readonly activity: Activity;
}

export interface OperatorMessage {
  readonly to: string;
  readonly marker: string;
  readonly subject: string;
  readonly body?: string;
  readonly needs?: Needs;
  readonly thread?: string;
  readonly submissionId?: string;
}

export interface OperatorMessageReceipt {
  readonly id: string;
  readonly thread: string;
  readonly delivered: number;
}

/**
 * Which parts of the team contract this server offers. Absent tools mean an
 * older server. The team activity resource ships with room_roster.
 */
export type TeamCapabilities = Readonly<Record<TeamFeature, boolean>>;

/** The subset of OperatorClient the team client needs. */
export interface TeamPort {
  callTool<T>(name: string, args: Record<string, unknown>): Promise<T>;
  listTools(): Promise<readonly OperatorToolDescriptor[]>;
  readResource(uri: string): Promise<OperatorResourceResult>;
}

export class TeamContractError extends Error {}

type Json = Readonly<Record<string, unknown>>;

function fail(what: string): never {
  throw new TeamContractError(`Invalid Agent Bus ${what}`);
}
function record(value: unknown, what: string): Json {
  if (value === null || typeof value !== 'object' || Array.isArray(value)) fail(what);
  return value as Json;
}
function text(value: unknown, what: string): string {
  if (typeof value !== 'string' || value.length === 0 || value.length > 512 || /[\u0000-\u001f\u007f]/.test(value)) {
    fail(what);
  }
  return value;
}
function nullableText(value: unknown, what: string): string | null {
  return value === null ? null : text(value, what);
}
function list(value: unknown, what: string): readonly unknown[] {
  if (!Array.isArray(value)) fail(what);
  return value;
}
function oneOf<T extends string>(value: unknown, options: readonly T[], what: string): T {
  const found = options.find((option) => option === value);
  if (found === undefined) fail(what);
  return found;
}

const ACTIVITY_STATES = ['active', 'typing', 'working', 'idle', 'offline'] as const;
const SOURCES = ['reported', 'derived'] as const;
const ROSTER_STATUSES = ['member', 'invited'] as const;
const ROOM_STATUSES = ['member', 'invited', 'none'] as const;

export function decodeActivity(value: unknown): Activity {
  const row = record(value, 'activity');
  return Object.freeze({
    state: oneOf(row['state'], ACTIVITY_STATES, 'activity state'),
    label: nullableText(row['label'] ?? null, 'activity label'),
    since: nullableText(row['since'] ?? null, 'activity time'),
    source: oneOf(row['source'], SOURCES, 'activity source'),
  });
}

export function decodeRosterParticipant(value: unknown): RosterParticipant {
  const row = record(value, 'roster participant');
  const base = {
    address: text(row['address'], 'participant address'),
    name: text(row['name'], 'participant name'),
    status: oneOf(row['status'], ROSTER_STATUSES, 'participant status'),
  };
  switch (row['kind']) {
    case 'operator':
      return Object.freeze({ ...base, kind: 'operator', activity: decodeActivity(row['activity']) });
    case 'agent':
      if (!('owner' in row)) fail('agent owner');
      return Object.freeze({ ...base, kind: 'agent', owner: nullableText(row['owner'], 'agent owner'), activity: decodeActivity(row['activity']) });
    case 'unknown':
      return Object.freeze({ ...base, kind: 'unknown', owner: null, activity: null });
    default:
      return fail('participant kind');
  }
}

export function decodeRoster(value: unknown): Roster {
  const row = record(value, 'roster');
  const participants = list(row['participants'], 'roster').map(decodeRosterParticipant);
  if (new Set(participants.map((p) => p.address)).size !== participants.length) fail('roster');
  return Object.freeze({
    room: text(row['room'], 'room'),
    revision: text(row['revision'], 'revision'),
    participants: Object.freeze(participants),
  });
}

function decodeInviteAgent(value: unknown): InviteAgent {
  const row = record(value, 'invite agent');
  return Object.freeze({
    address: text(row['address'], 'agent address'),
    name: text(row['name'], 'agent name'),
    roomStatus: oneOf(row['room_status'], ROOM_STATUSES, 'agent room status'),
    activity: decodeActivity(row['activity']),
  });
}

export function decodeInviteCandidates(value: unknown): InviteCandidates {
  const row = record(value, 'invite candidates');
  const operators = list(row['operators'], 'invite candidates').map((item): InviteCandidate => {
    const op = record(item, 'invite candidate');
    return Object.freeze({
      address: text(op['address'], 'operator address'),
      handle: text(op['handle'], 'operator handle'),
      name: text(op['name'], 'operator name'),
      roomStatus: oneOf(op['room_status'], ['invited', 'none'] as const, 'operator room status'),
      activity: decodeActivity(op['activity']),
      agents: Object.freeze(list(op['agents'], 'operator agents').map(decodeInviteAgent)),
    });
  });
  if (typeof row['truncated'] !== 'boolean') fail('invite candidates');
  return Object.freeze({ room: text(row['room'], 'room'), operators: Object.freeze(operators), truncated: row['truncated'] });
}

export function decodeTeamMember(value: unknown): TeamMember {
  const row = record(value, 'team member');
  const address = text(row['address'], 'member address');
  const name = text(row['name'], 'member name');
  const activity = decodeActivity(row['activity']);
  if (row['kind'] === 'operator') return Object.freeze({ kind: 'operator', address, name, activity });
  if (row['kind'] === 'agent') {
    if (!('owner' in row)) fail('agent owner');
    return Object.freeze({ kind: 'agent', address, name, owner: nullableText(row['owner'], 'agent owner'), activity });
  }
  return fail('member kind');
}

export function decodeTeamActivity(value: unknown): TeamActivitySnapshot {
  const row = record(value, 'team activity');
  return Object.freeze({
    revision: text(row['revision'], 'revision'),
    participants: Object.freeze(list(row['participants'], 'team activity').map(decodeTeamMember)),
  });
}

export function decodeActivityReport(value: unknown): ActivityReport {
  const row = record(value, 'activity report');
  return Object.freeze({ address: text(row['address'], 'address'), activity: decodeActivity(row['activity']) });
}

export function decodeOperatorMessageReceipt(value: unknown): OperatorMessageReceipt {
  const row = record(value, 'message receipt');
  const envelope = record(row['envelope'], 'message receipt');
  return Object.freeze({
    id: text(envelope['id'], 'message id'),
    thread: text(envelope['thread'], 'message thread'),
    delivered: list(row['delivered'], 'message receipt').length,
  });
}

/**
 * Degraded roster for servers older than contract 1.4.0: every row is unknown,
 * with no owner and no activity. Clients group these under "Unassigned".
 */
export function degradedRoster(room: string, members: readonly unknown[]): Roster {
  const participants: RosterParticipant[] = [];
  const seen = new Set<string>();
  for (const value of members) {
    const row = record(value, 'room member');
    const address = text(row['address'], 'member address');
    if (row['status'] !== 'member' && row['status'] !== 'invited') continue;
    if (seen.has(address)) continue;
    seen.add(address);
    participants.push(Object.freeze({ kind: 'unknown', address, name: address, status: row['status'], owner: null, activity: null }));
  }
  return Object.freeze({ room: text(room, 'room'), revision: '', participants: Object.freeze(participants) });
}

/** Group roster participants under their verified operator. Unowned agents land in `unassigned`. */
export interface OperatorGroup {
  readonly operator: OperatorParticipant | null;
  readonly owner: string;
  readonly agents: readonly AgentParticipant[];
}
export interface GroupedRoster {
  readonly groups: readonly OperatorGroup[];
  readonly unassigned: readonly (AgentParticipant | UnknownParticipant)[];
}

export function groupRoster(roster: Roster): GroupedRoster {
  const groups = new Map<string, { operator: OperatorParticipant | null; agents: AgentParticipant[] }>();
  const unassigned: (AgentParticipant | UnknownParticipant)[] = [];
  const group = (owner: string) => {
    let entry = groups.get(owner);
    if (!entry) {
      entry = { operator: null, agents: [] };
      groups.set(owner, entry);
    }
    return entry;
  };
  for (const p of roster.participants) {
    if (p.kind === 'operator') group(p.address).operator = p;
    else if (p.kind === 'agent' && p.owner !== null) group(p.owner).agents.push(p);
    else unassigned.push(p);
  }
  return Object.freeze({
    groups: Object.freeze([...groups].map(([owner, g]) => Object.freeze({ owner, operator: g.operator, agents: Object.freeze(g.agents) }))),
    unassigned: Object.freeze(unassigned),
  });
}

function validLabel(label: string): string {
  const clean = label.split(/\s+/).filter(Boolean).join(' ');
  if (!clean || [...clean].length > MAX_ACTIVITY_LABEL || /[\u0000-\u001f\u007f‪-‮⁦-⁩]/.test(clean)) {
    throw new TeamContractError('Activity label must be 1 to 48 printable characters');
  }
  return clean;
}

/** Typed facade over an OperatorClient for the team contract. */
export class TeamClient<TPort extends TeamPort = TeamPort> {
  constructor(private readonly port: TPort) {}

  async capabilities(): Promise<TeamCapabilities> {
    const names = new Set((await this.port.listTools()).map((tool) => tool.name));
    return Object.freeze({
      roster: names.has(TEAM_TOOLS.roster),
      inviteCandidates: names.has(TEAM_TOOLS.inviteCandidates),
      setActivity: names.has(TEAM_TOOLS.setActivity),
      messageOperator: names.has(TEAM_TOOLS.messageOperator),
    });
  }

  async roster(room: string): Promise<Roster> {
    return decodeRoster(await this.port.callTool<unknown>(TEAM_TOOLS.roster, { room }));
  }

  async inviteCandidates(room: string, query?: string): Promise<InviteCandidates> {
    const args: Record<string, unknown> = { room };
    if (query !== undefined && query.trim()) args['query'] = query.trim();
    return decodeInviteCandidates(await this.port.callTool<unknown>(TEAM_TOOLS.inviteCandidates, args));
  }

  async setActivity(state: ReportableActivityState, label?: string): Promise<ActivityReport> {
    const args: Record<string, unknown> = { state };
    if (label !== undefined) {
      if (state !== 'working') throw new TeamContractError('Only the working state takes a label');
      args['label'] = validLabel(label);
    }
    return decodeActivityReport(await this.port.callTool<unknown>(TEAM_TOOLS.setActivity, args));
  }

  async messageOperator(message: OperatorMessage): Promise<OperatorMessageReceipt> {
    const args: Record<string, unknown> = { to: message.to, marker: message.marker, subject: message.subject };
    if (message.body !== undefined) args['body'] = message.body;
    if (message.needs !== undefined) args['needs'] = message.needs;
    if (message.thread !== undefined) args['thread'] = message.thread;
    if (message.submissionId !== undefined) args['submission_id'] = message.submissionId;
    return decodeOperatorMessageReceipt(await this.port.callTool<unknown>(TEAM_TOOLS.messageOperator, args));
  }

  async teamActivity(): Promise<TeamActivitySnapshot> {
    const result = await this.port.readResource(TEAM_ACTIVITY_URI);
    const content = result.contents[0];
    if (!content) throw new TeamContractError('Invalid Agent Bus team activity');
    let parsed: unknown;
    try {
      parsed = JSON.parse(content.text);
    } catch {
      throw new TeamContractError('Invalid Agent Bus team activity');
    }
    return decodeTeamActivity(parsed);
  }
}
