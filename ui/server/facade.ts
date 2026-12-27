import { isDeepStrictEqual } from 'node:util';
import { Reconciliation } from './reconciliation.js';
import { adoptionRows, protocolSequence, type ProtocolObservation } from './protocol-adoption.js';
import { readAttention, roomAudience } from './attention.js';
import type { UiConfig } from './config.js';
import type { BusSource } from './bus-source.js';
import { createActionError, resolveAction } from './actions.js';
import { applyServerDelta, diffSnapshots } from './delta.js';
import { SseEventHub, type SseSink, type StreamMode } from './event-hub.js';
import { scrubFilePath, scrubLogLine, scrubText, scrubValue, stripEndpointCredentials } from './scrub.js';
import { supervisorMetrics } from './extension-metrics.js';
import { WiretapTailer } from './wiretap.js';
import type {
  AdapterState,
  BusRecordItem,
  ConfigExplainRow,
  DoctorCheck,
  DoctorLevel,
  DoctorReport,
  EnrollAutoStatus,
  EnrollRequest,
  EnvelopeNeeds,
  EnvelopeRecord,
  EphemeralPresenceEvent,
  RoomReader,
  ExtensionDetailPayload,
  ExtensionDlqEntry,
  ExtensionLogsPayload,
  ExtensionMetric,
  ExtensionRecord,
  ExtensionState,
  FailedExtensionRecord,
  HealthPayload,
  IdentityRecord,
  NatsBucket,
  NatsGrant,
  NatsTopology,
  OperatorAttribution,
  ProtocolAdoptionRow,
  ProtocolHead,
  ProtocolRuleItem,
  ProtocolVersion,
  RecordState,
  RoomMember,
  RoomRecord,
  RoomViewer,
  ServiceStatus,
  StatusSummary,
  SupervisorNodeRecord,
  UiDeltaEvent,
  UiSnapshot,
  UpdateStatus,
} from './types.js';

/**
 * GoF Facade:
 * Coordinates BusSource (MCP/CLI strategy), optional WiretapTailer, SseEventHub,
 * and server-enforced Action registry into a unified, scrubbed transport view.
 * Guarantees zero write calls in readonly mode.
 */

type RawObj = Record<string, unknown>;

function asObj(v: unknown): RawObj | null {
  return v !== null && typeof v === 'object' && !Array.isArray(v) ? (v as RawObj) : null;
}

function asArr(v: unknown): unknown[] {
  return Array.isArray(v) ? v : [];
}

function asStr(v: unknown): string | null {
  return typeof v === 'string' && v.trim().length > 0 ? v.trim() : null;
}

function asNum(v: unknown, fallback = 0): number {
  const n = Number(v);
  return Number.isFinite(n) ? n : fallback;
}

const VALID_FSM_STATES: ReadonlySet<ExtensionState> = new Set([
  'discovered',
  'hydrating',
  'verifying',
  'starting',
  'handshaking',
  'ready',
  'degraded',
  'backoff',
  'quarantined',
  'draining',
  'stopped',
  'paused',
  'unsupported',
]);

const EXTENSION_BUCKET_LABELS: Readonly<Record<string, string>> = {
  registry: 'extensions-registry',
  blobs: 'extensions-blobs',
  state: 'extensions-state',
  leases: 'extensions-leases',
  checkpoint: 'extensions-checkpoint',
  dlq: 'extensions-dlq',
};

function parseFsmState(raw: unknown): ExtensionState | null {
  const s = asStr(raw)?.toLowerCase() ?? null;
  if (!s) return null;
  return VALID_FSM_STATES.has(s as ExtensionState) ? (s as ExtensionState) : null;
}

function sameContent(previous: UiSnapshot, current: UiSnapshot): boolean {
  return isDeepStrictEqual({ ...previous, ts: current.ts, lastSyncAt: current.lastSyncAt }, current);
}

function chronological(a: EnvelopeRecord, b: EnvelopeRecord): number {
  // RFC 3339 fractions can omit trailing zeroes. String order can put a
  // later arrival before its parent. Keep wire order within a millisecond.
  return Date.parse(a.ts) - Date.parse(b.ts) || a.seq - b.seq;
}

export class BusBridgeFacade {
  private readonly config: UiConfig;
  private readonly source: BusSource;
  private readonly hub = new SseEventHub<UiSnapshot, UiDeltaEvent>();
  private readonly wiretap: WiretapTailer | null;
  private readonly bootedAt = new Date().toISOString();
  private lastPublished: UiSnapshot | null = null;

  private ready = false;
  private lastSyncAt: string | null = null;
  private sourceError: string | null = null;

  private statusSummary: StatusSummary = {
    version: null,
    busMode: 'unknown',
    routes: [],
    endpointHost: null,
    identity: null,
  };
  private adapters: AdapterState[] = [];
  private busNamespace = 'bus';
  private busStream: string | null = null;
  private archivedRoomsCount = 0;
  private readonly localPauseOverlay = new Map<string, { since: string; by: string | null; reason: string | null }>();
  private service: ServiceStatus = {
    state: 'unknown',
    startedAt: null,
    uptime: null,
    healthy: false,
    supervisorId: null,
    failedExtensions: [],
  };
  private updates: UpdateStatus = { currentVersion: null, latestVersion: null, updateAvailable: false };
  private identities: IdentityRecord[] = [];
  private readonly identityByAddress = new Map<string, IdentityRecord>();
  private readonly identityByAlias = new Map<string, IdentityRecord | null>();
  private readonly ephemeralPresence = new Map<string, EphemeralPresenceEvent>();
  private readonly roomsMap = new Map<string, RoomRecord>();
  private readonly envelopesMap = new Map<string, EnvelopeRecord>();
  private readonly verifiedTapIds = new Set<string>();
  private openRequestIds: string[] = [];
  private readonly awaiting = new Map<string, string[]>();
  private timeoutIds: string[] = [];
  private records: BusRecordItem[] = [];
  private protocolHead: ProtocolHead | null = null;
  private protocolVersions: ProtocolVersion[] = [];
  private protocolAdoption: ProtocolAdoptionRow[] = [];
  private extensions: ExtensionRecord[] = [];
  private supervisors: SupervisorNodeRecord[] = [];
  private extensionBuckets: NatsBucket[] = [];
  private enrollAuto: EnrollAutoStatus = { state: 'off', ruleCount: 0 };
  private enrollPending: EnrollRequest[] = [];
  private doctorReport: DoctorReport | null = null;
  private doctorInFlight: Promise<DoctorReport> | null = null;
  private lastDoctorAt = 0;

  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private stopWiretap: (() => void) | null = null;
  private heartbeatTimer: ReturnType<typeof setInterval> | null = null;
  private unsubResource: (() => void) | null = null;
  private stopped = false;
  private publishTimer: ReturnType<typeof setTimeout> | null = null;
  private readonly seenBy = new Map<string, RoomReader[]>();
  private readonly admitted = new Set<string>();
  private readonly conversations = new Reconciliation(() => this.refreshConversations(), error => {
    this.sourceError = scrubLogLine(error);
    this.schedulePublish();
  });
  private readonly details = new Reconciliation(() => this.refreshDetails(), () => {
    // Keep the previous auxiliary data and retry on the next poll.
  });
  private readonly rooms = new Reconciliation(() => this.refreshRooms(), () => {
    // Optional inventory failures must not delay room navigation.
  });

  constructor(config: UiConfig, source: BusSource) {
    this.config = config;
    this.source = source;
    this.wiretap = config.wiretapPath ? new WiretapTailer(config.wiretapPath) : null;
  }

  async start(): Promise<void> {
    this.stopped = false;
    this.heartbeatTimer = setInterval(() => this.hub.heartbeat(), 4000);
    if (this.pollWiretap()) this.publish();
    if (this.wiretap) {
      this.stopWiretap = this.wiretap.follow(() => {
        if (this.pollWiretap()) this.publish();
      }, this.config.wiretapPollMs);
    }
    await this.source.start();
    if (this.stopped) return;
    this.unsubResource = this.source.onResourceUpdated(uri => {
      if (uri === 'agent-bus://inbox/unread' || uri === 'agent-bus://operator/mailbox-dispositions') {
        this.conversations.request();
      }
      else if (uri === 'agent-bus://operator/room-membership') this.rooms.request();
      else this.details.request();
    });
    this.pollTimer = setInterval(() => {
      this.conversations.poll();
      this.rooms.poll();
      this.details.poll();
    }, this.config.pollIntervalMs);
    await this.refreshAll();
    this.publish();
  }

  async stop(): Promise<void> {
    this.stopped = true;
    if (this.heartbeatTimer) clearInterval(this.heartbeatTimer);
    this.heartbeatTimer = null;
    this.stopWiretap?.();
    this.stopWiretap = null;
    if (this.pollTimer) clearInterval(this.pollTimer);
    if (this.publishTimer) clearTimeout(this.publishTimer);
    this.publishTimer = null;
    this.unsubResource?.();
    this.unsubResource = null;
    this.conversations.cancelPending();
    this.rooms.cancelPending();
    this.details.cancelPending();
    this.lastPublished = null;
    this.hub.close();
    await this.source.stop();
  }

  // Batch overlapping reads, but let the inbox reach the client even if
  // extension or room membership queries are still outstanding.
  private schedulePublish(): void {
    if (this.heartbeatTimer && !this.publishTimer) {
      this.publishTimer = setTimeout(() => this.publish(), 25);
    }
  }

