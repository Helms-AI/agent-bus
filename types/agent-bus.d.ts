/**
 * Zero-dependency public TypeScript declarations for agent-bus.
 *
 * Covers the curated SDK entrypoints:
 *   - `agent-bus`
 *   - `agent-bus/adapters`
 *   - `agent-bus/extensions`
 *   - `agent-bus/protocol`
 *   - `agent-bus/testing`
 */

declare module 'agent-bus' {
  import type { Adapter, AdapterReceipt } from 'agent-bus/adapters';
  import type { BackboneExtension, ExtensionHost } from 'agent-bus/extensions';
  import type { ProtocolBundle, ProtocolHead, ProtocolSource, ProtocolStore } from 'agent-bus/protocol';

  // ---------- Envelopes ----------

  export type EnvelopeNeeds = 'ack' | 'answer' | 'none';

  export interface ProtocolRef {
    readonly id: string;
    readonly sequence: number;
    readonly revision: string;
    readonly digest: string;
  }

  export interface SessionAuth {
    readonly id: string;
    readonly sig: string;
  }

  export interface Envelope {
    readonly id: string;
    readonly room: string | null;
    readonly thread: string;
    readonly from: string;
    readonly to: string;
    readonly marker: string;
    readonly subject: string;
    readonly body: string;
    readonly refs: readonly string[];
    readonly reply_to: string | null;
    readonly needs: EnvelopeNeeds;
    readonly ts: string;
    readonly ttl: number | null;
    readonly via: readonly string[];
    readonly v?: string;
    readonly protocol?: ProtocolRef;
    readonly protocol_fields?: Readonly<Record<string, string | number | boolean>>;
    readonly session_auth?: SessionAuth;
  }

  export interface EnvelopeInput {
    id?: string;
    room?: string | null;
    thread?: string;
    from: string;
    to: string;
    marker: string;
    subject: string;
    body?: string;
    refs?: readonly string[];
    reply_to?: string | null;
    needs?: EnvelopeNeeds;
    ts?: string;
    ttl?: number | null;
    via?: readonly string[];
    v?: string | null;
    protocol?: ProtocolRef;
    protocol_fields?: Record<string, string | number | boolean>;
    session_auth?: SessionAuth;
  }

  export const FIELDS: readonly string[];
  export const OPTIONAL_FIELDS: readonly string[];
  export const NEEDS: readonly EnvelopeNeeds[];
  export const LIMITS: Readonly<{ subject: number; refs: number; via: number }>;

  export function createEnvelope(
    fields: EnvelopeInput,
    opts?: { markers?: readonly string[]; now?: () => Date; newId?: () => string },
  ): Envelope;
  export function problems(env: unknown, opts?: { markers?: readonly string[] }): string[];
  export function validate(env: EnvelopeInput | Envelope, opts?: { markers?: readonly string[] }): Envelope;
  export function isValid(env: unknown, opts?: { markers?: readonly string[] }): boolean;
  export function withChanges(
    env: Envelope,
    changes: Partial<EnvelopeInput>,
    opts?: { markers?: readonly string[]; now?: () => Date; newId?: () => string },
  ): Envelope;
  export function defaultThread(subject: string, opts?: { keyPattern?: string }): string;
  export function bodyBytes(env: Pick<Envelope, 'body'>): number;
  export function validateRefs(refs?: readonly string[], opts?: { code?: string; label?: string }): string[];
  export function toText(env: Envelope, opts?: { meta?: boolean | 'id' }): string;
  export function parseText(
    text: string,
    opts?: { markers?: readonly string[]; defaults?: Partial<EnvelopeInput>; now?: () => Date },
  ): Envelope;

  // ---------- Error Taxonomy ----------

  export type ErrorCategory =
    | 'usage'
    | 'config'
    | 'auth'
    | 'policy'
    | 'not_found'
    | 'conflict'
    | 'transient'
    | 'protocol'
    | 'envelope'
    | 'extension'
    | 'internal';

  export interface ErrorCodeInfo {
    readonly code: string;
    readonly category: ErrorCategory;
    readonly retryable: boolean;
    readonly cliExit: number;
    readonly mcpCode: number;
  }

  export const ERROR_CATEGORIES: readonly ErrorCategory[];
  export const ERROR_CODES: Readonly<Record<string, ErrorCodeInfo>>;

  export class BusError extends Error {
    readonly name: 'BusError';
    readonly code: string;
    readonly details?: unknown;
    readonly category: ErrorCategory;
    readonly retryable: boolean;
    readonly cliExit: number;
    readonly mcpCode: number;
    constructor(code: string, message: string, details?: unknown);
  }

  export function classifyError(err: unknown): ErrorCodeInfo;
  export function isRetryableError(err: unknown): boolean;

  // ---------- Events ----------

  export type BusEventTier = 'backbone' | 'runtime';

  export interface BusEvent<TData = Record<string, unknown>> {
    readonly schema: 1;
    readonly id: string;
    readonly type: string;
    readonly tier: BusEventTier;
    readonly ts: string;
    readonly source: string;
    readonly actor: string | null;
    readonly seq: number | null;
    readonly data: Readonly<TData>;
  }

  export type BusEventListener<TData = Record<string, unknown>> = (
    event: BusEvent<TData>,
  ) => void | Promise<void>;

  export class BusEventBus {
    constructor(opts?: { scrubber?: SecretScrubber; onError?: (err: unknown, event: BusEvent) => void });
    on<TData = Record<string, unknown>>(pattern: string, listener: BusEventListener<TData>): () => void;
    once<TData = Record<string, unknown>>(pattern: string, listener: BusEventListener<TData>): () => void;
    off(pattern: string, listener: BusEventListener): void;
    emit<TData = Record<string, unknown>>(event: Omit<BusEvent<TData>, 'schema' | 'id' | 'ts'> & Partial<Pick<BusEvent<TData>, 'id' | 'ts'>>): BusEvent<TData>;
    listenerCount(pattern?: string): number;
    clear(): void;
  }

  // ---------- Fixed Type Registry ----------

  export type TypeFactory<TInstance, TArgs extends unknown[] = unknown[]> = (...args: TArgs) => TInstance;

  export interface TypeRegistryOptions<TInstance> {
    kind: string;
    errorCode?: string;
    validate?: (instance: TInstance, name: string) => TInstance;
  }

