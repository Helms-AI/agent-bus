import type { ProtocolAdoptionRow } from '../../server/types';
export type UiMode = 'readonly' | 'operator';
export type ActorKind = 'operator' | 'agent';
export type SignatureState = 'none' | 'signed' | 'verified';
export type PriorityClass = 'control' | 'actionable' | 'info';
export type EnvelopeNeeds = 'none' | 'answer' | 'ack';
export type RecordState = 'pending' | 'claimed' | 'done' | 'failed' | 'skipped';
export type ExtensionState =
  | 'discovered'
  | 'hydrating'
  | 'verifying'
  | 'starting'
  | 'handshaking'
  | 'ready'
  | 'degraded'
  | 'backoff'
  | 'quarantined'
  | 'draining'
  | 'stopped'
  | 'paused'
  | 'unsupported'
  | 'running'
  | 'failing'
  | 'idle';
export type EnrollAutoState = 'off' | 'env_off' | 'paused' | 'on';
export type DoctorLevel = 'ok' | 'warn' | 'fail';
export type AsyncStatus = 'loading' | 'ready' | 'error';
export type ThemePreference = 'system' | 'dark' | 'light';
/** A status light state. Every light is shown with a word beside it. */
export type LightState = 'idle' | 'ok' | 'warn' | 'fail' | 'busy' | 'live';
/** The tile family an actor is drawn with (the console kit's data-host values). Agent colours identify; they never mean a state. */
export type AvatarHost = 'claude' | 'codex' | 'antigravity' | 'operator' | 'tool';
export type ToastTone = 'info' | 'error';

/** Top-level places. `rooms` is the conversation (mailbox, rooms, direct); the rest are bus views. */
export type NavTab =
  | 'rooms'
  | 'agents'
  | 'records'
  | 'protocol'
  | 'extensions'
  | 'enrollment'
  | 'health';

export type TraceScope =
  | { readonly kind: 'inbox' }
  | { readonly kind: 'requests' }
  | { readonly kind: 'timeouts' }
  | { readonly kind: 'room'; readonly name: string }
  | { readonly kind: 'direct'; readonly peer: string };

export type SelectionTarget =
  | { readonly kind: 'env'; readonly id: string }
  | { readonly kind: 'room'; readonly name: string }
  | { readonly kind: 'peer'; readonly address: string }
  | { readonly kind: 'record'; readonly id: string }
  | { readonly kind: 'extension'; readonly name: string }
  | { readonly kind: 'enroll'; readonly id: string };

export interface AppRoute {
  readonly connectionId?: string;
  readonly tab: NavTab;
  readonly trace: TraceScope;
  readonly selection: SelectionTarget | null;
  readonly params: Readonly<Record<string, string>>;
}

export interface OperatorAttribution {
  readonly handle: string;
  readonly name: string;
  readonly email?: string | undefined;
}

export interface IdentityRecord {
  readonly address: string;
  readonly agentName: string | null;
  readonly mailbox?: string;
  readonly needsName?: boolean;
  readonly alias: string;
  readonly host: string;
  readonly actorKind: ActorKind;
  readonly operator: OperatorAttribution | null;
  readonly repository: string | null;
  readonly active: boolean;
  readonly leaseUntil: string | null;
  readonly presence: string | null;
  readonly viewingRoom: string | null;
  readonly collisionPolicy: string | null;
  readonly sessionFingerprint: string | null;
  readonly metadata: Readonly<Record<string, string>>;
}

export interface RoomMember {
  readonly address: string;
  readonly actorKind: ActorKind;
  readonly status: string;
  readonly at: string | null;
}

export interface RoomViewer {
  readonly address: string;
  readonly alias: string;
  readonly actorKind: ActorKind;
  readonly operator: OperatorAttribution | null;
  readonly presence: string;
  readonly since: string | null;
}

export interface RoomRecord {
  readonly name: string;
  readonly owner: string;
  readonly purpose: string | null;
  readonly isPrivate: boolean;
  readonly state: 'open' | 'archived';
  readonly archivedAt: string | null;
  readonly refs: readonly string[];
  readonly membersKnown: boolean;
  readonly members: readonly RoomMember[];
  readonly viewers: readonly RoomViewer[];
}

