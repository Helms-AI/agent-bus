import { namespaceHref } from './namespaces';
import { roomAudience } from '../../server/attention';
import type {
  BusRecordItem,
  AdapterState,
  AvatarHost,
  AppRoute,
  EnvelopeRecord,
  ExtensionRecord,
  ExtensionState,
  IdentityRecord,
  LightState,
  NavTab,
  OperatorAttribution,
  PriorityClass,
  RoomMember,
  RoomRecord,
  SelectionTarget,
  TraceScope,
  UiMode,
  UiSnapshot,
} from './types';

const CONTROL_MARKERS = new Set([
  'BLOCKED',
  'TIMEOUT',
  'ROOM-ARCHIVED',
  'PROTOCOL-BARRIER',
  'ENROLL-REQUEST',
  'ENROLL-GRANT',
]);

const ACTIONABLE_MARKERS = new Set([
  'QUESTION',
  'HANDOFF',
  'INVITE',
  'DO',
  'ASK',
  'TRIAGE-PROPOSAL',
  'TRIAGE-DECISION',
  'VERIFY-REQUEST',
]);

const BUS_VIEWS: readonly NavTab[] = ['agents', 'records', 'protocol', 'extensions', 'enrollment', 'health'];

export function priorityOf(env: Pick<EnvelopeRecord, 'marker' | 'needs' | 'timedOut'>): PriorityClass {
  if (env.timedOut || CONTROL_MARKERS.has(env.marker)) return 'control';
  if (env.needs !== 'none' || ACTIONABLE_MARKERS.has(env.marker)) return 'actionable';
  return 'info';
}

export function unreadPriorityCount(envelopes: readonly EnvelopeRecord[]): number {
  let count = 0;
  for (const env of envelopes) {
    if (!env.handled && priorityOf(env) !== 'info') {
      count += 1;
    }
  }
  return count;
}

export function unreadRoomCount(envelopes: readonly EnvelopeRecord[], roomName: string): number {
  let count = 0;
  for (const env of envelopes) {
    if (roomAudience(env) === roomName && !env.handled) count += 1;
  }
  return count;
}

const ATTENTION_EXTENSION_STATES: ReadonlySet<ExtensionState> = new Set([
  'degraded',
  'backoff',
  'quarantined',
  'unsupported',
  'failing',
]);

const INTEGRITY_REASON_RE =
  /(?:^|[^a-z0-9])(digest|sha256|sha-256|checksum|signature|sig|integrity|tamper|hash|mismatch|verify|verification|manifest)(?:$|[^a-z0-9])/i;

export function extensionNeedsAttention(ext: Pick<ExtensionRecord, 'state' | 'dlqCount'>): boolean {
  return ATTENTION_EXTENSION_STATES.has(ext.state) || ext.dlqCount > 0;
}

export function extensionAttentionCount(snapshot: Pick<UiSnapshot, 'extensions'> | null): number {
  if (!snapshot) return 0;
  return snapshot.extensions.filter(extensionNeedsAttention).length;
}

export function extensionMatchesFilter(
  ext: Pick<ExtensionRecord, 'state' | 'dlqCount'>,
  filter: string,
): boolean {
  if (!filter) return true;
  if (filter === 'attention') return extensionNeedsAttention(ext);
  if (filter === 'paused') return ext.state === 'paused' || ext.state === 'stopped';
  if (filter === 'ready') return !extensionNeedsAttention(ext) && (ext.state === 'ready' || ext.state === 'running');
  return ext.state === filter;
}

export function canUnquarantineInUi(reason: string | null | undefined): boolean {
  const trimmed = reason?.trim() ?? '';
  if (!trimmed) return false;
  return !INTEGRITY_REASON_RE.test(trimmed);
}

export interface ExtensionActionFlags {
  readonly canPause: boolean;
  readonly canResume: boolean;
  readonly canRestart: boolean;
  readonly showUnquarantine: boolean;
}

export function allowedExtensionActions(
  ext: Pick<ExtensionRecord, 'state' | 'supervised' | 'enabled'>,
): ExtensionActionFlags {
  switch (ext.state) {
    case 'ready':
    case 'degraded':
    case 'running':
    case 'failing':
    case 'idle':
      return {
        canPause: true,
        canResume: false,
        canRestart: ext.supervised && ext.enabled,
        showUnquarantine: false,
      };
    case 'backoff':
      return {
        canPause: true,
        canResume: false,
        canRestart: false,
        showUnquarantine: false,
      };
    case 'paused':
      return {
        canPause: false,
        canResume: true,
        canRestart: false,
        showUnquarantine: false,
      };
    case 'quarantined':
      return {
        canPause: false,
        canResume: false,
        canRestart: false,
        showUnquarantine: true,
      };
    case 'stopped':
    case 'unsupported':
    case 'discovered':
    case 'hydrating':
    case 'verifying':
    case 'starting':
    case 'handshaking':
    case 'draining':
    default:
      return {
        canPause: false,
        canResume: false,
        canRestart: false,
        showUnquarantine: false,
      };
  }
}