  export class TypeRegistry<TInstance, TArgs extends unknown[] = unknown[]> {
    constructor(entries: Record<string, TypeFactory<TInstance, TArgs>>, opts: TypeRegistryOptions<TInstance>);
    has(type: string): boolean;
    names(): readonly string[];
    get(type: string): TypeFactory<TInstance, TArgs> | undefined;
    create(type: string, ...args: TArgs): TInstance;
    extend(overrides: Record<string, TypeFactory<TInstance, TArgs>>): TypeRegistry<TInstance, TArgs>;
  }

  export function createTypeRegistry<TInstance, TArgs extends unknown[] = unknown[]>(
    entries: Record<string, TypeFactory<TInstance, TArgs>>,
    opts: TypeRegistryOptions<TInstance>,
  ): TypeRegistry<TInstance, TArgs>;

  // ---------- Composable Interceptor Pipeline ----------

  export type InterceptorSlot =
    | 'before_validate'
    | 'after_validate'
    | 'before_deliver'
    | 'after_deliver'
    | 'before_accept'
    | 'after_accept';

  export interface InterceptorContext {
    readonly phase: 'outbound' | 'inbound';
    envelope: Envelope;
    meta: Record<string, unknown>;
    result?: unknown;
  }

  export type InterceptorFn<TCtx extends InterceptorContext = InterceptorContext> = (
    ctx: TCtx,
    next: () => Promise<unknown>,
  ) => Promise<unknown>;

  export class InterceptorPipeline<TCtx extends InterceptorContext = InterceptorContext> {
    constructor(opts?: { slots?: readonly string[]; lockedSlots?: readonly string[] });
    use(slot: string, fn: InterceptorFn<TCtx>): this;
    run(ctx: TCtx, terminal: (ctx: TCtx) => Promise<unknown>): Promise<unknown>;
    size(slot?: string): number;
  }

  // ---------- StateStore & RecordSink SPIs ----------

  export type MaybePromise<T> = T | Promise<T>;

  export interface Room {
    id?: string;
    name: string;
    purpose?: string;
    subject?: string | null;
    private?: boolean;
    owner?: string;
    state: 'open' | 'archived';
    created_at?: string;
    archived_at?: string | null;
    address?: string;
    refs?: string[];
    adapters?: Record<string, unknown>;
  }

  export interface OutboxRecord {
    key: string;
    signature: string;
    input: Record<string, unknown>;
    envelope: Envelope;
    routes: string[];
    destinations: Record<string, unknown>;
  }

  export interface OutboxHandle {
    get(id: string): MaybePromise<OutboxRecord | null>;
    list(): MaybePromise<OutboxRecord[]>;
    submit<T>(
      key: string,
      input: Record<string, unknown>,
      envelope: Envelope,
      routes: readonly string[],
      send: (record: OutboxRecord, persist: () => MaybePromise<void>) => Promise<T>,
    ): Promise<T>;
  }

  export interface StateCompactionOptions {
    cutoff: number;
    replayCutoff?: number;
    retainedIds?: ReadonlySet<string>;
    apply?: boolean;
  }

  export interface StateStore {
    floor(agent: string, adapter: string): MaybePromise<string | undefined>;
    setFloor(agent: string, adapter: string, cursor: string): MaybePromise<void>;
    advanceFloor(agent: string, adapter: string, expected: string | undefined, cursor: string | undefined): MaybePromise<void>;
    rejection(agent: string, adapter: string, cursor: string, reason?: string): MaybePromise<string | undefined>;
    isHandled(agent: string, id: string): MaybePromise<boolean>;
    markHandled(agent: string, id: string, how?: string): MaybePromise<boolean>;
    handledHow(agent: string, id: string): MaybePromise<string | null>;
    isAnnounced(agent: string, id: string): MaybePromise<boolean>;
    markAnnounced(agent: string, id: string): MaybePromise<boolean>;
    claimAnnouncements(
      agent: string,
      candidates: readonly { digest: string; group: readonly InboundMessage[] }[],
      limit: number,
    ): MaybePromise<Array<{ digest: string; fresh: InboundMessage[] }>>;
    isReceipted(agent: string, id: string): MaybePromise<boolean>;
    markReceipted(agent: string, id: string): MaybePromise<boolean>;
    isTimedOut(agent: string, id: string): MaybePromise<boolean>;
    markTimedOut(agent: string, id: string): MaybePromise<boolean>;
    notificationLock<T>(agent: string, kind: string, id: string, fn: () => MaybePromise<T>): Promise<T>;
    once(key: string): MaybePromise<boolean>;
    isPaused(adapter: string): MaybePromise<boolean>;
    setPaused(adapter: string, on: boolean): MaybePromise<void>;
    pausedList(): MaybePromise<string[]>;
    getRoom(name: string): MaybePromise<Room | null>;
    putRoom(room: Room): MaybePromise<void>;
    mergeRoom(room: Room): MaybePromise<{ room: Room; created: boolean }>;
    listRooms(opts?: { state?: 'open' | 'archived' }): MaybePromise<Room[]>;
    touchRoom(name: string, iso?: string): MaybePromise<void>;
    lastActivity(name: string): MaybePromise<string | null>;
    outbox(agent: string): OutboxHandle;
    queueAck(agent: string, id: string, input: Record<string, unknown>): MaybePromise<unknown>;
    pendingAcks(agent: string): MaybePromise<Record<string, unknown>[]>;
    removeAck(agent: string, id: string): MaybePromise<void>;
    hasEnrollPending(agent: string): MaybePromise<boolean>;
    compact?(opts: StateCompactionOptions): MaybePromise<Record<string, unknown>>;
    health?(): MaybePromise<{ ok: boolean; detail?: string }>;
    close?(): MaybePromise<void>;
  }

  export const STATE_STORE_METHODS: readonly string[];
  export const STATE_STORE_OPTIONAL_METHODS: readonly string[];
  export function checkStateStore<T extends StateStore>(store: T, opts?: { requireSubclass?: boolean }): T;

  export type RecordState = 'pending' | 'claimed' | 'done' | 'failed';

  export interface RecordTarget {
    issue: string;
    from: string;
  }