  private publish(force = false): void {
    if (this.publishTimer) clearTimeout(this.publishTimer);
    this.publishTimer = null;
    if (this.stopped) return;
    const next = this.getSnapshot();
    if (force || !this.lastPublished) {
      this.lastPublished = next;
      this.hub.emitSnapshot(next, force ? undefined : sameContent);
      return;
    }
    const deltas = diffSnapshots(this.lastPublished, next);
    if (deltas === null) {
      this.lastPublished = next;
      this.hub.emitSnapshot(next, sameContent);
      return;
    }
    if (deltas.length === 0) return;
    let cursor = this.lastPublished;
    for (let i = 0; i < deltas.length; i += 1) {
      const delta = deltas[i];
      if (!delta) continue;
      cursor = i === deltas.length - 1 ? next : applyServerDelta(cursor, delta);
      this.hub.emitDelta(delta, cursor);
    }
    this.lastPublished = next;
  }

  private get needsInbox(): boolean {
    return !this.wiretap || (this.config.mode === 'operator' && this.config.configuredOperator !== null);
  }

  private get lastError(): string | null {
    if (this.sourceError) return this.sourceError;
    return !this.needsInbox && this.wiretap && !this.wiretap.available
      ? 'Room wiretap unavailable'
      : null;
  }

  private get connected(): boolean {
    return this.ready && !this.stopped && !this.lastError;
  }

  subscribeEvents(
    sink: SseSink,
    lastEventId: number,
    operator: OperatorAttribution | null = this.config.configuredOperator,
    mode: StreamMode = 'delta',
  ): () => void {
    // The shared frame belongs to the configured session. Project every other
    // connection on initial load, live delivery and Last-Event-ID resume.
    const needsProjection = this.config.mode === 'operator' && operator !== this.config.configuredOperator;
    const projectSnapshot = needsProjection
      ? (snapshot: UiSnapshot): UiSnapshot => this.forOperator(snapshot, operator)
      : undefined;
    const projectDelta = needsProjection
      ? (delta: UiDeltaEvent): UiDeltaEvent | null => this.projectDeltaForOperator(delta, operator)
      : undefined;
    return this.hub.subscribe(sink, lastEventId, () => this.getSnapshot(), projectSnapshot, projectDelta, mode);
  }

  private projectDeltaForOperator(delta: UiDeltaEvent, operator: OperatorAttribution | null): UiDeltaEvent | null {
    if (this.config.mode === 'operator' && operator && operator.handle === this.config.configuredOperator?.handle) {
      return delta;
    }
    switch (delta.kind) {
      case 'envelope_upsert': {
        if (!roomAudience(delta.envelope)) return null;
        const { awaiting: _waiting, submitted: _sent, ...env } = delta.envelope;
        return {
          kind: 'envelope_upsert',
          envelope: { ...env, handled: false, held: false, mentioned: false },
        };
      }
      case 'reaction_set': {
        const target = this.envelopesMap.get(delta.envelopeId);
        if (target && !roomAudience(target)) return null;
        return delta;
      }
      case 'status_patch': {
        return { ...delta, status: { ...delta.status, identity: null } };
      }
      case 'presence_delta':
      case 'room_upsert':
        return delta;
    }
  }

  private forOperator(data: UiSnapshot, operator: OperatorAttribution | null): UiSnapshot {
    if (data.mode === 'operator' && operator && operator.handle === this.config.configuredOperator?.handle) {
      return { ...data, actingOperator: operator };
    }
    // A bridge owns one session. A different proxy actor cannot read that
    // session's private deliveries or receipt and quiet-hours state.
    return {
      ...data,
      actingOperator: data.mode === 'operator' ? operator : null,
      status: { ...data.status, identity: null },
      openRequestIds: [],
      timeoutIds: [],
      envelopes: data.envelopes.filter(roomAudience).map(({ awaiting: _waiting, submitted: _sent, ...env }) => ({
        ...env, handled: false, held: false, mentioned: false,
      })),
    };
  }

  // status can identify a signed build by its sender commit. Keep the two
  // sources independent and resolve the version only when projecting a view.
  private get runtimeVersion(): string | null {
    return this.updates.currentVersion ?? this.statusSummary.version;
  }

  getHealth(): HealthPayload {
    return {
      ok: this.connected,
      ready: this.ready,
      mode: this.config.mode,
      source: this.source.kind,
      version: this.runtimeVersion,
      bootedAt: this.bootedAt,
      lastSyncAt: this.lastSyncAt,
      lastError: this.lastError,
      eventSeq: this.hub.seq,
      envelopes: this.envelopesMap.size,
      rooms: this.roomsMap.size,
      identities: this.identities.length,
      clients: this.hub.clientCount,
    };
  }

  private effectiveIdentities(): IdentityRecord[] {
    if (this.ephemeralPresence.size === 0) return this.identities;
    const now = Date.now();
    for (const [addr, ev] of this.ephemeralPresence) {
      const exp = Date.parse(ev.expiresAt);
      if (!Number.isFinite(exp) || exp <= now) {
        this.ephemeralPresence.delete(addr);
      }
    }
    if (this.ephemeralPresence.size === 0) return this.identities;

    return this.identities.map((id) => {
      const ev = this.ephemeralPresence.get(id.address);
      if (!ev) return id;
      if (ev.state === 'active') {
        return { ...id, active: true, presence: 'active', viewingRoom: null };
      }
      return {
        ...id,
        active: true,
        presence: ev.state,
        viewingRoom: ev.room,
        leaseUntil: ev.expiresAt,
      };
    });
  }

  getSnapshot(actingOperator: OperatorAttribution | null = this.config.configuredOperator): UiSnapshot {
    const identities = this.effectiveIdentities();
    const viewersByRoom = new Map<string, RoomViewer[]>();
    for (const id of identities) {
      if (id.active && id.viewingRoom) {
        const list = viewersByRoom.get(id.viewingRoom) ?? [];
        list.push({
          address: id.address,
          alias: id.alias,
          actorKind: id.actorKind,
          operator: id.operator,
          presence: id.presence ?? 'viewing',
          since: id.leaseUntil,
        });
        viewersByRoom.set(id.viewingRoom, list);
      }
    }

    const rooms: RoomRecord[] = [...this.roomsMap.values()]
      .map((r) => ({
        ...r,
        viewers: viewersByRoom.get(r.name) ?? r.viewers,
      }))
      .sort((a, b) => a.name.localeCompare(b.name));

    const timeoutSet = new Set(this.timeoutIds);
    // G1: Join sender attribution dynamically at snapshot/read time so envelopes
    // ingested before identity_list loads resolve operator attribution accurately.
    const envelopes = [...this.envelopesMap.values()]
      .sort(chronological)
      .slice(-500)
      .map((e) => {
        const matched = this.findIdentity(e.from);
        const actorKind = matched
          ? matched.actorKind
          : e.actorKind;
        const operator = matched?.operator ?? e.operator;
        const fromAlias = matched
          ? (matched.agentName || matched.alias || e.from)
          : e.fromAlias;
        return {
          ...e,
          ...(roomAudience(e) && this.seenBy.has(e.id) ? {seenBy:this.seenBy.get(e.id)!} : {}),
          actorKind,
          operator,
          fromAlias,
          timedOut: e.timedOut || timeoutSet.has(e.id),
          ...(e.responders?.length && this.awaiting.has(e.id) ? { awaiting: this.awaiting.get(e.id)! } : {}),
        };
      });

    const archivedInMap = rooms.filter((r) => r.state === 'archived').length;

    return this.forOperator({
      ts: new Date().toISOString(),
      ready: this.ready,
      connected: this.connected,
      lastSyncAt: this.lastSyncAt,
      lastError: this.lastError,
      mode: this.config.mode,
      actingOperator: null,
      sourceKind: this.source.kind,
      wiretapConfigured: Boolean(this.config.wiretapPath),
      archivedRoomsCount: Math.max(this.archivedRoomsCount, archivedInMap),
      status: {
        ...this.statusSummary,
        version: this.runtimeVersion,
        connectionId: this.config.profile ?? 'default',
      },
      adapters: this.adapters,
      service: this.service,
      updates: this.updates,
      identities,
      rooms,
      envelopes,
      openRequestIds: this.openRequestIds.filter((id) => !timeoutSet.has(id)),
      timeoutIds: this.timeoutIds,
      records: this.records,
      protocol: {
        head: this.protocolHead,
        versions: this.protocolVersions,
        adoption: this.protocolAdoption,
      },
      extensions: this.extensions,
      supervisors: this.supervisors,
      enrollment: {
        autoApprove: this.enrollAuto,
        pending: this.enrollPending,
      },
      doctor: this.doctorReport,
    }, actingOperator);
  }

  async refreshAll(): Promise<void> {
    if (!this.stopWiretap) this.pollWiretap();
    await Promise.all([this.conversations.run(), this.rooms.run(), this.details.run()]);
  }