export function isOwnMailboxEnvelope(
  env: Pick<EnvelopeRecord, 'to' | 'room'>,
  mode: UiMode,
  selfIdentity: string | null,
  operator: { readonly handle: string } | null,
): boolean {
  return mode === 'operator' && operator !== null && Boolean(selfIdentity) &&
    !roomAudience(env) && env.to === selfIdentity;
}

export interface ActorDisplayInput {
  readonly address: string;
  readonly actorKind: 'operator' | 'agent';
  readonly operator?: OperatorAttribution | null;
  readonly alias?: string | null;
  readonly agentName?: string | null;
}

export function baseActorLabel(input: ActorDisplayInput): string {
  if (input.actorKind === 'operator' && input.operator?.handle) {
    return `@${input.operator.handle}`;
  }
  const alias = input.alias?.trim();
  if (alias && alias !== input.address) return alias;
  const agent = input.agentName?.trim();
  if (agent) return agent;
  return alias || input.address;
}

/**
 * G3: Build collision-aware display labels for any visible set of actors.
 * Operators render as @handle; agents render as alias > agentName > address.
 * A 4-char suffix from the address is appended ONLY when two visible actors
 * share the same base label.
 */
export function buildActorDisplayMap(
  actors: readonly ActorDisplayInput[],
): ReadonlyMap<string, string> {
  const uniqueByAddr = new Map<string, ActorDisplayInput>();
  for (const a of actors) {
    if (!uniqueByAddr.has(a.address)) uniqueByAddr.set(a.address, a);
  }
  const labelCounts = new Map<string, number>();
  for (const a of uniqueByAddr.values()) {
    const base = baseActorLabel(a);
    labelCounts.set(base, (labelCounts.get(base) ?? 0) + 1);
  }
  const out = new Map<string, string>();
  for (const [addr, a] of uniqueByAddr) {
    const base = baseActorLabel(a);
    const collided = (labelCounts.get(base) ?? 0) > 1;
    if (collided && addr.length >= 4) {
      out.set(addr, `${base} ${addr.slice(-4)}`);
    } else {
      out.set(addr, base);
    }
  }
  return out;
}

export interface ResolvedActor {
  readonly address: string;
  readonly displayName: string;
  readonly actorKind: 'operator' | 'agent';
  readonly operator: OperatorAttribution | null;
  /** The harness id from the roster, or null when the roster does not name this address. */
  readonly host: string | null;
  /** True only when the roster names this exact identity with an active lease. */
  readonly leaseActive: boolean;
}

/**
 * Shared G3/H2 actor resolver: resolves any list of raw addresses against known
 * identities into collision-aware display labels, tones, and operator metadata.
 */
export function resolveActors(
  addresses: readonly string[],
  identities: readonly IdentityRecord[],
): ReadonlyMap<string, ResolvedActor> {
  const idByAddr = new Map(identities.map((i) => [i.address, i]));
  const uniqueAddrs: string[] = [];
  const seen = new Set<string>();
  for (const addr of addresses) {
    if (addr && !seen.has(addr)) {
      seen.add(addr);
      uniqueAddrs.push(addr);
    }
  }
  const inputs: ActorDisplayInput[] = uniqueAddrs.map((address) => {
    const id = idByAddr.get(address);
    return {
      address,
      actorKind: id?.actorKind ?? 'agent',
      operator: id?.operator ?? null,
      alias: id?.alias ?? null,
      agentName: id?.agentName ?? null,
    };
  });
  const labels = buildActorDisplayMap(inputs);
  const out = new Map<string, ResolvedActor>();
  for (const input of inputs) {
    out.set(input.address, {
      address: input.address,
      displayName: labels.get(input.address) ?? input.address,
      actorKind: input.actorKind,
      operator: input.operator ?? null,
      host: idByAddr.get(input.address)?.host ?? null,
      leaseActive: idByAddr.get(input.address)?.active ?? false,
    });
  }
  return out;
}