  export interface RecordEntry {
    v: number;
    id: string;
    status: RecordState;
    created_at: string;
    attempts: number;
    target: RecordTarget | null;
    marker: string;
    from: string;
    thread: string;
    subject: string;
    text: string;
    envelope: Envelope;
    history: Array<Record<string, unknown>>;
    claimed_by?: string;
    claimed_at?: string;
    lease_until?: string;
    lease?: string;
  }

  export interface ClaimedRecordSummary {
    id: string;
    issue: string | null;
    marker: string;
    body: string;
    attempts: number;
    lease?: string;
    lease_until?: string;
  }

  export interface RecordWriteResult {
    queued: boolean;
    duplicate: boolean;
    state: RecordState;
    id: string;
    target?: RecordTarget | null;
  }

  export interface RecordSink {
    target(env: Envelope): RecordTarget | null;
    write(env: Envelope): MaybePromise<RecordWriteResult>;
    list(state?: RecordState): MaybePromise<RecordEntry[]>;
    get(id: string): MaybePromise<{ state: RecordState; record: RecordEntry } | null>;
    claim(opts?: { limit?: number }): MaybePromise<RecordEntry[]>;
    next(): MaybePromise<ClaimedRecordSummary | null>;
    done(id: string, opts?: { ref?: string | null; lease?: string }): MaybePromise<RecordEntry>;
    skip(id: string, reason?: string, lease?: string): MaybePromise<RecordEntry>;
    fail(id: string, reason?: string, lease?: string): MaybePromise<RecordEntry>;
    unresolvedIds?(): MaybePromise<Set<string>>;
    health?(): MaybePromise<{ ok: boolean; detail?: string }>;
    close?(): MaybePromise<void>;
  }

  export abstract class RecordSinkBase implements RecordSink {
    target(env: Envelope): RecordTarget | null;
    write(env: Envelope): Promise<RecordWriteResult>;
    list(state?: RecordState): Promise<RecordEntry[]>;
    get(id: string): Promise<{ state: RecordState; record: RecordEntry } | null>;
    claim(opts?: { limit?: number }): Promise<RecordEntry[]>;
    next(): Promise<ClaimedRecordSummary | null>;
    done(id: string, opts?: { ref?: string | null; lease?: string }): Promise<RecordEntry>;
    skip(id: string, reason?: string, lease?: string): Promise<RecordEntry>;
    fail(id: string, reason?: string, lease?: string): Promise<RecordEntry>;
    health(): Promise<{ ok: boolean; detail?: string }>;
    close(): Promise<void>;
  }

  export const RECORD_SINK_METHODS: readonly string[];
  export const RECORD_SINK_OPTIONAL_METHODS: readonly string[];
  export function checkRecordSink<T extends RecordSink>(sink: T, opts?: { requireSubclass?: boolean }): T;

  // ---------- Identity Collision Policies ----------

  export type IdentityCollisionPolicyName = 'separate' | 'shared' | 'ask' | 'name';

  export interface CollisionCandidateInput {
    principal?: string | null;
    sessionId: string;
    existing?: Record<string, unknown> | null;
    active?: readonly Record<string, unknown>[] | Record<string, Record<string, unknown>>;
    explicitName?: string;
    explicitJoin?: string;
    alias?: string;
    address?: string;
    sameGroup?: (peer: Record<string, unknown>) => boolean;
    group?: string;
    device?: string;
    isValidPeerMailbox?: (peer: Record<string, unknown>) => boolean;
    standalone?: boolean;
  }

  export interface CollisionCandidateResult {
    policy: IdentityCollisionPolicyName;
    address: string;
    alias: string;
    mailbox: string;
    needs_name: boolean;
    legacy: boolean;
  }

  export interface ValidMailboxContext {
    sameGroup?: boolean;
    address?: string;
    anchorPolicy?: IdentityCollisionPolicyName;
    addressCollides?: boolean;
  }

  export interface LookupMatchesOptions {
    allowPrincipal?: boolean;
    time?: number;
    isPrincipal?: (name: string) => boolean;
    isRole?: (name: string) => boolean;
  }

  export abstract class IdentityCollisionPolicy {
    abstract readonly name: IdentityCollisionPolicyName;
    requiresAckClaims(): boolean;
    allowsNamedJoin(): boolean;
    allowsTakeover(): boolean;
    abstract resolveCandidate(input: CollisionCandidateInput): CollisionCandidateResult;
    abstract validMailbox(principal: string | null, mailbox: string, ctx?: ValidMailboxContext): boolean;
    lookupMatches<T extends Record<string, unknown>>(
      query: string,
      entries: readonly T[] | Record<string, T>,
      opts?: LookupMatchesOptions,
    ): T[];
  }

  export class SeparateCollisionPolicy extends IdentityCollisionPolicy {
    readonly name: 'separate';
    resolveCandidate(input: CollisionCandidateInput): CollisionCandidateResult;
    validMailbox(principal: string | null, mailbox: string, ctx?: ValidMailboxContext): boolean;
  }

  export class SharedCollisionPolicy extends IdentityCollisionPolicy {
    readonly name: 'shared';
    resolveCandidate(input: CollisionCandidateInput): CollisionCandidateResult;
    validMailbox(principal: string | null, mailbox: string, ctx?: ValidMailboxContext): boolean;
  }

  export class AskCollisionPolicy extends IdentityCollisionPolicy {
    readonly name: 'ask';
    resolveCandidate(input: CollisionCandidateInput): CollisionCandidateResult;
    validMailbox(principal: string | null, mailbox: string, ctx?: ValidMailboxContext): boolean;
  }

  export class NameCollisionPolicy extends IdentityCollisionPolicy {
    readonly name: 'name';
    resolveCandidate(input: CollisionCandidateInput): CollisionCandidateResult;
    validMailbox(principal: string | null, mailbox: string, ctx?: ValidMailboxContext): boolean;
  }

  export const COLLISION_POLICIES: Readonly<Record<IdentityCollisionPolicyName, IdentityCollisionPolicy>>;
  export const COLLISION_POLICY_NAMES: readonly IdentityCollisionPolicyName[];
  export function getCollisionPolicy(name?: string): IdentityCollisionPolicy;

  // ---------- Additive SecretScrubber ----------

  export type SecretRule = readonly [name: string, pattern: RegExp];

  export interface SecretFieldHit {
    field: string;
    rule: string;
  }

  export interface SecretScrubberOptions {
    extraRules?: readonly SecretRule[];
    extraFields?: readonly string[];
    customRedactor?: ((text: string) => string) | null;
  }