  private async refreshConversations(): Promise<void> {
    const passiveArgs = this.config.mode === 'readonly' ? { no_register: true } : {};
    const core = Promise.allSettled([
      this.source.callTool<unknown>('status', { ...passiveArgs, transport_only: true }).catch((error: unknown) => {
        if (!(error instanceof Error) || error.message !== 'invalid argument transport_only') throw error;
        return this.source.callTool<unknown>('status', passiveArgs);
      }),
      this.source.callTool<unknown>('identity_list'),
    ]);
    const mailbox = Promise.allSettled([
      this.readRecentInbox(),
      this.source.callTool<unknown>('requests'),
      this.source.callTool<unknown>('timeouts'),
    ]);
    const [statusRes, peersRes] = await core;
    if (this.stopped) return;
    if (peersRes?.status === 'fulfilled') {
      this.indexIdentities(this.normalizeIdentities(peersRes.value));
    }
    if (statusRes?.status === 'fulfilled') {
      const parsed = this.normalizeStatus(statusRes.value);
      this.statusSummary = parsed.summary;
      this.adapters = parsed.adapters;
    }
    // A passive room observer may have no permission to read an inbox.
    // Report the core source and let wiretap traffic flow independently.
    const failure = statusRes.status === 'rejected' && (this.needsInbox || peersRes.status === 'rejected')
      ? scrubLogLine(statusRes.reason ?? 'Bus source unavailable')
      : null;
    if (failure || !this.needsInbox) {
      this.sourceError = failure;
      this.ready = true;
      if (!failure) this.lastSyncAt = new Date().toISOString();
      this.schedulePublish();
    }
    const [inboxRes, reqRes, toRes] = await mailbox;
    if (this.stopped) return;
    if (inboxRes?.status === 'fulfilled') {
      this.mergeEnvelopes(inboxRes.value);
    }
    if (reqRes?.status === 'fulfilled') {
      const pending = asObj(reqRes.value)?.['pending'] ?? reqRes.value;
      this.openRequestIds = this.extractIdList(pending, 'requests');
      this.awaiting.clear();
      for (const row of asArr(pending)) {
        const request = asObj(row);
        const id = asStr(request?.['id']);
        const awaiting = asArr(request?.['awaiting']).filter((value): value is string => typeof value === 'string');
        if (id && awaiting.length) this.awaiting.set(id, awaiting);
      }
    }
    if (toRes?.status === 'fulfilled') {
      this.timeoutIds = this.extractIdList(toRes.value, 'timeouts');
    }
    this.sourceError = failure ?? (this.needsInbox && inboxRes.status === 'rejected'
      ? 'Inbox unavailable'
      : null);
    if (!this.sourceError) this.lastSyncAt = new Date().toISOString();
    this.ready = true;
    this.schedulePublish();
  }

  private async readRecentInbox(): Promise<unknown> {
    const peek = { all: true, peek: true, limit: 250 };
    try {
      return await this.source.callTool<unknown>('inbox', { ...peek, latest: true });
    } catch (error) {
      // An independently published UI may briefly run with a pre-2.11.1
      // binary. Only retry an explicit schema rejection on the same source.
      if (!(error instanceof Error) || error.message !== 'invalid argument latest') throw error;
      return this.source.callTool<unknown>('inbox', peek);
    }
  }

  async recordRead(id:string, operator:OperatorAttribution|null):Promise<boolean>{
    const env=this.envelopesMap.get(id);
    if (!operator || this.config.mode!=='operator' || this.config.configuredOperator?.handle!==operator.handle ||
        !this.admitted.has(id) || this.config.trustProxy || process.env['AGENT_BUS_AUTO_SEEN']==='0' ||
        !this.statusSummary.identity || !env || !roomAudience(env) || env.held || env.handled ||
        env.signatureState!=='verified' || env.from===this.statusSummary.identity || !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$/.test(id)) return false;
    await this.source.runCli<unknown>(['react',id,'eyes','--room',env.room!]);
    return true;
  }

  private async refreshDetails(): Promise<void> {
    const [recRes, protoShowRes, protoVerRes, protoStatusRes, extRes, extSupRes,
      enrollPendRes, enrollAutoRes, svcRes, updRes, reactionRes] = await Promise.allSettled([
      this.source.callTool<unknown>('records', { action: 'list' }),
      this.source.callTool<unknown>('protocol_show'),
      this.source.callTool<unknown>('protocol_versions'),
      this.source.callTool<unknown>('protocol_status', { agents: true }),
      this.source.callTool<unknown>('extension_list'),
      this.source.callTool<unknown>('extension_supervisor_status'),
      this.source.callTool<unknown>('enroll_pending'),
      this.source.callTool<unknown>('enroll_auto_status'),
      this.source.callTool<unknown>('service_status'),
      this.source.callTool<unknown>('update_status'),
      this.source.callTool<unknown>('reactions',{limit:500,no_register:this.config.mode==='readonly'}),
    ]);
    if (this.stopped) return;
    if(reactionRes.status==='fulfilled'){
      this.seenBy.clear();
      for(const row of asArr(asObj(reactionRes.value)?.['reactions'])){
        const id=asStr(asObj(row)?.['target_id']);
        if(!id)continue;
        const group=asArr(asObj(row)?.['groups']).find(g=>asObj(g)?.['emoji']==='eyes');
        const readers = new Map<string, RoomReader>();
        for (const actor of asArr(asObj(group)?.['actors'])) {
          const address = asStr(asObj(actor)?.['address']);
          const at = asStr(asObj(actor)?.['at']);
          if (address && /^[a-zA-Z0-9_.-]{1,128}$/.test(address) && at && Number.isFinite(Date.parse(at))) {
            readers.set(address, { address, at });
          }
        }
        if (readers.size) this.seenBy.set(id, [...readers.values()]);
      }
    }
    if (recRes?.status === 'fulfilled') {
      this.records = this.normalizeRecords(recRes.value);
    }
    const protocolStatus = protoStatusRes.status === 'fulfilled' ? protoStatusRes.value : null;
    const active = this.normalizeProtocolHead(asObj(protocolStatus)?.['active']);
    const shown = protoShowRes.status === 'fulfilled' ? this.normalizeProtocolHead(protoShowRes.value) : null;
    this.protocolHead = shown && (!active || shown.sequence >= active.sequence) ? shown : active;
    if (protoVerRes.status === 'fulfilled') {
      this.protocolVersions = this.normalizeProtocolVersions(protoVerRes.value, this.protocolHead?.sequence ?? null);
    }
    // Never compare stale observations with a newly published protocol.
    this.protocolAdoption = this.normalizeProtocolAdoption(protocolStatus);
    let supervisorExtMap: RawObj | null = null;
    if (extSupRes?.status === 'fulfilled') {
      const parsedSup = this.normalizeSupervisorStatus(extSupRes.value);
      this.supervisors = parsedSup.nodes;
      this.extensionBuckets = parsedSup.buckets;
      supervisorExtMap = parsedSup.extMap;
    }
    if (extRes?.status === 'fulfilled' || supervisorExtMap !== null) {
      this.extensions = this.normalizeExtensions(
        extRes?.status === 'fulfilled' ? extRes.value : null,
        supervisorExtMap,
      );
    }
    if (enrollPendRes?.status === 'fulfilled') {
      this.enrollPending = this.normalizeEnrollPending(enrollPendRes.value);
    }
    if (enrollAutoRes?.status === 'fulfilled') {
      this.enrollAuto = this.normalizeEnrollAuto(enrollAutoRes.value);
    }
    if (svcRes?.status === 'fulfilled') {
      this.service = this.normalizeServiceStatus(svcRes.value);
    }
    if (updRes?.status === 'fulfilled') {
      this.updates = this.normalizeUpdateStatus(updRes.value);
    }

    this.schedulePublish();
  }

  private async refreshRooms(): Promise<void> {
    const passiveArgs = this.config.mode === 'readonly' ? { no_register: true } : {};
    const [rooms] = await Promise.allSettled([this.source.callTool<unknown>('room_list', passiveArgs)]);
    if (this.stopped) return;
    if (rooms.status === 'fulfilled') {
      this.mergeRooms(rooms.value);
      this.schedulePublish();
    }
    // Publish the list before a slow membership read or an optional probe.
    const roomsNeedingMembers = [...this.roomsMap.values()]
      .filter((r) => r.state === 'open')
      .slice(0, 20);
    if (roomsNeedingMembers.length > 0) {
      const memberResults = await Promise.allSettled(
        roomsNeedingMembers.map((r) => this.source.callTool<unknown>('room_members', { room: r.name })),
      );
      if (this.stopped) return;
      for (let i = 0; i < roomsNeedingMembers.length; i += 1) {
        const room = roomsNeedingMembers[i];
        const res = memberResults[i];
        if (room && res?.status === 'fulfilled') {
          const hasExplicitList = Array.isArray(res.value) || Array.isArray(asObj(res.value)?.['members']);
          if (hasExplicitList) {
            const parsedMembers = this.normalizeRoomMembers(res.value);
            const latest = this.roomsMap.get(room.name) ?? room;
            this.roomsMap.set(room.name, { ...latest, membersKnown: true, members: parsedMembers });
          }
        }
      }
    }

    this.schedulePublish();
  }

  async runDoctor(offline = false): Promise<DoctorReport> {
    if (this.doctorInFlight) return this.doctorInFlight;
    const now = Date.now();
    if (this.doctorReport && now - this.lastDoctorAt < this.config.doctorMinIntervalMs) {
      return this.doctorReport;
    }
    this.doctorInFlight = (async () => {
      const raw = await this.source.callTool<unknown>('doctor', offline ? { offline: true } : {});
      const report = this.normalizeDoctor(raw);
      this.doctorReport = report;
      this.lastDoctorAt = Date.now();
      this.publish(true);
      return report;
    })();
    try {
      return await this.doctorInFlight;
    } finally {
      this.doctorInFlight = null;
    }
  }

  async getArchivedRooms(): Promise<readonly RoomRecord[]> {
    const args: Record<string, unknown> = { state: 'archived' };
    if (this.config.mode === 'readonly') args['no_register'] = true;
    const raw = await this.source.callTool<unknown>('room_list', args);
    this.mergeRooms(raw);
    const archived = [...this.roomsMap.values()]
      .filter((r) => r.state === 'archived')
      .sort((a, b) => a.name.localeCompare(b.name));
    this.archivedRoomsCount = Math.max(this.archivedRoomsCount, archived.length);
    this.publish(true);
    return archived;
  }