export interface EnvelopeProtocolMeta {
  readonly id: string;
  readonly sequence: number;
  readonly revision: string;
}

export interface RoomReader {
  readonly address: string;
  readonly at: string;
}

export interface EnvelopeRecord {
  readonly seenBy?: readonly RoomReader[];
  readonly id: string;
  readonly seq: number;
  readonly ts: string;
  readonly from: string;
  readonly fromAlias: string;
  readonly actorKind: ActorKind;
  readonly operator: OperatorAttribution | null;
  readonly signatureState: SignatureState;
  readonly to: string;
  readonly room: string | null;
  readonly thread: string | null;
  readonly marker: string;
  readonly subject: string;
  readonly body: string;
  readonly needs: EnvelopeNeeds;
  readonly replyTo: string | null;
  readonly mentions?: readonly string[];
  readonly responders?: readonly string[];
  /** Remaining addresses from the sender's request ledger. */
  readonly awaiting?: readonly string[];
  readonly submitted?: boolean;
  /** Only set for an admitted personal inbox delivery. */
  readonly mentioned?: boolean;
  readonly refs: readonly string[];
  readonly ttl: number | null;
  readonly expiresAt: string | null;
  readonly via: readonly string[];
  readonly protocol: EnvelopeProtocolMeta | null;
  readonly fields: Readonly<Record<string, string>>;
  readonly handled: boolean;
  readonly held: boolean;
  readonly timedOut: boolean;
}

export interface BusRecordItem {
  readonly id: string;
  readonly marker: string;
  readonly subject: string | null;
  readonly from: string | null;
  readonly targetIssue: string | null;
  readonly targetFrom: string | null;
  readonly state: RecordState;
  readonly claimedBy: string | null;
  readonly leaseUntil: string | null;
  readonly updatedAt: string | null;
  readonly refs: readonly string[];
  readonly attempts: number;
  readonly lastError: string | null;
}

export interface ProtocolRuleItem {
  readonly marker: string;
  readonly summary: string;
}

export interface ProtocolHead {
  readonly id: string;
  readonly title: string;
  readonly revision: string;
  readonly sequence: number;
  readonly activatedAt: string | null;
  readonly source: string;
  readonly markers: readonly string[];
  readonly rules: readonly ProtocolRuleItem[];
}

export interface ProtocolVersion {
  readonly sequence: number;
  readonly revision: string;
  readonly publishedBy: string | null;
  readonly at: string | null;
  readonly state: 'active' | 'superseded';
}

export type {
  ProtocolAdoptionRow,
  ProtocolAdoptionState,
  ReactionSummary,
  UiDeltaEvent,
  UiStatusSummary,
  UiStreamFrame,
} from '../../server/types';

export interface ExtensionRecord {
  readonly name: string;
  readonly type: string;
  readonly runtime: string | null;
  readonly driver: string | null;
  readonly mode: string;
  readonly state: ExtensionState;
  readonly supervised: boolean;
  readonly installed: boolean;
  readonly enabled: boolean;
  readonly version: string | null;
  readonly releaseTag: string | null;
  readonly repository: string | null;
  readonly supervisorId: string | null;
  readonly rooms: readonly string[];
  readonly markers: readonly string[];
  readonly restartsTotal: number;
  readonly consecutiveFailures: number;
  readonly nextRetryAt: string | null;
  readonly lastError: string | null;
  readonly checkpoint: number;
  readonly lag: number | null;
  readonly dlqCount: number;
}

export interface SupervisorNodeRecord {
  readonly supervisorId: string;
  readonly version: string;
  readonly runtimes: readonly string[];
  readonly activeLeases: readonly string[];
  readonly updatedAt: string | null;
}

export interface ExtensionDlqEntry {
  readonly id: string | null;
  readonly seq: number;
  readonly error: string;
  readonly at: string | null;
  readonly attempts: number;
}

export interface ExtensionMetric {
  readonly name: string;
  readonly value: number;
}