export function formatPeerFacts(identity: IdentityRecord | null): string | null {
  if (!identity) return null;
  const who =
    identity.actorKind === 'operator' && identity.operator
      ? `operator @${identity.operator.handle}`
      : identity.actorKind;
  if (identity.active) {
    const until = formatAbsoluteTime(identity.leaseUntil);
    return until ? `${who}, lease active until ${until}` : `${who}, lease active`;
  }
  return `${who}, lease expired`;
}

export function sortRoomsByActivity(
  rooms: readonly RoomRecord[],
  envelopes: readonly EnvelopeRecord[],
): readonly RoomRecord[] {
  const lastByRoom = new Map<string, string>();
  for (const env of envelopes) {
    const room = roomAudience(env);
    if (!room) continue;
    const prev = lastByRoom.get(room);
    if (!prev || env.ts > prev) {
      lastByRoom.set(room, env.ts);
    }
  }
  return [...rooms].sort((a, b) => {
    const aTs = lastByRoom.get(a.name) ?? a.archivedAt ?? '';
    const bTs = lastByRoom.get(b.name) ?? b.archivedAt ?? '';
    if (aTs !== bTs) return bTs.localeCompare(aTs);
    return a.name.localeCompare(b.name);
  });
}

export interface DirectPeer {
  readonly peer: string;
  readonly label: string;
  readonly unread: number;
  readonly lastTs: string;
}

export function directPeers(
  envelopes: readonly EnvelopeRecord[],
  identities: readonly IdentityRecord[] = [],
  self: string | null = null,
): readonly DirectPeer[] {
  const idByAddr = new Map(identities.map((i) => [i.address, i]));
  const counts = new Map<string, { input: ActorDisplayInput; unread: number; lastTs: string }>();

  for (const env of envelopes) {
    if (roomAudience(env)) continue;
    const addr = env.from === self ? env.to : env.from;
    const matched = idByAddr.get(addr);
    const existing = counts.get(addr);
    if (existing) {
      existing.unread += env.handled ? 0 : 1;
      if (env.ts > existing.lastTs) existing.lastTs = env.ts;
    } else {
      counts.set(addr, {
        input: {
          address: addr,
          actorKind: matched?.actorKind ?? (addr === env.from ? env.actorKind : 'agent'),
          operator: matched?.operator ?? (addr === env.from ? env.operator : null),
          alias: matched?.alias ?? (addr === env.from ? env.fromAlias : addr),
          agentName: matched?.agentName ?? null,
        },
        unread: env.handled ? 0 : 1,
        lastTs: env.ts,
      });
    }
  }

  const inputs = [...counts.values()].map((v) => v.input);
  const labels = buildActorDisplayMap(inputs);

  return [...counts.entries()]
    .map(([peer, info]) => ({
      peer,
      label: labels.get(peer) ?? peer,
      unread: info.unread,
      lastTs: info.lastTs,
    }))
    .sort((a, b) => {
      if (a.lastTs !== b.lastTs) return b.lastTs.localeCompare(a.lastTs);
      return a.label.localeCompare(b.label);
    });
}

function conversationKey(env: EnvelopeRecord): string {
  const room = roomAudience(env);
  const audience = room ? [room] : [env.from, env.to].sort();
  return JSON.stringify([...audience, env.thread]);
}

export function sameConversation(left: EnvelopeRecord, right: EnvelopeRecord): boolean {
  return conversationKey(left) === conversationKey(right);
}

export interface EnvelopeThreadGroup {
  readonly root: EnvelopeRecord;
  readonly replies: readonly EnvelopeRecord[];
  readonly parentOf: ReadonlyMap<string, string>;
}

export interface GroupThreadsOptions {
  readonly activeThread?: string | null;
  readonly chronological?: boolean;
}

/**
 * Group envelopes into 1-level flat branches anchored at each visible root:
 * 1. When `activeThread` (?thread=) is active, render flat.
 * 2. Precedence 1: follow `replyTo` up to the visible root ancestor. An envelope
 *    whose `replyTo` is absent from the current slice is an orphan and stays
 *    top-level so its jump link remains visible.
 * 3. Precedence 2: when `replyTo` is empty and `thread` is non-empty, nest under
 *    the earliest visible envelope of that `thread`.
 * Chained replies (A -> B -> C -> D) flatten under the visible root while
 * preserving each reply's direct parent id in `parentOf`.
 */