  export class SecretScrubber {
    constructor(opts?: SecretScrubberOptions);
    readonly ruleCount: number;
    readonly extraRuleNames: readonly string[];
    readonly extraFields: readonly string[];
    scan(text: string): string[];
    scanFields(fields: Record<string, string | readonly string[] | undefined>): SecretFieldHit[];
    scrubText(text: unknown, extra?: readonly string[]): string;
    redactDeep<T>(value: T): T;
  }

  export function createScrubber(opts?: SecretScrubberOptions): SecretScrubber;

  // ---------- Router & High-Level Bus Facade ----------

  export interface InboundMessage {
    adapter: string;
    cursor: string;
    envelope: Envelope;
    sender_kind?: 'agent' | 'person';
    admitted_at?: number;
  }

  export interface SendOptions {
    to: string;
    marker: string;
    subject: string;
    body?: string;
    thread?: string;
    room?: string | null;
    refs?: readonly string[];
    reply_to?: string | null;
    needs?: EnvelopeNeeds;
    ttl?: number | null;
    record?: boolean;
    submission_id?: string;
    protocol_fields?: Record<string, string | number | boolean>;
  }

  export interface SendResult {
    envelope: Envelope;
    delivered: AdapterReceipt[];
    failed: Array<{ adapter: string; code: string; message: string }>;
    skipped?: Array<{ adapter: string; reason: string }>;
    record?: RecordWriteResult;
  }

  export interface ReceiveOptions {
    thread?: string;
    room?: string;
    markers?: readonly string[];
    needs?: EnvelopeNeeds;
    unhandled?: boolean;
    dryRun?: boolean;
  }

  export interface ReceiveResult {
    messages: InboundMessage[];
    rejected?: Array<{ adapter: string; cursor: string; reason: string }>;
    held?: InboundMessage[];
  }

  export interface CreateRoomOptions {
    name?: string;
    subject?: string;
    purpose?: string;
    private?: boolean;
    refs?: readonly string[];
  }

  export interface UpdateRoomOptions {
    name: string;
    purpose?: string;
    subject?: string | null;
    refs?: readonly string[];
  }

  export interface RoomMember {
    address: string;
    status: 'member' | 'invited' | 'left';
  }

  export interface RouterOptions {
    config: Record<string, unknown>;
    adapters: Map<string, Adapter>;
    self: string | null;
    identity?: Record<string, unknown> | null;
    state: StateStore;
    sink: RecordSink;
    now?: () => Date;
    version?: string | null;
  }

  export class Router {
    config: Record<string, unknown>;
    version: string | null;
    adapters: Map<string, Adapter>;
    self: string | null;
    identity: Record<string, unknown> | null;
    state: StateStore;
    sink: RecordSink;
    now: () => Date;
    protocol: Record<string, unknown> | undefined;

    constructor(opts: RouterOptions);
    readonly agents: Record<string, unknown>;
    readonly roles: Record<string, unknown>;
    readonly closed: boolean;
    readonly markers: readonly string[];

    principalOf(endpoint: string): string | null;
    holders(role: string): string[];
    holdsRole(agent: string, role: string): boolean;
    isApprover(id?: string | null): boolean;
    resolveAgents(to: string): string[];
    addressFor(agent: string, adapter: Adapter): string | null;
    agentForAddress(address: string, adapter: Adapter): string | null;
    agentForIdentity(identity: string, adapter: Adapter): string | null;
    routeState(): Promise<{ routes: string[]; source: string; missing: string[]; unmet: boolean }>;
    activeRoutes(): Promise<string[]>;

    send(opts: SendOptions): Promise<SendResult>;
    retrySubmission(key: string): Promise<SendResult>;
    receive(opts?: ReceiveOptions): Promise<ReceiveResult>;
    markHandled(messages: readonly InboundMessage[] | readonly Envelope[]): Promise<void>;

    isUrgent(env: Envelope): boolean;
    isHeld(env: Envelope, agent?: string | null): boolean;
    nextAnnouncements(opts?: ReceiveOptions & { limit?: number }): Promise<Record<string, unknown>>;
    sendReceipts(messages: readonly InboundMessage[], opts?: Record<string, unknown>): Promise<unknown>;
    timeouts(opts?: Record<string, unknown>): Promise<unknown>;

    createRoom(opts: CreateRoomOptions): Promise<{ room: Room; created: boolean }>;
    showRoom(name: string): Promise<Room>;
    updateRoom(opts: UpdateRoomOptions): Promise<Room>;
    invite(name: string, agents: readonly string[]): Promise<Array<{ address: string; status: string }>>;
    syncRooms(name?: string): Promise<Room[]>;
    join(name: string): Promise<Room>;
    leave(name: string): Promise<Room>;
    archive(name: string): Promise<Room>;
    archiveSubject(subject: string): Promise<Room[]>;
    members(name: string): Promise<RoomMember[]>;
    listRooms(opts?: { state?: 'open' | 'archived' }): Promise<Room[]>;
  }

  export interface WatchInboxOptions {
    thread?: string;
    room?: string;
    markers?: readonly string[];
    needs?: EnvelopeNeeds;
    deadline?: number;
    limit?: number;
    once?: boolean;
    claim?: boolean;
    dryRun?: boolean;
    reconcileMs?: number;
    signal?: AbortSignal;
    onReady?: () => void | Promise<void>;
    onRead?: (batch: Record<string, unknown>) => void | Promise<void>;
    onBatch?: (messages: InboundMessage[]) => void | Promise<void>;
    onError?: (message: string) => void;
    onProtocol?: (head: ProtocolHead) => void | Promise<void>;
  }

  export function watchInbox(router: Router, opts: WatchInboxOptions): Promise<void>;

  export interface CreateBusOptions {
    config?: Record<string, unknown>;
    configPath?: string;
    agent?: string;
    env?: Record<string, string | undefined>;
    cwd?: string;
    now?: () => Date;
    adapters?: Map<string, Adapter> | Record<string, Adapter>;
    extensions?: readonly BackboneExtension[] | Map<string, BackboneExtension>;
    withExtensions?: boolean;
    state?: StateStore;
    sink?: RecordSink;
    protocolStore?: ProtocolStore;
    protocolSource?: ProtocolSource;
    scrubber?: SecretScrubber;
    events?: BusEventBus;
    readOnly?: boolean;
  }