export interface ExtensionDetailPayload {
  readonly metrics?: readonly ExtensionMetric[];
  readonly name: string;
  readonly health: Readonly<Record<string, string>>;
  readonly dlq: readonly ExtensionDlqEntry[];
}

export interface ExtensionLogsPayload {
  readonly name: string;
  readonly supervisorId: string | null;
  readonly fsmState: string | null;
  readonly source: string | null;
  readonly lines: readonly string[];
}

export interface EnrollRequest {
  readonly id: string;
  readonly requester: string;
  readonly host: string | null;
  readonly fingerprint: string;
  readonly adapters: readonly string[];
  readonly requestedAt: string | null;
  readonly expiresAt: string | null;
}

export interface EnrollAutoStatus {
  readonly state: EnrollAutoState;
  readonly ruleCount: number;
}

export interface AdapterState {
  readonly adapter: string;
  readonly paused: boolean;
  readonly pausedViaAll: boolean;
  readonly pausedSince: string | null;
  readonly pausedBy: string | null;
  readonly reason: string | null;
}

export interface DoctorCheck {
  readonly id: string;
  readonly level: DoctorLevel;
  readonly detail: string;
  readonly fix: string | null;
}

export interface DoctorReport {
  readonly ranAt: string | null;
  readonly ok: number;
  readonly warn: number;
  readonly fail: number;
  readonly checks: readonly DoctorCheck[];
}

export interface ConfigExplainRow {
  readonly key: string;
  readonly value: string;
  readonly source: string;
}

export interface FailedExtensionRecord {
  readonly name: string;
  readonly reason: string;
}

export interface ServiceStatus {
  readonly state: string;
  readonly startedAt: string | null;
  readonly uptime: string | null;
  readonly healthy: boolean;
  readonly supervisorId: string | null;
  readonly failedExtensions: readonly FailedExtensionRecord[];
}

export interface UpdateStatus {
  readonly currentVersion: string | null;
  readonly latestVersion: string | null;
  readonly updateAvailable: boolean;
}

export interface NatsBucket {
  readonly name: string;
  readonly kind: string;
}

export interface NatsGrant {
  readonly subject: string;
  readonly publish: boolean;
  readonly subscribe: boolean;
  readonly broad: boolean;
}

export interface NatsTopology {
  readonly stream: string | null;
  readonly buckets: readonly NatsBucket[];
  readonly grants: readonly NatsGrant[];
}

export interface StatusSummary {
  readonly connectionId?: string;
  readonly version: string | null;
  readonly busMode: string;
  readonly routes: readonly string[];
  readonly endpointHost: string | null;
  readonly namespace?: string;
  readonly identity: string | null;
}

export interface UiSnapshot {
  readonly ts: string;
  readonly ready: boolean;
  readonly connected: boolean;
  readonly lastSyncAt: string | null;
  readonly lastError: string | null;
  readonly mode: UiMode;
  readonly actingOperator: OperatorAttribution | null;
  readonly sourceKind: 'mcp' | 'cli';
  readonly wiretapConfigured: boolean;
  readonly archivedRoomsCount: number;
  readonly status: StatusSummary;
  readonly adapters: readonly AdapterState[];
  readonly service: ServiceStatus;
  readonly updates: UpdateStatus;
  readonly identities: readonly IdentityRecord[];
  readonly rooms: readonly RoomRecord[];
  readonly envelopes: readonly EnvelopeRecord[];
  readonly openRequestIds: readonly string[];
  readonly timeoutIds: readonly string[];
  readonly records: readonly BusRecordItem[];
  readonly protocol: {
    readonly head: ProtocolHead | null;
    readonly versions: readonly ProtocolVersion[];
    readonly adoption: readonly ProtocolAdoptionRow[];
  };
  readonly extensions: readonly ExtensionRecord[];
  readonly supervisors: readonly SupervisorNodeRecord[];
  readonly enrollment: {
    readonly autoApprove: EnrollAutoStatus;
    readonly pending: readonly EnrollRequest[];
  };
  readonly doctor: DoctorReport | null;
}

export interface ConnectionState {
  readonly status: 'connecting' | 'connected' | 'reconnecting' | 'disconnected';
  readonly attempt: number;
  readonly reason: string | null;
}