  async getConfigExplain(): Promise<readonly ConfigExplainRow[]> {
    const raw = await this.source.callTool<unknown>('config_explain');
    return this.normalizeConfigExplain(raw);
  }

  async getNatsTopology(): Promise<NatsTopology> {
    if (this.statusSummary.busMode !== 'nats') {
      return { stream: null, buckets: [], grants: [] };
    }
    let grantsRaw: unknown = null;
    try {
      grantsRaw = await this.source.callTool<unknown>('nats_grants', {
        role: 'extension',
        namespace: this.busNamespace,
        bridge: this.config.mode === 'operator',
      });
    } catch {
      grantsRaw = null;
    }
    return this.normalizeNatsTopology(grantsRaw);
  }

  async getExtensionDetail(name: string): Promise<ExtensionDetailPayload> {
    if (!/^[a-z0-9][a-z0-9-]{0,31}$/.test(name)) {
      throw createActionError(400, 'invalid_extension', 'Invalid extension name');
    }
    const [healthRes, dlqRes] = await Promise.allSettled([
      this.source.callTool<unknown>('extension_health', { name }),
      this.source.callTool<unknown>('extension_dlq', { action: 'list', name }),
    ]);

    const health: Record<string, string> = {};
    let metrics: readonly ExtensionMetric[] = [];
    if (healthRes?.status === 'fulfilled') {
      const hObj = asObj(healthRes.value);
      const extsObj = asObj(hObj?.['extensions']);
      const target = asObj(extsObj?.[name]) ?? asObj(hObj?.[name]) ?? hObj;
      if (target) {
        // A static health probe may spawn a fresh, empty subprocess.
        if (hObj?.['source'] === 'supervisor' && target['ok'] === true) {
          metrics = supervisorMetrics(target['metrics'], target['metric_order']);
        }
        const circuit = asStr(target['circuit']);
        if (circuit && circuit.toLowerCase() !== 'closed') {
          health['Circuit'] = scrubText(circuit);
        }
        const lastErr = asStr(
          target['last_error'] ??
            target['error'] ??
            (target['ok'] === false ? target['detail'] ?? target['code'] : null),
        );
        if (lastErr) {
          health['Last error'] = scrubLogLine(lastErr);
        }
        const hasDelivered = typeof target['delivered'] === 'number' && Number.isFinite(target['delivered']);
        if (hasDelivered) {
          health['Delivered'] = String(target['delivered']);
        } else if (typeof target['written'] === 'number' && Number.isFinite(target['written'])) {
          health['Events written'] = String(target['written']);
        }
        if (typeof target['nacked'] === 'number' && Number.isFinite(target['nacked']) && target['nacked'] > 0) {
          health['Nacked'] = String(target['nacked']);
        }
        if (
          typeof target['queued_inbound'] === 'number' &&
          Number.isFinite(target['queued_inbound']) &&
          target['queued_inbound'] > 0
        ) {
          health['Queued inbound'] = String(target['queued_inbound']);
        }
      }
    }

    const dlq: ExtensionDlqEntry[] = [];
    if (dlqRes?.status === 'fulfilled') {
      const rows = Array.isArray(dlqRes.value)
        ? dlqRes.value
        : asArr(asObj(dlqRes.value)?.['entries'] ?? asObj(dlqRes.value)?.['items']);
      for (const item of rows) {
        const obj = asObj(item);
        if (!obj) continue;
        const errObj = asObj(obj['error']);
        const errText =
          asStr(errObj?.['message']) ??
          asStr(errObj?.['code']) ??
          asStr(obj['error']) ??
          asStr(obj['reason']) ??
          'unknown error';
        dlq.push({
          id: asStr(obj['id']),
          seq: asNum(obj['seq'] ?? obj['sequence']),
          error: scrubText(errText),
          at: asStr(obj['at'] ?? obj['ts'] ?? obj['failed_at']),
          attempts: asNum(obj['attempts'], 1),
        });
      }
    }

    return { name, health, dlq, ...(metrics.length > 0 ? { metrics } : {}) };
  }

  async getExtensionLogs(name: string): Promise<ExtensionLogsPayload> {
    if (this.config.mode !== 'operator') {
      throw createActionError(403, 'readonly_mode', 'Extension logs require operator mode');
    }
    if (!/^[a-z0-9][a-z0-9-]{0,31}$/.test(name)) {
      throw createActionError(400, 'invalid_extension', 'Invalid extension name');
    }
    const raw = await this.source.callTool<unknown>('extension_logs', { name, lines: 100 });
    const obj = asObj(raw) ?? {};
    const rawLines = asArr(obj['lines']).filter((l): l is string => typeof l === 'string');
    const lines = rawLines.slice(-100).map((line) => scrubLogLine(line));
    return {
      name,
      supervisorId: asStr(obj['supervisor_id']),
      fsmState: asStr(obj['fsm_state']),
      source: asStr(obj['source']),
      lines,
    };
  }

  async executeAction(
    actionName: string,
    payload: Readonly<Record<string, unknown>>,
    operator: OperatorAttribution | null,
  ): Promise<unknown> {
    if (actionName === 'doctor') {
      return this.runDoctor(payload['offline'] === true);
    }

    const { def, args } = resolveAction(actionName, this.config.mode, payload, operator);
    const envExtra = operator
      ? {
          AGENT_BUS_OPERATOR_HANDLE: operator.handle,
          AGENT_BUS_OPERATOR_NAME: operator.name,
          AGENT_BUS_ACTOR_KIND: 'operator',
        }
      : undefined;

    const result = await this.source.runCli<unknown>(args, {
      ...(def.allowExit4 ? { allowExit4: true } : {}),
      ...(envExtra ? { envExtra } : {}),
    });

    if (actionName === 'adapter_pause' && typeof payload['adapter'] === 'string') {
      this.localPauseOverlay.set(payload['adapter'], {
        since: new Date().toISOString(),
        by: operator ? `@${operator.handle}` : null,
        reason: typeof payload['reason'] === 'string' && payload['reason'].trim() ? payload['reason'].trim() : null,
      });
    } else if (actionName === 'adapter_resume' && typeof payload['adapter'] === 'string') {
      if (payload['adapter'] === 'ALL') {
        this.localPauseOverlay.clear();
      } else {
        this.localPauseOverlay.delete(payload['adapter']);
      }
    }

    if (actionName === 'presence') {
      // Visibility changes can arrive together from several tabs. Sign each
      // update independently but reconcile the shared directory only once.
      this.conversations.request();
      return scrubValue(result);
    }

    if ((actionName === 'send' || actionName === 'reply') && operator?.handle === this.config.configuredOperator?.handle) {
      // An operator's own post is absent from their inbox on local transports.
      const raw = asObj(asObj(result)?.['envelope']);
      if (raw && asArr(asObj(result)?.['delivered']).length) {
        const sent = this.normalizeEnvelope(raw, this.envelopesMap.size + 1, new Date().toISOString());
        if (sent && sent.from === this.statusSummary.identity) {
          this.admitMailbox({ ...sent, submitted: true, handled: true });
          this.trimEnvelopes();
          this.publish();
          this.conversations.request();
          return scrubValue(result);
        }
      }
    }
    if (def.refreshAfter) {
      await this.refreshAll();
      this.publish(true);
    }

    return scrubValue(result);
  }

  private pollWiretap(): boolean {
    if (!this.wiretap) return false;
    const available = this.wiretap.available;
    const events = this.wiretap.poll();
    let changed = available !== this.wiretap.available;
    if (events.length === 0) return changed;

    for (const evt of events) {
      if (evt.kind === 'post') {
        const env = this.normalizeEnvelope(evt.envelope, evt.seq, evt.ts, evt.signatureVerified);
        if (env && roomAudience(env) && !this.verifiedTapIds.has(env.id)) {
          const local = this.envelopesMap.get(env.id);
          if (local && !evt.signatureVerified) continue;
          if (evt.signatureVerified) this.verifiedTapIds.add(env.id);
          this.envelopesMap.set(env.id, local ? this.withDisposition(env, local) : env);
          if (env.room && !this.roomsMap.has(env.room)) {
            this.roomsMap.set(env.room, {
              name: env.room,
              owner: env.from,
              purpose: null,
              isPrivate: true,
              state: 'open',
              archivedAt: null,
              refs: [],
              membersKnown: false,
              members: [{ address: env.from, actorKind: env.actorKind, status: 'member', at: env.ts }],
              viewers: [],
            });
          }
          changed = true;
        }
      } else if (evt.kind === 'create') {
        const name = asStr(evt.room['name']) ?? asStr(evt.room['id']);
        if (name) {
          const existing = this.roomsMap.get(name);
          const owner = asStr(evt.room['owner']) ?? evt.actor ?? existing?.owner ?? '';
          this.roomsMap.set(name, {
            name,
            owner,
            purpose: asStr(evt.room['purpose']) ?? existing?.purpose ?? null,
            isPrivate: evt.room['private'] !== false,
            state: evt.room['state'] === 'archived' ? 'archived' : 'open',
            archivedAt: asStr(evt.room['archived_at']) ?? existing?.archivedAt ?? null,
            refs: asArr(evt.room['refs']).filter((r): r is string => typeof r === 'string'),
            membersKnown: Array.isArray(evt.room['members']) || Boolean(existing?.membersKnown),
            members: existing?.members ?? (owner ? [{ address: owner, actorKind: 'agent', status: 'member', at: evt.ts }] : []),
            viewers: existing?.viewers ?? [],
          });
          changed = true;
        }
      } else if (evt.kind === 'members') {
        const existing = this.roomsMap.get(evt.roomName) ?? {
          name: evt.roomName,
          owner: '',
          purpose: null,
          isPrivate: true,
          state: 'open' as const,
          archivedAt: null,
          refs: [],
          membersKnown: true,
          members: [],
          viewers: [],
        };
        const memberMap = new Map(existing.members.map((m) => [m.address, m]));
        for (const ch of evt.changes) {
          const id = this.findIdentity(ch.address);
          memberMap.set(ch.address, {
            address: ch.address,
            actorKind: id?.actorKind ?? 'agent',
            status: ch.status,
            at: evt.ts,
          });
        }
        this.roomsMap.set(evt.roomName, { ...existing, membersKnown: true, members: [...memberMap.values()] });
        changed = true;
      } else if (evt.kind === 'archive') {
        const existing = this.roomsMap.get(evt.roomName);
        if (existing) {
          this.roomsMap.set(evt.roomName, { ...existing, state: 'archived', archivedAt: evt.at });
          changed = true;
        }
      } else if (evt.kind === 'protocol' && this.unsubResource) {
        this.details.request();
      } else if (evt.kind === 'presence') {
        // Room-scoped privacy: only apply ephemeral presence to known rooms, never mutating room.members.
        if (this.roomsMap.has(evt.room)) {
          const exp = Date.parse(evt.expiresAt);
          if (Number.isFinite(exp) && exp > Date.now()) {
            this.ephemeralPresence.set(evt.address, {
              address: evt.address,
              actorKind: evt.actorKind,
              room: evt.room,
              state: evt.state,
              expiresAt: evt.expiresAt,
            });
            changed = true;
          }
        }
      }
    }

    this.trimEnvelopes();
    return changed;
  }