  export interface Bus {
    readonly config: Record<string, unknown>;
    readonly router: Router;
    readonly state: StateStore;
    readonly sink: RecordSink;
    readonly adapters: Map<string, Adapter>;
    readonly events: BusEventBus;
    readonly scrubber: SecretScrubber;
    readonly extensionHost: ExtensionHost | null;
    readonly identity: Record<string, unknown> | null;
    readonly outboundInterceptors: InterceptorPipeline;
    readonly inboundInterceptors: InterceptorPipeline;
    useOutbound(slot: InterceptorSlot, fn: InterceptorFn): Bus;
    useInbound(slot: InterceptorSlot, fn: InterceptorFn): Bus;
    send(opts: SendOptions): Promise<SendResult>;
    receive(opts?: ReceiveOptions): Promise<ReceiveResult>;
    watch(opts: WatchInboxOptions): Promise<void>;
    close(): Promise<void>;
  }

  export function createBus(opts?: CreateBusOptions): Promise<Bus>;
}

declare module 'agent-bus/adapters' {
  import type { Envelope, Room, RoomMember } from 'agent-bus';
  import type { ProtocolBundle } from 'agent-bus/protocol';

  export interface AdapterCapabilities {
    rooms: boolean;
    private_rooms: boolean;
    invite: boolean;
    archive: boolean;
    threads: boolean;
    edit: boolean;
    push: boolean;
    max_size: number;
    rate_limit: number | null;
    retention: number | null;
    formatting: 'plain' | 'markdown' | null;
    shared_identity: boolean;
    agent_id_addresses: boolean;
    protocol_fence?: boolean;
    private_room_visibility?: boolean;
    network?: boolean;
    local_compaction?: boolean;
  }

  export interface AdapterReceipt {
    adapter: string;
    id: string;
    ref: string | null;
    duplicate: boolean;
    delivered: boolean;
  }

  export interface AdapterInbound {
    envelope: Envelope;
    raw: unknown;
    cursor: string;
  }

  export interface AdapterHistoryFilter {
    address?: string;
    box?: 'inbox' | 'outbox';
    thread?: string;
    room?: string;
    since?: string;
  }

  export interface AdapterSendOptions {
    recipients?: readonly string[];
    system?: boolean;
    location?: Record<string, unknown>;
  }

  export interface AdapterSubscription {
    close(): void | Promise<void>;
  }

  export interface AdapterHealth {
    ok: boolean;
    ms?: number;
    code?: string;
    detail?: string;
  }

  export type CredentialKind = 'token' | 'key' | 'secret' | 'cert';
  export type CredentialScope = 'shared' | 'per-agent';

  export interface CredentialSpec {
    name: string;
    kind: CredentialKind;
    env: string;
    required: boolean;
    scope: CredentialScope;
    description: string;
  }

  export interface EnrollIssueResult {
    credentials: Record<string, string>;
    config: Record<string, unknown>;
  }

  export interface EnrollCallbackResult {
    config: Record<string, unknown>;
    steps: string[];
  }

  export interface RevokeResult {
    rotate: string[];
    notes: string[];
  }

  export abstract class Adapter {
    agent: string | undefined;
    pollMs: number;
    name?: string;
    constructor(opts?: { agent?: string; pollMs?: number });
    abstract capabilities(): AdapterCapabilities;
    abstract send(envelope: Envelope, opts?: AdapterSendOptions): Promise<AdapterReceipt>;
    abstract history(filter: AdapterHistoryFilter, since?: string): Promise<AdapterInbound[]>;
    abstract identity(raw: unknown): string;
    abstract createRoom(opts: {
      name: string;
      purpose?: string;
      subject?: string | null;
      private?: boolean;
      refs?: readonly string[];
    }): Promise<{ room: Room; created: boolean }>;
    abstract invite(
      roomName: string,
      addresses: readonly string[],
    ): Promise<Array<{ address: string; status: 'invited' | 'already_invited' | 'already_member' | 'invalid_address' }>>;
    abstract join(roomName: string): Promise<Room>;
    abstract leave(roomName: string): Promise<Room>;
    abstract archive(roomName: string): Promise<Room>;
    abstract members(roomName: string): Promise<RoomMember[]>;
    abstract listRooms(opts?: { state?: 'open' | 'archived' }): Promise<Room[]>;

    senderKind(raw?: unknown): 'agent' | 'person';
    subscribe(
      filter: AdapterHistoryFilter,
      onInbound: (item: AdapterInbound) => void | Promise<void>,
    ): Promise<AdapterSubscription>;

    updateRoom?(opts: { name: string; purpose?: string; subject?: string | null; refs?: readonly string[] }): Promise<Room>;
    nativePerson?(raw: unknown): boolean;
    verifiedLegacy?(raw: unknown): boolean;
    admittedAt?(raw: unknown): number;
    visibleRoom?(roomName: string): Promise<boolean>;
    deliveryLocation?(envelope: Envelope, opts?: AdapterSendOptions): Promise<Record<string, unknown>>;
    reconcileDelivery?(envelope: Envelope, opts?: AdapterSendOptions): Promise<AdapterReceipt | null>;
    setProtocol?(bundle: ProtocolBundle | Record<string, unknown>): void;
    health?(): Promise<AdapterHealth>;
    close?(): Promise<void>;
    reopen?(): Adapter;

    credentialSpec?(): CredentialSpec[] | Promise<CredentialSpec[]>;
    issue?(target: { agent: string; role?: string }, source: { get(name: string): string | undefined }): Promise<EnrollIssueResult> | EnrollIssueResult;
    mint?(target: { agent: string; role?: string }, source: { get(name: string): string | undefined }): Promise<{ credentials: Record<string, string> }> | { credentials: Record<string, string> };
    onEnroll?(input: { agent: string; role?: string; config: Record<string, unknown>; credentials: string[] }): Promise<EnrollCallbackResult> | EnrollCallbackResult;
    onRevoke?(input: { agent: string; credentials: string[] }): Promise<RevokeResult> | RevokeResult;
  }

  export const ENROLL_METHODS: readonly string[];
  export const CREDENTIAL_KINDS: readonly CredentialKind[];
  export const CREDENTIAL_SCOPES: readonly CredentialScope[];
  export const CAPABILITY_KEYS: readonly string[];
  export const ADAPTER_TYPES: Readonly<Record<string, (name: string, cfg: Record<string, unknown>, ctx: Record<string, unknown>) => Adapter>>;