export function groupThreads(
  envelopes: readonly EnvelopeRecord[],
  options: GroupThreadsOptions = {},
): readonly EnvelopeThreadGroup[] {
  const activeThread = options.activeThread?.trim() ?? '';
  if (activeThread || options.chronological) {
    return envelopes.map((env) => ({
      root: env,
      replies: [],
      parentOf: new Map<string, string>(),
    }));
  }

  const byId = new Map<string, EnvelopeRecord>();
  const earliestByThread = new Map<string, string>();
  for (const env of envelopes) {
    byId.set(env.id, env);
    const thread = env.thread ? conversationKey(env) : '';
    if (thread && !earliestByThread.has(thread)) {
      earliestByThread.set(thread, env.id);
    }
  }

  const directParent = new Map<string, string>();
  for (const env of envelopes) {
    const replyTo = env.replyTo?.trim() ?? '';
    if (replyTo) {
      const parent = byId.get(replyTo);
      if (parent && replyTo !== env.id && sameConversation(env, parent)) {
        directParent.set(env.id, replyTo);
      }
      continue;
    }
    const thread = env.thread ? conversationKey(env) : '';
    if (thread) {
      const earliest = earliestByThread.get(thread);
      if (earliest && earliest !== env.id) {
        directParent.set(env.id, earliest);
      }
    }
  }

  const rootCache = new Map<string, string>();
  const resolveRoot = (id: string): string => {
    const cached = rootCache.get(id);
    if (cached) return cached;
    const path: string[] = [];
    const seen = new Set<string>();
    let cur = id;
    while (true) {
      seen.add(cur);
      path.push(cur);
      const next = directParent.get(cur);
      if (!next || seen.has(next)) break;
      const nextCached = rootCache.get(next);
      if (nextCached) {
        cur = nextCached;
        break;
      }
      cur = next;
    }
    for (const node of path) {
      rootCache.set(node, cur);
    }
    return cur;
  };

  const groupsByRoot = new Map<
    string,
    { root: EnvelopeRecord; replies: EnvelopeRecord[]; parentOf: Map<string, string> }
  >();
  const rootOrder: string[] = [];

  for (const env of envelopes) {
    if (resolveRoot(env.id) === env.id) {
      groupsByRoot.set(env.id, {
        root: env,
        replies: [],
        parentOf: new Map<string, string>(),
      });
      rootOrder.push(env.id);
    }
  }

  for (const env of envelopes) {
    const rootId = resolveRoot(env.id);
    if (rootId === env.id) continue;
    const group = groupsByRoot.get(rootId);
    if (!group) continue;
    group.replies.push(env);
    const direct = directParent.get(env.id);
    if (direct) {
      group.parentOf.set(env.id, direct);
    }
  }

  return rootOrder.map((id) => groupsByRoot.get(id)!);
}

export function filterEnvelopesByScope(
  envelopes: readonly EnvelopeRecord[],
  scope: TraceScope,
  openRequestIds: readonly string[],
  timeoutIds: readonly string[],
  self?: string | null,
): readonly EnvelopeRecord[] {
  if (scope.kind === 'inbox') {
    return envelopes;
  }
  if (scope.kind === 'requests') {
    const set = new Set(openRequestIds);
    const expired = new Set(timeoutIds);
    const answers = indexAnswers(envelopes);
    return envelopes.filter((e) => !expired.has(e.id) && isOpenRequest(e, set, answers) &&
      (!self || !e.responders?.length || e.from === self || remainingResponders(e, answers).includes(self)));
  }
  if (scope.kind === 'timeouts') {
    const set = new Set(timeoutIds);
    return envelopes.filter((e) => e.timedOut || set.has(e.id));
  }
  if (scope.kind === 'room') {
    return envelopes.filter((e) => roomAudience(e) === scope.name);
  }
  return envelopes.filter((e) => !roomAudience(e) && (e.from === scope.peer || e.to === scope.peer));
}

const SHORT_MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'] as const;

export function formatAbsoluteTime(iso: string | null | undefined, now: Date = new Date()): string {
  if (!iso) return '';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '';
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  if (sameDay) return `${hh}:${mm}`;
  const mon = SHORT_MONTHS[d.getMonth()] ?? '';
  return `${mon} ${d.getDate()}, ${hh}:${mm}`;
}

export function canOperatorAck(
  env: Pick<EnvelopeRecord, 'to' | 'room' | 'handled'>,
  actingOperator: { readonly handle: string } | null,
  selfIdentityAddress: string | null,
): boolean {
  return !env.handled && isOwnMailboxEnvelope(env, 'operator', selfIdentityAddress, actingOperator);
}