  private trimEnvelopes(): void {
    if (this.envelopesMap.size <= 1000) return;
    const drop = [...this.envelopesMap.values()].sort(chronological).slice(0, -1000);
    for (const item of drop) {
      this.envelopesMap.delete(item.id);
      this.verifiedTapIds.delete(item.id);
    }
  }

  private indexIdentities(identities: IdentityRecord[]): void {
    this.identities = identities;
    this.identityByAddress.clear();
    this.identityByAlias.clear();
    for (const identity of identities) {
      this.identityByAddress.set(identity.address, identity);
      for (const alias of new Set([identity.mailbox, identity.agentName])) {
        if (!alias) continue;
        this.identityByAlias.set(alias, this.identityByAlias.has(alias) ? null : identity);
      }
    }
  }

  private findIdentity(address: string): IdentityRecord | null {
    return this.identityByAddress.get(address) ?? this.identityByAlias.get(address) ?? null;
  }

  private normalizeOperator(raw: unknown): OperatorAttribution | null {
    const obj = asObj(raw);
    if (!obj) return null;
    const handle = asStr(obj['handle']);
    if (!handle) return null;
    const name = asStr(obj['name']) ?? handle;
    const email = asStr(obj['email']) ?? undefined;
    return email ? { handle, name, email } : { handle, name };
  }