  export function createAdapter(name: string, cfg: Record<string, unknown>, ctx: Record<string, unknown>): Adapter;
  export function checkCapabilities(caps: AdapterCapabilities): AdapterCapabilities;
  export function checkCredentialSpec(spec: CredentialSpec[], who?: string): CredentialSpec[];
  export function checkEnrollContract<T extends Adapter>(adapter: T): T;
}

declare module 'agent-bus/extensions' {
  import type { Adapter } from 'agent-bus/adapters';
  import type { Envelope, Room } from 'agent-bus';

  export type ExtensionMode = 'replicate' | 'bridge' | 'tap';

  export interface ExtensionCapabilities {
    replicate: boolean;
    ingest: boolean;
    rooms: boolean;
    tap: boolean;
    ui_enhance: boolean;
  }

  export interface ExtensionEvent {
    seq: number;
    cursor: string;
    kind: 'post' | 'create' | 'update' | 'members' | 'archive' | 'protocol' | 'binding' | string;
    source: string;
    ts: string;
    envelope?: Envelope;
    targets?: string[];
    room?: Room;
    name?: string;
    changes?: unknown;
    at?: string;
    previous?: unknown;
    ref?: unknown;
    endpoint?: string;
    principal?: string;
    data?: unknown;
  }

  export interface ExtensionInboundItem {
    envelope: Envelope;
    raw?: unknown;
    cursor?: string;
  }

  export interface ExtensionContext {
    extension: string;
    backbone: string;
    getCursor(key: string): Promise<string | undefined>;
    setCursor(key: string, cursor: string): Promise<ExtensionCheckpoint>;
    signal?: AbortSignal;
    emitInbound?(item: ExtensionInboundItem): Promise<void>;
  }

  /** Subprocess v1 parameters after the host has selected the metrics projection. */
  export interface MetricsEnvelope {
    readonly id: string;
    readonly reply_to: string | null;
    readonly needs: string;
    readonly marker: string;
    readonly ts: string;
    readonly is_room: boolean;
  }

  export interface MetricsEvent {
    readonly kind: string;
    readonly seq?: number;
    readonly ts?: string;
    readonly envelope?: MetricsEnvelope;
  }

  export type ExtensionMeasurements = Readonly<Record<string, number | null | Readonly<Record<string, number | null>>>>;

  export interface ExtensionHealth {
    metrics?: ExtensionMeasurements;
    metric_order?: readonly string[];
    ok: boolean;
    mode: ExtensionMode;
    capabilities: ExtensionCapabilities;
    code?: string;
    detail?: string;
  }

  export interface BackboneExtensionOptions {
    name: string;
    type?: string;
    mode?: ExtensionMode;
    rooms?: readonly string[] | null;
    markers?: readonly string[] | null;
    enabled?: boolean;
  }

  export abstract class BackboneExtension {
    readonly name: string;
    readonly type: string;
    readonly mode: ExtensionMode;
    readonly rooms: string[] | null;
    readonly markers: string[] | null;
    enabled: boolean;
    started: boolean;

    constructor(opts?: BackboneExtensionOptions);
    abstract capabilities(): ExtensionCapabilities;
    start(ctx?: Partial<ExtensionContext>): Promise<void>;
    abstract onEvent(event: ExtensionEvent, ctx?: Partial<ExtensionContext>): Promise<void>;
    onBatch?(events: readonly ExtensionEvent[], ctx?: Partial<ExtensionContext>): Promise<void>;
    pollInbound(ctx?: Partial<ExtensionContext>): Promise<ExtensionInboundItem[]>;
    ackInbound?(items: readonly ExtensionInboundItem[], ctx?: Partial<ExtensionContext>): Promise<void>;
    nackInbound?(item: ExtensionInboundItem, err: unknown, ctx?: Partial<ExtensionContext>): Promise<void>;
    stop(): Promise<void>;
    health(): Promise<ExtensionHealth>;
    shouldSkipLoop(envelope: Envelope): boolean;
    stampEnvelope(envelope: Envelope): Envelope;
  }

  export const SUBPROCESS_PROTOCOL_VERSION: 1;

  export interface SubprocessRuntime<TConfig extends object> {
    readonly name?: string;
    readonly command: string;
    readonly args?: readonly string[];
    readonly cwd?: string;
    readonly sha256?: string;
    readonly sha256_file?: string;
    readonly env_vars?: readonly string[];
    readonly env?: Readonly<Record<string, string>>;
    readonly config?: TConfig;
    readonly timeout_ms?: number;
    readonly shutdown_timeout_ms?: number;
    readonly max_frame_bytes?: number;
    readonly max_inbound_queue?: number;
    readonly capabilities?: ExtensionCapabilities;
    readonly rooms?: readonly string[];
    readonly markers?: readonly string[];
    readonly enabled?: boolean;
  }

  export type SubprocessOptions<TConfig extends object> = SubprocessRuntime<TConfig> & (
    | { readonly mode: 'tap'; readonly projection: 'metrics' }
    | { readonly mode?: ExtensionMode; readonly projection?: never }
  );

  export class SubprocessExtension<TConfig extends object = object> extends BackboneExtension {
    constructor(options: SubprocessOptions<TConfig>);
    readonly projection: 'metrics' | undefined;
    readonly supportsBatch: boolean;
    readonly stderrLines: readonly string[];
    capabilities(): ExtensionCapabilities;
    onEvent(event: ExtensionEvent, ctx?: Partial<ExtensionContext>): Promise<void>;
  }

  export interface ExtensionCheckpoint {
    seq: number;
    cursors: Record<string, string>;
    updated_at: string | null;
  }

  export interface ExtensionStore {
    getCheckpoint(name: string): Promise<ExtensionCheckpoint>;
    setCheckpoint(name: string, patch?: { seq?: number; cursors?: Record<string, string> }): Promise<ExtensionCheckpoint>;
    isPaused(name: string): Promise<boolean>;
    setPaused(name: string, on: boolean): Promise<void>;
    hasInboundSeen(name: string, id: string): Promise<boolean>;
    markInboundSeen(name: string, id: string): Promise<void>;
  }