export function middleTruncate(value: string, max = 18): string {
  if (value.length <= max || max < 8) return value;
  const keep = Math.floor((max - 1) / 2);
  return `${value.slice(0, keep)}…${value.slice(value.length - keep)}`;
}

export interface RoomRoster {
  readonly joined: readonly RoomMember[];
  readonly invited: readonly RoomMember[];
}

/** Only confirmed memberships and outstanding invitations belong on the roster. */
export function roomRoster(room: RoomRecord): RoomRoster {
  const joined: RoomMember[] = [];
  const invited: RoomMember[] = [];
  if (room.membersKnown) {
    for (const entry of room.members) {
      if (entry.status === 'member') joined.push(entry);
      if (entry.status === 'invited') invited.push(entry);
    }
  }
  return { joined, invited };
}

export function formatRoomPresence(room: RoomRecord): string | null {
  const opViewers = room.viewers.filter((v) => v.actorKind === 'operator').length;
  const allViewers = room.viewers.length;
  let viewerPart = '';
  if (opViewers > 0) {
    viewerPart = `${opViewers} ${opViewers === 1 ? 'operator' : 'operators'} viewing`;
  } else if (allViewers > 0) {
    viewerPart = `${allViewers} ${allViewers === 1 ? 'viewer' : 'viewers'}`;
  }

  if (!room.membersKnown) {
    return viewerPart || null;
  }

  const { joined, invited } = roomRoster(room);
  const parts = [`${joined.length} ${joined.length === 1 ? 'member' : 'members'}`];
  if (invited.length) parts.push(`${invited.length} invited`);
  if (viewerPart) parts.push(viewerPart);
  return parts.join(', ');
}

export function activePausedAdapters(adapters: readonly AdapterState[]): readonly AdapterState[] {
  return adapters.filter((a) => a.paused && !a.pausedViaAll);
}

export function parseSelectionParam(raw: string | null | undefined): SelectionTarget | null {
  if (!raw) return null;
  const idx = raw.indexOf(':');
  if (idx <= 0 || idx >= raw.length - 1) return null;
  const kind = raw.slice(0, idx);
  const val = raw.slice(idx + 1);
  if (kind === 'env') return { kind: 'env', id: val };
  if (kind === 'room') return { kind: 'room', name: val };
  if (kind === 'peer') return { kind: 'peer', address: val };
  if (kind === 'record') return { kind: 'record', id: val };
  if (kind === 'extension') return { kind: 'extension', name: val };
  if (kind === 'enroll') return { kind: 'enroll', id: val };
  return null;
}

export function serializeSelectionParam(sel: SelectionTarget | null): string | null {
  if (!sel) return null;
  switch (sel.kind) {
    case 'env':
      return `env:${sel.id}`;
    case 'room':
      return `room:${sel.name}`;
    case 'peer':
      return `peer:${sel.address}`;
    case 'record':
      return `record:${sel.id}`;
    case 'extension':
      return `extension:${sel.name}`;
    case 'enroll':
      return `enroll:${sel.id}`;
  }
}

/**
 * Routes are plain paths after the hash:
 *   #/inbox  #/requests  #/timeouts  #/room/<name>  #/direct/<peer>   (the conversation)
 *   #/agents  #/records  #/protocol  #/extensions  #/enrollment  #/health   (bus views)
 * Older links (#/trace/room/<name>, #/peers, ...) still open the same place.
 */