  private normalizeIdentities(raw: unknown): IdentityRecord[] {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['identities'] ?? asObj(raw)?.['sessions']);
    const out: IdentityRecord[] = [];
    for (const item of list) {
      const obj = asObj(item);
      if (!obj) continue;
      const address = asStr(obj['address']) ?? asStr(obj['mailbox']) ?? asStr(obj['agent']);
      if (!address) continue;
      const metaRaw = asObj(obj['metadata']);
      const metadata: Record<string, string> = {};
      if (metaRaw) {
        for (const [k, v] of Object.entries(metaRaw)) {
          metadata[k] = scrubText(v);
        }
      }
      out.push({
        address,
        needsName: obj['needs_name'] === true,
        mailbox: (obj['legacy'] === true ? asStr(obj['principal']) : null) ?? asStr(obj['mailbox']) ?? address,
        agentName: asStr(obj['agent']) ?? asStr(obj['principal']),
        alias: asStr(obj['alias']) ?? asStr(obj['agent']) ?? address,
        host: asStr(obj['host']) ?? 'unknown',
        actorKind: obj['actor_kind'] === 'operator' ? 'operator' : 'agent',
        operator: this.normalizeOperator(obj['operator']),
        repository: asStr(obj['repository']),
        active: Boolean(obj['lease_active'] ?? obj['online']),
        leaseUntil: asStr(obj['lease_until']),
        presence: asStr(obj['presence']),
        viewingRoom: asStr(obj['viewing_room']),
        collisionPolicy: asStr(obj['collision_policy']),
        sessionFingerprint: asStr(obj['session']) ?? asStr(obj['fingerprint']) ?? asStr(obj['device']),
        metadata,
      });
    }
    return out;
  }

  private normalizeStatus(raw: unknown): { summary: StatusSummary; adapters: AdapterState[] } {
    const obj = asObj(raw) ?? {};
    const backbone = asObj(obj['backbone']);
    const ns = asStr(backbone?.['namespace']);
    if (ns) this.busNamespace = ns;
    const stream = asStr(backbone?.['stream']);
    if (stream) this.busStream = stream;
    const roomsObj = asObj(obj['rooms']);
    if (roomsObj && typeof roomsObj['archived'] === 'number' && Number.isFinite(roomsObj['archived'])) {
      this.archivedRoomsCount = Math.max(0, roomsObj['archived']);
    }
    const servers = asArr(backbone?.['servers']).filter((s): s is string => typeof s === 'string');
    const endpointHost = servers[0] ? stripEndpointCredentials(servers[0]) : null;
    const routes = asArr(backbone?.['primary_routes'] ?? obj['routes']).filter((r): r is string => typeof r === 'string');

    const pausedMap = new Map<string, { since: string | null; by: string | null; reason: string | null }>();
    const rawPaused = obj['paused'];
    if (Array.isArray(rawPaused)) {
      for (const item of rawPaused) {
        if (typeof item === 'string') {
          pausedMap.set(item, { since: null, by: null, reason: null });
        } else {
          const p = asObj(item);
          const name = asStr(p?.['adapter'] ?? p?.['name']);
          if (name) {
            pausedMap.set(name, {
              since: asStr(p?.['at'] ?? p?.['since'] ?? p?.['paused_at']),
              by: asStr(p?.['actor'] ?? p?.['by'] ?? p?.['paused_by']),
              reason: asStr(p?.['reason']),
            });
          }
        }
      }
    } else {
      const pObj = asObj(rawPaused);
      if (pObj) {
        for (const [k, v] of Object.entries(pObj)) {
          if (v === true) {
            pausedMap.set(k, { since: null, by: null, reason: null });
          } else {
            const p = asObj(v);
            if (p && p['paused'] !== false) {
              pausedMap.set(k, {
                since: asStr(p['at'] ?? p['since'] ?? p['paused_at']),
                by: asStr(p['actor'] ?? p['by'] ?? p['paused_by']),
                reason: asStr(p['reason']),
              });
            }
          }
        }
      }
    }

    const adapters: AdapterState[] = [];
    const hasNativePausedAll = typeof obj['paused_all'] === 'boolean';
    const nativeAllPaused = obj['paused_all'] === true || pausedMap.has('ALL');
    if (hasNativePausedAll && !nativeAllPaused) {
      this.localPauseOverlay.delete('ALL');
    }
    const allInfo = pausedMap.get('ALL') ?? (hasNativePausedAll ? undefined : this.localPauseOverlay.get('ALL'));
    const allPaused = nativeAllPaused || Boolean(allInfo);
    adapters.push({
      adapter: 'ALL',
      paused: allPaused,
      pausedViaAll: false,
      pausedSince: allPaused ? (allInfo?.since ?? null) : null,
      pausedBy: allPaused ? (allInfo?.by ?? null) : null,
      reason: allPaused ? (allInfo?.reason ?? null) : null,
    });

    const adaptersObj = asObj(obj['adapters']) ?? {};
    for (const [name, rawVal] of Object.entries(adaptersObj)) {
      if (name === 'ALL') continue;
      const aObj = asObj(rawVal);
      const directInfo = pausedMap.get(name) ?? this.localPauseOverlay.get(name);
      const pausedByAllFlag = aObj?.['paused_by_all'] === true;
      const rawAdapterPaused = Boolean(aObj?.['paused']);
      const pausedDirectly = Boolean(directInfo) || (rawAdapterPaused && !pausedByAllFlag);
      const pausedViaAll = !pausedDirectly && (pausedByAllFlag || allPaused);
      if (!pausedDirectly) this.localPauseOverlay.delete(name);

      // Ruling #11 C (no-echo rule): adapters paused only via ALL carry no duplicated since/by/reason.
      if (pausedViaAll) {
        adapters.push({
          adapter: name,
          paused: true,
          pausedViaAll: true,
          pausedSince: null,
          pausedBy: null,
          reason: null,
        });
      } else {
        adapters.push({
          adapter: name,
          paused: pausedDirectly,
          pausedViaAll: false,
          pausedSince: pausedDirectly ? (directInfo?.since ?? asStr(aObj?.['paused_at'])) : null,
          pausedBy: pausedDirectly ? (directInfo?.by ?? asStr(aObj?.['paused_by'])) : null,
          reason: pausedDirectly ? (directInfo?.reason ?? asStr(aObj?.['pause_reason'] ?? aObj?.['reason'])) : null,
        });
      }
    }

    const identity = asObj(obj['identity']);
    // A configured standby adapter is not a reliable destination label.
    // A profile can also fan out over several routes.
    const adapter = asStr(backbone?.['adapter']);
    const routed = !adapter || !routes.length || routes.includes(adapter);
    const busMode = (routed && asStr(backbone?.['type'])) || routes[0] || 'local';
    const summary: StatusSummary = {
      version: asStr(obj['version']),
      busMode,
      routes,
      endpointHost: routed && routes.length <= 1 ? endpointHost : null,
      ...(routed && routes.length <= 1 && busMode === 'nats' && ns ? { namespace: ns } : {}),
      // Passive status still names the configured principal. Only an actual
      // session address or mailbox can own unread messages and acknowledgements.
      identity: (identity?.['legacy'] === true ? asStr(identity['principal']) : null)
        ?? asStr(identity?.['mailbox']) ?? asStr(identity?.['address']) ?? asStr(obj['address']) ?? asStr(obj['mailbox'])
        ?? (this.config.mode === 'operator' ? asStr(obj['agent']) : null),
    };

    return { summary, adapters };
  }

  private mergeRooms(raw: unknown): void {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['rooms']);
    for (const item of list) {
      const obj = asObj(item);
      if (!obj) continue;
      const name = asStr(obj['name']) ?? asStr(obj['room']);
      if (!name) continue;
      const existing = this.roomsMap.get(name);
      const hasExplicitMembers = Array.isArray(obj['members']);
      const rawMembers = hasExplicitMembers ? (obj['members'] as unknown[]) : [];
      const members: readonly RoomMember[] = hasExplicitMembers
        ? this.normalizeRoomMembers(rawMembers)
        : (existing?.members ?? []);
      const membersKnown = hasExplicitMembers || Boolean(existing?.membersKnown);

      this.roomsMap.set(name, {
        name,
        owner: asStr(obj['owner']) ?? existing?.owner ?? '',
        purpose: asStr(obj['purpose']) ?? existing?.purpose ?? null,
        isPrivate: typeof obj['private'] === 'boolean' ? obj['private'] : (existing?.isPrivate ?? false),
        state: obj['state'] === 'archived' ? 'archived' : 'open',
        archivedAt: asStr(obj['archived_at']) ?? existing?.archivedAt ?? null,
        refs: Array.isArray(obj['refs'])
          ? obj['refs'].filter((r): r is string => typeof r === 'string')
          : (existing?.refs ?? []),
        membersKnown,
        members,
        viewers: existing?.viewers ?? [],
      });
    }
  }

  private normalizeRoomMembers(raw: unknown): RoomMember[] {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['members']);
    const out: RoomMember[] = [];
    for (const m of list) {
      if (typeof m === 'string') {
        const id = this.findIdentity(m);
        out.push({ address: m, actorKind: id?.actorKind ?? 'agent', status: 'member', at: null });
        continue;
      }
      const mo = asObj(m);
      const addr = asStr(mo?.['address'] ?? mo?.['agent'] ?? mo?.['id']);
      if (!addr) continue;
      const id = this.findIdentity(addr);
      out.push({
        address: addr,
        actorKind: mo?.['actor_kind'] === 'operator' ? 'operator' : (id?.actorKind ?? 'agent'),
        status: asStr(mo?.['status']) ?? 'member',
        at: asStr(mo?.['at'] ?? mo?.['joined_at']),
      });
    }
    return out;
  }

  private mergeEnvelopes(raw: unknown): void {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['messages'] ?? asObj(raw)?.['envelopes']);
    this.admitted.clear();
    let seqCounter = this.envelopesMap.size;
    for (const item of list) {
      const obj = asObj(item);
      if (!obj) continue;
      const env = this.normalizeEnvelope(obj, ++seqCounter, asStr(obj['ts']) ?? new Date().toISOString());
      if (env && (roomAudience(env) || env.to === this.statusSummary.identity)) {
        if(roomAudience(env) && env.signatureState==='verified' && !env.held && !env.handled && env.body) this.admitted.add(env.id);
        this.admitMailbox(env);
      }
    }
    this.trimEnvelopes();
  }

  private admitMailbox(env: EnvelopeRecord): void {
    const existing = this.envelopesMap.get(env.id);
    if (existing && this.verifiedTapIds.has(env.id)) {
      this.envelopesMap.set(env.id, this.withDisposition(existing, env));
      return;
    }
    this.envelopesMap.set(env.id, existing ? { ...env, seq: existing.seq } : env);
  }

  // Keep the verified projection intact. A matching id alone cannot authorize
  // a body, sender, attention reference, or local mailbox disposition.
  private withDisposition(tap: EnvelopeRecord, local: EnvelopeRecord): EnvelopeRecord {
    if (tap.from !== local.from || tap.to !== local.to || tap.room !== local.room ||
      tap.ts !== local.ts || tap.thread !== local.thread || tap.replyTo !== local.replyTo ||
      tap.subject !== local.subject || tap.body !== local.body || tap.marker !== local.marker ||
      tap.needs !== local.needs || tap.ttl !== local.ttl || !isDeepStrictEqual(tap.refs, local.refs) ||
      !isDeepStrictEqual(tap.fields, local.fields) || !isDeepStrictEqual(tap.protocol, local.protocol) ||
      !isDeepStrictEqual(tap.via, local.via)) return tap;
    return {
      ...tap, handled: local.handled, held: local.held,
      ...(local.submitted || tap.submitted ? { submitted: true } : {}),
      ...(local.mentioned ? { mentioned: true } : {}),
    };
  }

  private normalizeEnvelope(raw: RawObj, seq: number, fallbackTs: string, wiretapVerified?: boolean): EnvelopeRecord | null {
    const id = asStr(raw['id']);
    if (!id) return null;
    const from = asStr(raw['from']) ?? 'unknown';
    const matched = this.findIdentity(from);
    const actorKind =
      raw['actor_kind'] === 'operator' || raw['kind'] === 'person' || matched?.actorKind === 'operator'
        ? 'operator'
        : 'agent';
    const operator = this.normalizeOperator(raw['operator']) ?? matched?.operator ?? null;
    const sessionAuth = asObj(raw['session_auth']);
    const hasSig = Boolean(sessionAuth && asStr(sessionAuth['sig']));
    const explicitVerified = wiretapVerified ?? (
      raw['signature_verified'] === true ||
      sessionAuth?.['verified'] === true ||
      asObj(raw['verification'])?.['valid'] === true);
    const signatureState = explicitVerified ? 'verified' : hasSig ? 'signed' : 'none';

    const ts = asStr(raw['ts']) ?? fallbackTs;
    const ttl = typeof raw['ttl'] === 'number' && Number.isFinite(raw['ttl']) ? raw['ttl'] : null;
    let expiresAt: string | null = null;
    if (ttl !== null) {
      const parsedMs = Date.parse(ts);
      if (Number.isFinite(parsedMs)) {
        const expires = new Date(parsedMs + ttl * 1000);
        if (Number.isFinite(expires.getTime())) expiresAt = expires.toISOString();
      }
    }

    const protoObj = asObj(raw['protocol']);
    const protocol = protoObj
      ? {
          id: asStr(protoObj['id']) ?? 'agent-bus',
          sequence: asNum(protoObj['sequence']),
          revision: asStr(protoObj['revision']) ?? '',
        }
      : null;

    const rawFields = asObj(raw['fields']);
    const fields: Record<string, string> = {};
    if (rawFields) {
      for (const [k, v] of Object.entries(rawFields)) {
        fields[k] = scrubText(v);
      }
    }

    const needsRaw = asStr(raw['needs']);
    const needs: EnvelopeNeeds = needsRaw === 'answer' || needsRaw === 'ack' ? needsRaw : 'none';

    const refs = asArr(raw['refs']).filter((r): r is string => typeof r === 'string').map((r) => scrubText(r));
    const room = asStr(raw['room']);
    const to = asStr(raw['to']) ?? '';
    const attention = roomAudience({ room, to }) && signatureState !== 'none' ? readAttention(refs, from, needs) : null;
    return {
      id,
      seq,
      ts,
      from,
      fromAlias: matched?.alias ?? from,
      actorKind,
      operator,
      signatureState,
      to,
      room,
      thread: asStr(raw['thread']),
      marker: asStr(raw['marker']) ?? 'NOTE',
      subject: scrubText(asStr(raw['subject']) ?? ''),
      body: scrubText(typeof raw['body'] === 'string' ? raw['body'] : ''),
      needs,
      replyTo: asStr(raw['reply_to']),
      refs,
      ...(attention ? {
        ...attention,
        mentioned: wiretapVerified === undefined && explicitVerified && raw['mentioned'] === true,
      } : {}),
      ttl,
      expiresAt,
      via: asArr(raw['via']).filter((v): v is string => typeof v === 'string'),
      protocol,
      fields,
      handled: wiretapVerified === undefined && Boolean(raw['handled']),
      held: wiretapVerified === undefined && Boolean(raw['held']),
      timedOut: false,
    };
  }

  private extractIdList(raw: unknown, key: string): string[] {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.[key]);
    const out: string[] = [];
    for (const item of list) {
      const obj = asObj(item);
      const id = asStr(obj?.['id'] ?? obj?.['envelope_id'] ?? asObj(obj?.['envelope'])?.['id']);
      if (id) out.push(id);
    }
    return out;
  }

  private normalizeRecords(raw: unknown): BusRecordItem[] {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['records']);
    const out: BusRecordItem[] = [];
    for (const item of list) {
      const obj = asObj(item);
      if (!obj) continue;
      const envObj = asObj(obj['envelope']);
      const id = asStr(obj['id']) ?? asStr(envObj?.['id']);
      if (!id) continue;
      const stateRaw = asStr(obj['state']) ?? 'pending';
      const state: RecordState =
        stateRaw === 'claimed' || stateRaw === 'done' || stateRaw === 'failed' || stateRaw === 'skipped'
          ? stateRaw
          : 'pending';
      const rawRefs = Array.isArray(obj['refs']) ? obj['refs'] : asArr(envObj?.['refs']);
      const targetObj = asObj(obj['target']);
      const rawTargetIssue = asStr(targetObj?.['issue']) ?? (targetObj ? null : asStr(obj['target']));
      const rawTargetFrom = asStr(targetObj?.['from']);
      const rawSubject = asStr(obj['subject']) ?? asStr(envObj?.['subject']);
      const marker = (asStr(obj['marker']) ?? asStr(envObj?.['marker']) ?? 'RECORD').toUpperCase();
      out.push({
        id,
        marker,
        subject: rawSubject ? scrubText(rawSubject) : null,
        from: asStr(obj['from']) ?? asStr(envObj?.['from']),
        targetIssue: rawTargetIssue ? scrubText(rawTargetIssue) : null,
        targetFrom: rawTargetFrom ? scrubText(rawTargetFrom) : null,
        state,
        claimedBy: asStr(obj['claimed_by'] ?? obj['claimer']),
        leaseUntil: asStr(obj['lease_until']),
        updatedAt: asStr(obj['done_at'] ?? obj['updated_at'] ?? obj['claimed_at'] ?? obj['created_at']),
        refs: rawRefs.filter((r): r is string => typeof r === 'string').map((r) => scrubText(r)),
        attempts: asNum(obj['attempts']),
        lastError: asStr(obj['last_error'] ?? obj['error']) ? scrubText(obj['last_error'] ?? obj['error']) : null,
      });
    }
    return out;
  }

  private normalizeProtocolHead(raw: unknown): ProtocolHead | null {
    const obj = asObj(raw);
    const sequence = protocolSequence(obj?.['sequence']);
    if (!obj || sequence === null) return null;
    const bundle = asObj(obj['bundle']) ?? obj;
    const rulesObj = asObj(bundle['rules']) ?? {};
    const rules: ProtocolRuleItem[] = [];
    const markers: string[] = [];
    for (const [marker, ruleVal] of Object.entries(rulesObj)) {
      markers.push(marker);
      const rObj = asObj(ruleVal);
      const summary =
        asStr(rObj?.['summary'] ?? rObj?.['description']) ??
        (rObj ? Object.keys(rObj).join(', ') : scrubText(ruleVal));
      rules.push({ marker, summary: scrubText(summary || 'No rule summary') });
    }
    return {
      id: asStr(bundle['id']) ?? 'agent-bus',
      title: asStr(bundle['title']) ?? 'Active protocol',
      revision: asStr(obj['revision']) ?? '',
      sequence,
      activatedAt: asStr(obj['at']),
      source: asStr(obj['source']) ?? 'builtin',
      markers: markers.length > 0 ? markers : ['PROGRESS', 'QUESTION', 'ANSWER', 'HANDOFF', 'BLOCKED', 'ACK'],
      rules,
    };
  }

  private normalizeProtocolVersions(raw: unknown, activeSeq: number | null): ProtocolVersion[] {
    const list = Array.isArray(raw) ? raw : asArr(asObj(raw)?.['versions']);
    return list
      .map((item): ProtocolVersion | null => {
        const obj = asObj(item);
        if (!obj) return null;
        const seq = protocolSequence(obj['sequence']);
        if (seq === null) return null;
        return {
          sequence: seq,
          revision: asStr(obj['revision']) ?? '',
          publishedBy: asStr(obj['actor'] ?? obj['published_by']),
          at: asStr(obj['at']),
          state: seq === activeSeq ? 'active' : 'superseded',
        };
      })
      .filter((v): v is ProtocolVersion => v !== null)
      .sort((a, b) => b.sequence - a.sequence);
  }

  private normalizeProtocolAdoption(raw: unknown): ProtocolAdoptionRow[] {
    const status = asObj(raw);
    const observations = (items: unknown): ProtocolObservation[] => {
      const entries: ProtocolObservation[] = [];
      for (const item of asArr(items)) {
        const wrapper = asObj(item);
        const row = asObj(wrapper?.['data']) ?? wrapper;
        if (!row) continue;
        const identity = asStr(row['session'] ?? row['address'] ?? row['identity'] ?? row['agent']);
        if (!identity) continue;
        const sequence = protocolSequence(row['sequence']);
        const status = asStr(row['status']);
        entries.push({
          identity,
          sequence,
          revision: asStr(row['last_revision'] ?? row['revision']),
          status,
          at: asStr(row['at']),
          malformed: (row['sequence'] != null && sequence === null) || (row['status'] != null && status === null),
        });
      }
      return entries;
    };
    return adoptionRows({
      head: this.protocolHead,
      versions: this.protocolVersions,
      coverage: observations(status?.['coverage']),
      receipts: observations(Array.isArray(raw) ? raw : status?.['agents'] ?? status?.['identities']),
    });
  }

  private normalizeSupervisorStatus(raw: unknown): {
    readonly nodes: SupervisorNodeRecord[];
    readonly buckets: NatsBucket[];
    readonly extMap: RawObj | null;
  } {
    const obj = asObj(raw);
    if (!obj) return { nodes: [], buckets: [], extMap: null };

    const nodes: SupervisorNodeRecord[] = [];
    for (const item of asArr(obj['nodes'])) {
      const n = asObj(item);
      const supervisorId = asStr(n?.['supervisor_id']);
      if (!n || !supervisorId) continue;
      const runtimes: string[] = [];
      for (const capItem of asArr(n['capabilities'])) {
        const cap = asObj(capItem);
        if (!cap || cap['available'] !== true) continue;
        const rt = asStr(cap['runtime']) ?? asStr(cap['driver']);
        if (!rt) continue;
        const ver = asStr(cap['version']);
        runtimes.push(ver ? `${rt} ${ver}` : rt);
      }
      const activeLeases = asArr(n['active_leases']).filter((l): l is string => typeof l === 'string' && l.trim().length > 0);
      nodes.push({
        supervisorId,
        version: asStr(n['version']) ?? '',
        runtimes,
        activeLeases,
        updatedAt: asStr(n['updated_at']),
      });
    }
    nodes.sort((a, b) => a.supervisorId.localeCompare(b.supervisorId));

    const buckets: NatsBucket[] = [];
    const rawBuckets = asObj(obj['buckets']);
    if (rawBuckets) {
      for (const [key, val] of Object.entries(rawBuckets)) {
        const bucketName = asStr(val);
        if (!bucketName) continue;
        buckets.push({
          name: bucketName,
          kind: EXTENSION_BUCKET_LABELS[key] ?? `extensions-${key}`,
        });
      }
    }

    const extMap = asObj(obj['extensions']);
    return { nodes, buckets, extMap };
  }

  private normalizeExtensions(raw: unknown, supervisorExtMap: RawObj | null = null): ExtensionRecord[] {
    const byName = new Map<string, RawObj>();
    const addEntry = (name: string, obj: RawObj): void => {
      const prev = byName.get(name);
      byName.set(name, prev ? { ...prev, ...obj } : { ...obj });
    };

    if (Array.isArray(raw)) {
      for (const item of raw) {
        const obj = asObj(item);
        const name = asStr(obj?.['name']);
        if (obj && name) addEntry(name, obj);
      }
    } else if (raw) {
      const obj = asObj(raw);
      const nested = asObj(obj?.['extensions']) ?? obj;
      if (nested) {
        for (const [k, v] of Object.entries(nested)) {
          const vObj = asObj(v);
          if (vObj) addEntry(k, vObj);
        }
      }
    }

    if (supervisorExtMap) {
      for (const [k, v] of Object.entries(supervisorExtMap)) {
        const vObj = asObj(v);
        if (vObj) addEntry(k, vObj);
      }
    }

    // Bridge boundary: drop data_dir, install_dir, and env_vars completely — never exposed to the client.
    return [...byName.entries()]
      .sort(([a], [b]) => a.localeCompare(b))
      .map(([name, obj]) => {
        const fsmState = parseFsmState(obj['fsm_state']);
        const paused = Boolean(obj['paused']);
        const failing = Boolean(obj['failing']) || obj['healthy'] === false || Boolean(obj['last_error']);
        const state: ExtensionState = fsmState ?? (paused ? 'paused' : failing ? 'failing' : 'running');

        const cpObj = asObj(obj['checkpoint']);
        const hasLastSeq = typeof obj['last_seq'] === 'number' && Number.isFinite(obj['last_seq']);
        const checkpoint = hasLastSeq
          ? Number(obj['last_seq'])
          : asNum(cpObj?.['seq'] ?? obj['checkpoint'] ?? obj['sequence']);

        const rawHead = obj['head'] ?? obj['stream_head'];
        const hasHead = typeof rawHead === 'number' && Number.isFinite(rawHead);
        const lag = hasHead ? Math.max(0, Number(rawHead) - checkpoint) : null;

        const supervisorId = asStr(obj['supervisor_id']);
        const repository = asStr(obj['repository']);
        const installed = Boolean(obj['installed']) || obj['storage'] === 'nats-jetstream' || Boolean(repository);
        const supervised = Boolean(fsmState || supervisorId || (supervisorExtMap && name in supervisorExtMap));
        const lastErrorRaw = asStr(obj['last_error']);

        return {
          name,
          type: asStr(obj['type']) ?? 'extension',
          runtime: asStr(obj['runtime']),
          driver: asStr(obj['driver']),
          mode: asStr(obj['mode']) ?? 'observe',
          state,
          supervised,
          installed,
          enabled: obj['enabled'] === false ? false : true,
          version: asStr(obj['version']),
          releaseTag: asStr(obj['release_tag']),
          repository,
          supervisorId,
          rooms: asArr(obj['rooms']).filter((r): r is string => typeof r === 'string' && r.trim().length > 0),
          markers: asArr(obj['markers']).filter((m): m is string => typeof m === 'string' && m.trim().length > 0),
          restartsTotal: asNum(obj['restarts_total']),
          consecutiveFailures: asNum(obj['consecutive_failures']),
          nextRetryAt: asStr(obj['next_retry_at']),
          lastError: lastErrorRaw ? scrubLogLine(lastErrorRaw) : null,
          checkpoint,
          lag,
          dlqCount: asNum(obj['dlq_count'] ?? obj['dlq']),
        };
      });
  }

  private normalizeEnrollPending(raw: unknown): EnrollRequest[] {
    const obj = asObj(raw);
    const list = Array.isArray(raw)
      ? raw
      : [
          ...asArr(obj?.['incoming']),
          ...asArr(obj?.['pending']),
          ...asArr(obj?.['requests']),
          ...asArr(obj?.['local']),
        ];
    const seen = new Set<string>();
    const out: EnrollRequest[] = [];
    for (const item of list) {
      const rec = asObj(item);
      if (!rec) continue;
      if (rec['granted'] === true) continue;
      const id = asStr(rec['id'] ?? rec['request_id']);
      if (!id || seen.has(id)) continue;
      seen.add(id);
      out.push({
        id,
        requester: asStr(rec['requester'] ?? rec['agent'] ?? rec['from']) ?? 'unknown',
        host: asStr(rec['host']),
        fingerprint: asStr(rec['fingerprint'] ?? rec['words']) ?? '',
        adapters: asArr(rec['adapters']).filter((a): a is string => typeof a === 'string' && a.trim().length > 0),
        requestedAt: asStr(rec['requested_at'] ?? rec['created_at'] ?? rec['ts']),
        expiresAt: asStr(rec['expires_at']),
      });
    }
    return out;
  }

  private normalizeEnrollAuto(raw: unknown): EnrollAutoStatus {
    const obj = asObj(raw);
    if (!obj) return { state: 'off', ruleCount: 0 };
    const rules = asArr(obj['rules']);
    const ruleCount = rules.length;
    if (obj['env_off'] === true) {
      return { state: 'env_off', ruleCount };
    }
    if (obj['paused'] === true) {
      return { state: 'paused', ruleCount };
    }
    if (ruleCount > 0 || obj['enabled'] === true) {
      return { state: 'on', ruleCount };
    }
    return { state: 'off', ruleCount: 0 };
  }

  private normalizeServiceStatus(raw: unknown): ServiceStatus {
    const obj = asObj(raw);
    if (!obj) {
      return { state: 'unknown', startedAt: null, uptime: null, healthy: false, supervisorId: null, failedExtensions: [] };
    }
    const rawStarted = asStr(obj['started_at']);
    const rawUptime = asStr(obj['uptime']);
    const uptimeIsIso = rawUptime !== null && /^\d{4}-\d{2}-\d{2}T/.test(rawUptime);
    const failedObj = asObj(obj['failed_extensions']);
    const failedExtensions: FailedExtensionRecord[] = [];
    if (failedObj) {
      for (const [name, reason] of Object.entries(failedObj).sort(([a], [b]) => a.localeCompare(b))) {
        const cleanName = name.trim();
        if (!cleanName) continue;
        failedExtensions.push({
          name: cleanName,
          reason: scrubLogLine(reason),
        });
      }
    }
    return {
      state: asStr(obj['effective_status'] ?? obj['status']) ?? (obj['running'] ? 'running' : 'stopped'),
      startedAt: rawStarted ?? (uptimeIsIso ? rawUptime : null),
      uptime: uptimeIsIso ? null : rawUptime,
      healthy: Boolean(obj['healthy']),
      supervisorId: asStr(obj['supervisor_id']),
      failedExtensions,
    };
  }

  private normalizeUpdateStatus(raw: unknown): UpdateStatus {
    const obj = asObj(raw);
    if (!obj) return { currentVersion: null, latestVersion: null, updateAvailable: false };
    const currentVersion = asStr(obj['version']);
    const latestVersion = asStr(obj['latest_version'] ?? obj['staged_version']);
    const updateAvailable =
      Boolean(obj['update_available']) ||
      Boolean(latestVersion && currentVersion && latestVersion !== currentVersion);
    return {
      currentVersion,
      latestVersion,
      updateAvailable,
    };
  }

  private normalizeDoctor(raw: unknown): DoctorReport {
    const obj = asObj(raw) ?? {};
    const checks: DoctorCheck[] = [];
    for (const item of asArr(obj['checks'])) {
      const c = asObj(item);
      if (!c) continue;
      const lvl = asStr(c['level']);
      const level: DoctorLevel = lvl === 'fail' ? 'fail' : lvl === 'warn' ? 'warn' : 'ok';
      checks.push({
        id: asStr(c['id']) ?? 'check',
        level,
        detail: scrubText(asStr(c['text'] ?? c['detail']) ?? ''),
        fix: asStr(c['fix']) ? scrubText(c['fix']) : null,
      });
    }
    return {
      ranAt: new Date().toISOString(),
      ok: asNum(obj['ok']),
      warn: asNum(obj['warn']),
      fail: asNum(obj['fail']),
      checks,
    };
  }

  private normalizeConfigExplain(raw: unknown): ConfigExplainRow[] {
    const obj = asObj(raw) ?? {};
    const effective = asObj(obj['effective']) ?? obj;
    const provenance = asObj(obj['provenance']) ?? asObj(obj['sources']) ?? {};
    const rows: ConfigExplainRow[] = [];

    const resolveSource = (key: string): string => {
      let cur = key;
      while (cur) {
        const hit = asStr(provenance[cur]);
        if (hit) return scrubFilePath(hit);
        const dot = cur.lastIndexOf('.');
        if (dot <= 0) break;
        cur = cur.slice(0, dot);
      }
      return 'built-in';
    };

    const walk = (prefix: string, val: unknown): void => {
      if (val !== null && typeof val === 'object' && !Array.isArray(val)) {
        for (const [k, v] of Object.entries(val as RawObj)) {
          const next = prefix ? `${prefix}.${k}` : k;
          walk(next, v);
        }
        return;
      }
      const scrubbed = scrubValue(val, prefix);
      const formatted =
        typeof scrubbed === 'string'
          ? scrubFilePath(scrubbed)
          : JSON.stringify(scrubbed);
      rows.push({
        key: prefix,
        value: formatted,
        source: resolveSource(prefix),
      });
    };

    walk('', effective);
    return rows;
  }

  private normalizeNatsTopology(raw: unknown): NatsTopology {
    const obj = asObj(raw) ?? {};
    const ns = asStr(obj['namespace']) ?? this.busNamespace;
    const stream = asStr(obj['stream']) ?? this.busStream ?? (this.statusSummary.busMode === 'nats' ? `ABUS_${ns}` : null);
    let buckets: NatsBucket[] = asArr(obj['buckets'])
      .map((b): NatsBucket | null => {
        if (typeof b === 'string') return { name: b, kind: 'kv' };
        const bo = asObj(b);
        const name = asStr(bo?.['name']);
        if (!name) return null;
        return { name, kind: asStr(bo?.['kind']) ?? 'kv' };
      })
      .filter((b): b is NatsBucket => b !== null);

    if (buckets.length === 0 && this.statusSummary.busMode === 'nats') {
      buckets = [
        { name: `ABDIR_${ns}`, kind: 'directory' },
        { name: `ABPROTO_${ns}`, kind: 'protocol' },
        { name: `ABROOM_${ns}`, kind: 'rooms' },
        { name: `ABREC_${ns}`, kind: 'records' },
        { name: `ABNONCE_${ns}`, kind: 'nonces' },
      ];
    }

    // Append ABEXT_* buckets ONLY when actually reported by the server's supervisor snapshot.
    if (this.extensionBuckets.length > 0) {
      const seen = new Set(buckets.map((b) => b.name));
      for (const b of this.extensionBuckets) {
        if (!seen.has(b.name)) {
          seen.add(b.name);
          buckets.push(b);
        }
      }
    }

    const grants: NatsGrant[] = [];
    const extractAllow = (v: unknown): unknown[] =>
      Array.isArray(v) ? v : asArr(asObj(v)?.['allow']);
    const pub = extractAllow(obj['publish'] ?? asObj(obj['permissions'])?.['publish']);
    const sub = extractAllow(obj['subscribe'] ?? asObj(obj['permissions'])?.['subscribe']);
    const bySubj = new Map<string, { publish: boolean; subscribe: boolean }>();

    for (const s of pub) {
      if (typeof s === 'string') {
        const cur = bySubj.get(s) ?? { publish: false, subscribe: false };
        cur.publish = true;
        bySubj.set(s, cur);
      }
    }
    for (const s of sub) {
      if (typeof s === 'string') {
        const cur = bySubj.get(s) ?? { publish: false, subscribe: false };
        cur.subscribe = true;
        bySubj.set(s, cur);
      }
    }
    for (const item of asArr(obj['grants'])) {
      const go = asObj(item);
      const subj = asStr(go?.['subject']);
      if (!subj) continue;
      bySubj.set(subj, { publish: Boolean(go?.['publish']), subscribe: Boolean(go?.['subscribe']) });
    }
    for (const [subject, flags] of bySubj) {
      grants.push({
        subject,
        publish: flags.publish,
        subscribe: flags.subscribe,
        broad: subject.endsWith('>'),
      });
    }

    return { stream, buckets, grants };
  }
}