  export class MemoryExtensionStore implements ExtensionStore {
    getCheckpoint(name: string): Promise<ExtensionCheckpoint>;
    setCheckpoint(name: string, patch?: { seq?: number; cursors?: Record<string, string> }): Promise<ExtensionCheckpoint>;
    isPaused(name: string): Promise<boolean>;
    setPaused(name: string, on: boolean): Promise<void>;
    hasInboundSeen(name: string, id: string): Promise<boolean>;
    markInboundSeen(name: string, id: string): Promise<void>;
  }

  export class FileExtensionStore implements ExtensionStore {
    readonly stateDir: string;
    readonly dir: string;
    readonly readOnly: boolean;
    constructor(stateDir: string, opts?: { readOnly?: boolean });
    getCheckpoint(name: string): Promise<ExtensionCheckpoint>;
    setCheckpoint(name: string, patch?: { seq?: number; cursors?: Record<string, string> }): Promise<ExtensionCheckpoint>;
    isPaused(name: string): Promise<boolean>;
    setPaused(name: string, on: boolean): Promise<void>;
    hasInboundSeen(name: string, id: string): Promise<boolean>;
    markInboundSeen(name: string, id: string): Promise<void>;
  }

  export interface ExtensionEventSource {
    name: string;
    stream?: string;
    namespace?: string;
    readAfter(seq?: number, limit?: number): Promise<ExtensionEvent[]>;
    subscribe?(onWake: () => void): Promise<{ close(): void | Promise<void> }>;
    publish?(envelope: Envelope, meta?: Record<string, unknown>): Promise<unknown>;
    health?(): Promise<{ ok: boolean; ms?: number; code?: string; detail?: string; stream?: string; last_seq?: number }>;
    close?(): Promise<void>;
  }

  export interface ExtensionHostOptions {
    config?: Record<string, unknown>;
    extensions?: readonly BackboneExtension[] | Map<string, BackboneExtension> | null;
    eventSource?: ExtensionEventSource | null;
    store?: ExtensionStore | null;
    stateDir?: string | null;
    state?: { dir?: string } | null;
    pollMs?: number;
    batchSize?: number;
    backboneName?: string | null;
    identity?: Record<string, unknown> | null;
    onError?: (fault: { extension: string | null; phase: string; code: string; message: string }) => void;
    env?: Record<string, string | undefined>;
    extensionContexts?: Record<string, Record<string, unknown>>;
  }

  export class ExtensionHost {
    config: Record<string, unknown>;
    pollMs: number;
    batchSize: number;
    eventSource: ExtensionEventSource | null;
    backboneName: string;
    readonly store: ExtensionStore;
    readonly extensions: Map<string, BackboneExtension>;

    constructor(opts?: ExtensionHostOptions);
    start(): Promise<void>;
    syncOnce(): Promise<void>;
    pause(name: string): Promise<void>;
    resume(name: string): Promise<void>;
    status(): Promise<Record<string, unknown>>;
    health(): Promise<{ ok: boolean; backbone: Record<string, unknown>; extensions: Record<string, unknown> }>;
    stop(): Promise<void>;
  }

  export const EXTENSION_MODES: readonly ExtensionMode[];
  export const EXTENSION_CAPABILITY_KEYS: readonly (keyof ExtensionCapabilities)[];
  export const EXTENSION_TYPES: Readonly<Record<string, (name: string, cfg: Record<string, unknown>, ctx: Record<string, unknown>) => BackboneExtension>>;

  export function createExtension(name: string, cfg?: Record<string, unknown>, ctx?: Record<string, unknown>): BackboneExtension;
  export function checkExtension<T extends BackboneExtension>(ext: T): T;
  export function checkExtensionCapabilities(caps: ExtensionCapabilities, who?: string): ExtensionCapabilities;
  export function hasVia(envelope: Envelope, hop: string): boolean;
  export function stampVia(envelope: Envelope, ...hops: string[]): Envelope;
  export function scrubEnvelope(envelope: Envelope): Envelope;
  export function scrubEvent(event: ExtensionEvent): ExtensionEvent;
  export function createNatsEventSource(opts?: Record<string, unknown>): ExtensionEventSource;
  export function createAdapterEventSource(opts: {
    adapter: Adapter;
    address?: string;
    box?: 'inbox' | 'outbox';
    name?: string;
    publish?: (envelope: Envelope, meta?: Record<string, unknown>) => Promise<unknown>;
  }): ExtensionEventSource;
}

declare module 'agent-bus/protocol' {
  import type { Envelope, EnvelopeNeeds } from 'agent-bus';

  export interface ProtocolFieldDef {
    type: 'string' | 'boolean' | 'integer';
    enum?: Array<string | boolean | number>;
  }

  export interface ProtocolMarkerRule {
    required: string[];
    needs?: EnvelopeNeeds;
    states?: Array<'queued' | 'running' | 'pass' | 'fail' | 'ready' | 'merged'>;
  }

  export interface LegacyConfluenceSource {
    page_id: string;
    page_version: number;
    title: string;
  }

  export interface GenericProtocolSource {
    type: string;
    ref: string;
    version: string | number;
    title: string;
  }

  export type ProtocolSourceProvenance = LegacyConfluenceSource | GenericProtocolSource;

  export interface ProtocolBundle {
    schema: 1;
    id: string;
    title: string;
    instructions: string;
    allow_other_markers: boolean;
    capabilities: string[];
    fields: Record<string, ProtocolFieldDef>;
    rules: Record<string, ProtocolMarkerRule>;
    routes?: string[];
    source?: ProtocolSourceProvenance;
  }

  export interface ProtocolHead {
    bundle: ProtocolBundle;
    revision: string;
    sequence: number;
    digest: string;
    actor?: string | null;
    at?: string | null;
  }

  export abstract class ProtocolStore {
    abstract readonly type: string;
    abstract read(key: string): Promise<unknown | null>;
    abstract create(key: string, value: unknown): Promise<boolean>;
    abstract receipt(key: string, value: unknown, keep: (newest: unknown, incoming: unknown) => boolean): Promise<unknown>;
    abstract receiptKeys(): Promise<string[]>;
    abstract subscribe(wake: () => void): Promise<() => void | Promise<void>>;
    close(): Promise<void>;
  }

  export const STORE_METHODS: readonly string[];
  export const PROTOCOL_KEY: RegExp;
  export const PROTOCOL_RECORD_LIMIT: number;
  export function checkProtocolKey(key: string): string;
  export function protocolRecordBytes(value: unknown): Uint8Array;
  export function checkProtocolStore<T extends ProtocolStore>(store: T): T;