export function parseHashRoute(hash: string): AppRoute {
  const cleaned = hash.replace(/^#\/?/, '');
  const [pathPart = '', queryPart = ''] = cleaned.split('?');
  let segments = pathPart.split('/').map((s) => {
    try {
      return decodeURIComponent(s);
    } catch {
      return s;
    }
  });
  const scoped = segments[0] === 'namespace';
  const connectionId = scoped ? segments[1] ?? '' : undefined;
  if (scoped) segments = segments.slice(2);
  segments = segments.filter(Boolean);
  if (segments[0] === 'trace') segments = segments.slice(1);
  if (segments[0] === 'peers') segments = ['agents', ...segments.slice(1)];

  const first = segments[0] ?? '';
  let tab: NavTab = 'rooms';
  let trace: TraceScope = { kind: 'inbox' };
  if ((BUS_VIEWS as readonly string[]).includes(first)) {
    tab = first as NavTab;
  } else if (first === 'room' && segments[1]) {
    trace = { kind: 'room', name: segments[1] };
  } else if (first === 'direct' && segments[1]) {
    trace = { kind: 'direct', peer: segments[1] };
  } else if (first === 'requests') {
    trace = { kind: 'requests' };
  } else if (first === 'timeouts') {
    trace = { kind: 'timeouts' };
  }

  const search = new URLSearchParams(queryPart);
  const selection = parseSelectionParam(search.get('sel'));
  const params: Record<string, string> = {};
  for (const [k, v] of search.entries()) {
    if (k !== 'sel' && v !== '') params[k] = v;
  }

  return { tab, trace, selection, params, ...(connectionId === undefined ? {} : { connectionId }) };
}

export function scopePath(scope: TraceScope): string {
  switch (scope.kind) {
    case 'room':
      return `#/room/${encodeURIComponent(scope.name)}`;
    case 'direct':
      return `#/direct/${encodeURIComponent(scope.peer)}`;
    case 'requests':
      return '#/requests';
    case 'timeouts':
      return '#/timeouts';
    case 'inbox':
    default:
      return '#/inbox';
  }
}

export function buildHashRoute(route: AppRoute): string {
  const path = route.tab === 'rooms' ? scopePath(route.trace) : `#/${route.tab}`;
  const search = new URLSearchParams();
  for (const [k, v] of Object.entries(route.params)) {
    if (v !== '') search.set(k, v);
  }
  const selStr = serializeSelectionParam(route.selection);
  if (selStr) search.set('sel', selStr);

  const qs = search.toString();
  return namespaceHref(qs ? `${path}?${qs}` : path, route.connectionId);
}

export function scopeKeyOf(scope: TraceScope): string {
  if (scope.kind === 'room') return `room:${scope.name}`;
  if (scope.kind === 'direct') return `direct:${scope.peer}`;
  return scope.kind;
}

/* ---------- actors drawn as tiles ---------- */

export function avatarHostOf(actorKind: 'operator' | 'agent', host: string | null | undefined): AvatarHost {
  if (actorKind === 'operator') return 'operator';
  const h = (host ?? '').trim().toLowerCase();
  if (h === 'claude' || h.startsWith('claude')) return 'claude';
  if (h === 'codex' || h.startsWith('codex')) return 'codex';
  if (h === 'antigravity' || h === 'gemini' || h.startsWith('gemini')) return 'antigravity';
  return 'tool';
}

const HOST_LETTERS: Readonly<Partial<Record<string, string>>> = {
  claude: 'CL',
  codex: 'CX',
  antigravity: 'AG',
  gemini: 'GE',
  cursor: 'CU',
  opencode: 'OC',
};

/** Two letters for a tile: the harness for an agent, the handle for an operator. */
export function avatarLetters(displayName: string, actorKind: 'operator' | 'agent', host: string | null | undefined): string {
  const h = (host ?? '').trim().toLowerCase();
  if (actorKind === 'agent' && HOST_LETTERS[h]) return HOST_LETTERS[h]!;
  const clean = displayName.replace(/^@/, '').replace(/[^A-Za-z0-9]/g, '');
  return (clean.slice(0, 2) || '??').toUpperCase();
}

/* ---------- plain-language hint ---------- */

/** The bus default for plain-English sentence length (internal/plainenglish DefaultMaxSentenceWords). */
export const DEFAULT_SENTENCE_WORD_LIMIT = 25;

export function longestSentenceWords(text: string): number {
  let longest = 0;
  for (const sentence of text.split(/[.!?]+(?:\s+|$)|\n+/)) {
    const words = sentence.match(/\S+/g)?.length ?? 0;
    if (words > longest) longest = words;
  }
  return longest;
}

/** Reads the configured limit from `config explain` rows when they are loaded. */
export function sentenceLimitFromConfig(rows: readonly { readonly key: string; readonly value: string }[]): number | null {
  for (const row of rows) {
    if (/max_sentence_words$/.test(row.key)) {
      const n = Number(row.value);
      if (Number.isInteger(n) && n > 0) return n;
    }
  }
  return null;
}

/* ---------- what needs a person ---------- */

export interface AttentionItem {
  readonly id: string;
  readonly tone: 'fail' | 'warn';
  readonly text: string;
  readonly href: string;
}

export function plural(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** Real counts only. Most serious first. */
export function busAttention(snapshot: UiSnapshot | null): readonly AttentionItem[] {
  if (!snapshot) return [];
  const out: AttentionItem[] = [];
  const paused = activePausedAdapters(snapshot.adapters);
  if (paused.length > 0) {
    out.push({ id: 'paused', tone: 'fail', text: `${plural(paused.length, 'adapter', 'adapters')} paused`, href: '#/health' });
  }
  const failedExt = snapshot.extensions.filter(extensionNeedsAttention).length;
  if (failedExt > 0) {
    out.push({ id: 'extensions', tone: 'fail', text: `${plural(failedExt, 'extension needs', 'extensions need')} attention`, href: '#/extensions?state=attention' });
  }
  const failedRecords = snapshot.records.filter((r) => r.state === 'failed').length;
  if (failedRecords > 0) {
    out.push({ id: 'records', tone: 'fail', text: `${plural(failedRecords, 'record', 'records')} failed`, href: '#/records?state=failed' });
  }
  if (snapshot.timeoutIds.length > 0) {
    out.push({ id: 'timeouts', tone: 'fail', text: `${plural(snapshot.timeoutIds.length, 'request', 'requests')} timed out`, href: '#/timeouts' });
  }
  if (snapshot.enrollment.pending.length > 0) {
    out.push({ id: 'enrollment', tone: 'warn', text: plural(snapshot.enrollment.pending.length, 'enrollment request', 'enrollment requests'), href: '#/enrollment' });
  }
  const requests = openRequestCount(snapshot);
  if (requests > 0) {
    out.push({ id: 'requests', tone: 'warn', text: plural(requests, 'open request', 'open requests'), href: '#/requests' });
  }
  const lagging = snapshot.protocol.adoption.filter((a) => a.lagging).length;
  if (lagging > 0) {
    out.push({ id: 'protocol', tone: 'warn', text: `${plural(lagging, 'identity lags', 'identities lag')} the protocol`, href: '#/protocol' });
  }
  return out;
}

export interface AnswerSummary {
  readonly count: number;
  readonly latestId: string;
  readonly answerIds?: readonly string[];
  readonly awaiting?: readonly string[];
}

export type AnswerIndex = ReadonlyMap<string, AnswerSummary>;

interface AnswerGroup {
  readonly ids: string[];
  readonly awaiting: Set<string> | null;
  latest: EnvelopeRecord;
}

/** The bridge orders messages chronologically. Resolve parents before scanning
 * replies so an answer delivered before its question still attaches on replay. */
export function indexAnswers(envelopes: readonly EnvelopeRecord[]): AnswerIndex {
  const questions = new Map(envelopes
    .filter((e) => e.needs === 'answer' || e.marker === 'QUESTION')
    .map((e) => [e.id, e]));
  const groups = new Map<string, AnswerGroup>();
  const accepted = new Set<string>();
  for (const reply of envelopes) {
    if (!reply.replyTo || reply.id === reply.replyTo || reply.marker !== 'ANSWER' || accepted.has(reply.id)) continue;
    const question = questions.get(reply.replyTo);
    if (!question || question.from === reply.from || question.thread !== reply.thread) continue;
    const room = roomAudience(question);
    if (room ? roomAudience(reply) !== room :
      roomAudience(reply) || reply.to !== question.from || reply.from !== question.to) continue;
    const group: AnswerGroup = groups.get(question.id) ?? {
      ids: [],
      awaiting: question.responders?.length ? new Set(question.responders) : null,
      latest: reply,
    };
    if (group.awaiting) {
      const authenticated = reply.signatureState === 'verified' || (reply.submitted && reply.signatureState === 'signed');
      if (!room || !authenticated || !question.responders?.includes(reply.from)) continue;
      // Corrections have their own message IDs but satisfy only one mailbox.
      group.awaiting.delete(reply.from);
    }
    group.ids.push(reply.id);
    group.latest = reply;
    groups.set(question.id, group);
    accepted.add(reply.id);
  }
  const answers = new Map<string, AnswerSummary>();
  for (const [id, group] of groups) {
    answers.set(id, {
      count: group.ids.length,
      answerIds: group.ids,
      latestId: group.latest.id,
      ...(group.awaiting ? { awaiting: [...group.awaiting] } : {}),
    });
  }
  return answers;
}

type ResponderRequest = Pick<EnvelopeRecord, 'id' | 'responders' | 'awaiting'>;
type ReplyEvidence = AnswerIndex | AnswerSummary | null | undefined;

/** Either the sender ledger or an admitted reply can arrive first. Neither
 * source may reintroduce a mailbox already satisfied by the other one. */
export function remainingResponders(env: ResponderRequest, answers: ReplyEvidence): readonly string[] {
  const pending = answers && 'get' in answers ? answers.get(env.id)?.awaiting : answers?.awaiting;
  const named = env.responders ?? [];
  if (!env.awaiting) return pending ?? named;
  return (pending ?? named).filter((address) => env.awaiting?.includes(address));
}

type AnswerRequest = ResponderRequest & Pick<EnvelopeRecord, 'needs' | 'handled' | 'timedOut'>
  & Partial<Pick<EnvelopeRecord, 'room' | 'to' | 'submitted'>>;

export function waitsForAnswer(
  env: AnswerRequest,
  openRequestIds: ReadonlySet<string>,
  answers: AnswerIndex,
): boolean {
  if (env.timedOut || env.needs !== 'answer') return false;
  if (env.responders?.length) return remainingResponders(env, answers).length > 0;
  // A direct question has a single recipient. A room broadcast can have
  // outstanding recipients whose names are known only to the sender.
  if (openRequestIds.has(env.id)) {
    const direct = env.to && env.room !== undefined && !roomAudience({ to: env.to, room: env.room });
    return !direct || !answers.has(env.id);
  }
  // The bridge marks our own submissions handled before refreshing the ledger.
  return (!env.handled || env.submitted === true) && !answers.has(env.id);
}

function isOpenRequest(env: EnvelopeRecord, open: ReadonlySet<string>, answers: AnswerIndex): boolean {
  if (env.needs === 'ack') return !env.timedOut && open.has(env.id);
  return waitsForAnswer(env, open, answers);
}

type RequestSnapshot = Pick<UiSnapshot, 'envelopes' | 'openRequestIds' | 'timeoutIds'>;

/** Retain ledger entries outside the loaded history, but drop a completed
 * request immediately when its final answer is already on screen. */
export function openRequestCount(snapshot: RequestSnapshot | null | undefined): number {
  if (!snapshot?.openRequestIds.length) return 0;
  const open = new Set(snapshot.openRequestIds);
  for (const id of snapshot.timeoutIds) open.delete(id);
  const answers = indexAnswers(snapshot.envelopes);
  for (const env of snapshot.envelopes) {
    if (open.has(env.id) && !isOpenRequest(env, open, answers)) open.delete(env.id);
  }
  return open.size;
}

/** The light beside an extension's state word. The word is always shown with it. */
export function extensionLight(state: ExtensionRecord['state']): LightState {
  switch (state) {
    case 'ready':
    case 'running':
    case 'idle':
      return 'ok';
    case 'discovered':
    case 'hydrating':
    case 'verifying':
    case 'starting':
    case 'handshaking':
    case 'draining':
      return 'busy';
    case 'degraded':
    case 'backoff':
    case 'paused':
    case 'stopped':
      return 'warn';
    case 'quarantined':
    case 'failing':
    case 'unsupported':
      return 'fail';
    default:
      return 'idle';
  }
}

/** The light beside a durable record's state word. */
export function recordLight(state: BusRecordItem['state']): LightState {
  switch (state) {
    case 'done':
      return 'ok';
    case 'claimed':
      return 'busy';
    case 'pending':
      return 'warn';
    case 'failed':
      return 'fail';
    default:
      return 'idle';
  }
}

export interface RoomSender {
  readonly address: string;
  readonly label: string;
  readonly host: AvatarHost;
  readonly letters: string;
  readonly active: boolean;
  readonly count: number;
}

/** The loaded room history is independent of the roster and of any active feed filters. */
export function roomSenders(
  room: string,
  envelopes: readonly EnvelopeRecord[],
  identities: ReadonlyMap<string, IdentityRecord>,
): readonly RoomSender[] {
  const actors = new Map<string, ActorDisplayInput>();
  const counts = new Map<string, number>();
  for (const env of envelopes) {
    if (roomAudience(env) !== room) continue;
    counts.set(env.from, (counts.get(env.from) ?? 0) + 1);
    if (actors.has(env.from)) continue;
    const identity = identities.get(env.from);
    actors.set(env.from, {
      address: env.from,
      actorKind: env.actorKind,
      operator: env.operator,
      alias: identity?.alias ?? env.fromAlias,
      agentName: identity?.agentName ?? null,
    });
  }
  const labels = buildActorDisplayMap([...actors.values()]);
  return [...actors.values()].map(({ address, actorKind }): RoomSender => {
    const label = labels.get(address) ?? address;
    const identity = identities.get(address);
    return {
      address, label,
      host: avatarHostOf(actorKind, identity?.host),
      letters: avatarLetters(label, actorKind, identity?.host),
      active: identity?.active ?? false,
      count: counts.get(address) ?? 0,
    };
  }).sort((a, b) => a.label.localeCompare(b.label) || a.address.localeCompare(b.address));
}