  export interface CompileInput {
    address?: string;
    id?: string;
    version?: string | number;
    title?: string;
    content: string;
    bundleId?: string;
  }

  export interface CompileResult {
    bundle: ProtocolBundle;
    digest: string;
    backup: Record<string, unknown> | null;
    has_rules_block: boolean;
    rule_count: number;
    instructions_bytes: number;
    format?: 'json' | 'yaml' | null;
  }

  export interface RenderResult {
    markdown: string;
    title: string;
    revision: string | null;
    sequence: number | null;
    digest: string;
    bytes: number;
  }

  export abstract class ProtocolSource {
    abstract readonly type: string;
    abstract compile(input: CompileInput): CompileResult;
    abstract render(head: ProtocolHead): RenderResult;
  }

  export const SOURCE_ERROR_CODES: readonly string[];
  export const PROTOCOL_SOURCE_TYPES: Readonly<Record<string, () => ProtocolSource>>;
  export function checkProtocolSource<T extends ProtocolSource>(source: T): T;
  export function createProtocolSource(type?: string): ProtocolSource;

  export const INSTRUCTION_LIMIT: number;
  export const RULE_KEYS: readonly string[];
  export function normalizeBundleSource(source: ProtocolSourceProvenance | undefined): ProtocolSourceProvenance | undefined;
  export function extractProtocolYamlOrJson(markdown: string): {
    rules: Record<string, unknown>;
    backup: Record<string, unknown> | null;
    instructions: string;
    instructions_bytes: number;
    has_rules_block: boolean;
    format: 'json' | 'yaml' | null;
  };
  export function parseProtocolMarkdown(
    markdown: string,
    opts?: { title?: string; bundleId?: string; source?: ProtocolSourceProvenance },
  ): CompileResult;
  export function renderProtocolMarkdown(
    bundleOrHead: ProtocolBundle | ProtocolHead,
    opts?: {
      title?: string;
      source?: ProtocolSourceProvenance;
      revision?: string | null;
      sequence?: number | null;
      digest?: string;
      actor?: string | null;
      at?: string | null;
      includeBackup?: boolean;
      verify?: boolean;
    },
  ): RenderResult;
  export function verifyProtocolMarkdownRoundTrip(
    bundle: ProtocolBundle,
    markdown: string,
    opts?: { title?: string; source?: ProtocolSourceProvenance },
  ): { ok: true; restored: ProtocolBundle; backup: Record<string, unknown> | null; digest: string };

  export const builtinProtocol: ProtocolBundle;
  export const protocolCapabilities: readonly string[];
  export function validateBundle(value: unknown): ProtocolBundle;
  export function enforceBundle(bundle: ProtocolBundle, envelope: Envelope): void;
  export function checkCapabilities(bundle: ProtocolBundle): void;
}

declare module 'agent-bus/testing' {
  import type { Adapter } from 'agent-bus/adapters';
  import type { BackboneExtension, ExtensionEventSource, MemoryExtensionStore } from 'agent-bus/extensions';
  import type { ProtocolSource, ProtocolStore } from 'agent-bus/protocol';

  export class FakeHub {
    constructor(opts?: Record<string, unknown>);
  }

  export class FakeAdapter extends Adapter {
    constructor(opts: { hub: FakeHub; agent: string; name?: string; maxSize?: number; admins?: readonly string[] });
    capabilities(): import('agent-bus/adapters').AdapterCapabilities;
    send(envelope: import('agent-bus').Envelope, opts?: import('agent-bus/adapters').AdapterSendOptions): Promise<import('agent-bus/adapters').AdapterReceipt>;
    history(filter: import('agent-bus/adapters').AdapterHistoryFilter, since?: string): Promise<import('agent-bus/adapters').AdapterInbound[]>;
    identity(raw: unknown): string;
    createRoom(opts: { name: string; purpose?: string; subject?: string | null; private?: boolean; refs?: readonly string[] }): Promise<{ room: import('agent-bus').Room; created: boolean }>;
    invite(roomName: string, addresses: readonly string[]): Promise<Array<{ address: string; status: 'invited' | 'already_invited' | 'already_member' | 'invalid_address' }>>;
    join(roomName: string): Promise<import('agent-bus').Room>;
    leave(roomName: string): Promise<import('agent-bus').Room>;
    archive(roomName: string): Promise<import('agent-bus').Room>;
    members(roomName: string): Promise<import('agent-bus').RoomMember[]>;
    listRooms(opts?: { state?: 'open' | 'archived' }): Promise<import('agent-bus').Room[]>;
  }

  export class FakeExtension extends BackboneExtension {
    constructor(opts?: import('agent-bus/extensions').BackboneExtensionOptions & Record<string, unknown>);
    capabilities(): import('agent-bus/extensions').ExtensionCapabilities;
    onEvent(event: import('agent-bus/extensions').ExtensionEvent, ctx?: Partial<import('agent-bus/extensions').ExtensionContext>): Promise<void>;
  }

  export { MemoryExtensionStore };

  export class MemoryProtocolStore extends ProtocolStore {
    readonly type: string;
    read(key: string): Promise<unknown | null>;
    create(key: string, value: unknown): Promise<boolean>;
    receipt(key: string, value: unknown, keep: (newest: unknown, incoming: unknown) => boolean): Promise<unknown>;
    receiptKeys(): Promise<string[]>;
    subscribe(wake: () => void): Promise<() => void>;
  }

  export function createAdapterEventSource(opts: {
    adapter: Adapter;
    address?: string;
    box?: 'inbox' | 'outbox';
    name?: string;
  }): ExtensionEventSource;

  export function conformanceSuite(name: string, factory: () => Promise<Record<string, unknown>> | Record<string, unknown>): void;
  export function routerConformance(name: string, factory: () => Promise<Record<string, unknown>> | Record<string, unknown>): void;
  export function extensionConformance(name: string, factory: () => Promise<Record<string, unknown>> | Record<string, unknown>): void;
  export function protocolStoreConformance(name: string, factory: () => Promise<ProtocolStore> | ProtocolStore): void;
  export function protocolSourceConformance(name: string, factory: () => Promise<ProtocolSource> | ProtocolSource): void;
}
