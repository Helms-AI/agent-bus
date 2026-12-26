import { roomAudience } from '../../server/attention';
import { batch, computed, signal } from '@preact/signals';
import type { ComposerDraftValue } from '../organisms/Composer';
import { busApi, BusApiClient } from '../api/client';
import { applyUiDelta } from '../domain/delta';
import { CONNECTION_ID } from '../domain/namespaces';
import type { NamespaceMention } from '../../server/namespaces';
import { pinTabProfile, readPinnedTabProfile } from './namespaceDirectory';
import { buildHashRoute, parseHashRoute, scopeKeyOf, sentenceLimitFromConfig, sortRoomsByActivity } from '../domain/selectors';
import type {
  AppRoute,
  AsyncStatus,
  ConfigExplainRow,
  ConnectionState,
  DoctorReport,
  ExtensionDetailPayload,
  ExtensionLogsPayload,
  NatsTopology,
  NavTab,
  SelectionTarget,
  ThemePreference,
  ToastTone,
  TraceScope,
  UiDeltaEvent,
  UiSnapshot,
} from '../domain/types';

export { applyUiDelta };

/**
 * GoF Observer (Signals Store):
 * Holds fine-grained reactive state for the entire app.
 * Pages bind signals; atoms/molecules/organisms remain strictly presentational.
 */

// Each switch creates a separate API binding. Compare the generation as
// well as the profile, so a late response from A cannot land after A → B → A.
let generation = 0;
const locations = new Map<string, AppRoute>();
const THEME_KEY = 'agent-bus.ui.theme';

export const snapshotSignal = signal<UiSnapshot | null>(null);
export const loadStatusSignal = signal<AsyncStatus>('loading');
export const loadErrorSignal = signal<string | null>(null);
const streamSignal = signal<ConnectionState>({
  status: 'connecting',
  attempt: 0,
  reason: null,
});

// A healthy browser stream can still carry a disconnected bridge's last view.
export const connectionSignal = computed<ConnectionState>(() => {
  const stream = streamSignal.value;
  if (stream.status !== 'connected') return stream;
  const snapshot = snapshotSignal.value;
  if (snapshot?.lastError || (snapshot?.ready && !snapshot.connected)) {
    return { status: 'disconnected', attempt: 0, reason: snapshot.lastError || 'bus source unavailable' };
  }
  if (!snapshot?.ready) return { status: 'connecting', attempt: 0, reason: null };
  return stream;
});

export const routeSignal = signal<AppRoute>(
  typeof window !== 'undefined' ? parseHashRoute(window.location.hash) : parseHashRoute('#/inbox'),
);

const initialId = routeSignal.value.connectionId;
let client = initialId === undefined ? busApi : new BusApiClient('.', initialId);

export const themeSignal = signal<ThemePreference>(readStoredTheme());
/** The sidebar drawer on narrow screens. */
export const sideOpenSignal = signal<boolean>(false);
/** One-shot navigation to a specific message after clearing feed filters. */
export const messageJumpSignal = signal<string | null>(null);
/** A shared link to a selection should also open its panel on a phone. */
export const detailsOpenSignal = signal<boolean>(!isNarrow() || Boolean(routeSignal.value.selection));
export const paletteOpenSignal = signal<boolean>(false);
export const composerNoticesSignal = signal<readonly string[]>([]);
export const replyTargetIdSignal = signal<string | null>(null);

/** Per-scope composer drafts, so moving to another room keeps what you wrote. */
export type ComposerDraft = ComposerDraftValue;
export const draftsSignal = signal<Readonly<Record<string, ComposerDraft>>>({});

export function saveDraft(scopeKey: string, draft: ComposerDraft): void {
  draftsSignal.value = { ...draftsSignal.value, [scopeKey]: draft };
}

export function clearDraft(scopeKey: string): void {
  if (!(scopeKey in draftsSignal.value)) return;
  const next: Record<string, ComposerDraft> = { ...draftsSignal.value };
  delete next[scopeKey];
  draftsSignal.value = next;
}

/** Toasts confirm what a person just did, and report the failure of an action wherever it started. */
export interface ToastItem {
  readonly id: number;
  readonly tone: ToastTone;
  readonly text: string;
}
export const toastsSignal = signal<readonly ToastItem[]>([]);
let toastSeq = 0;
const TOAST_MS = 5200;
const TOAST_MAX = 3;

export function pushToast(text: string, tone: ToastTone = 'info'): void {
  toastSeq += 1;
  const id = toastSeq;
  toastsSignal.value = [...toastsSignal.value, { id, tone, text }].slice(-TOAST_MAX);
  if (typeof window !== 'undefined') {
    window.setTimeout(() => dismissToast(id), tone === 'error' ? TOAST_MS * 2 : TOAST_MS);
  }
}

export function dismissToast(id: number): void {
  toastsSignal.value = toastsSignal.value.filter((t) => t.id !== id);
}

/** Actions in flight, keyed by `<action>:<target>`, so one action never disables unrelated buttons. */
export const busyKeysSignal = signal<ReadonlySet<string>>(new Set());

export function busyKey(action: string, target = ''): string {
  return `${action}:${target}`;
}

function setBusy(key: string, on: boolean): void {
  const next = new Set(busyKeysSignal.value);
  if (on) next.add(key);
  else next.delete(key);
  busyKeysSignal.value = next;
}

export function isBusy(action: string, target = ''): boolean {
  return busyKeysSignal.value.has(busyKey(action, target));
}

// On-demand domain resources (Health + Extension details)
export const doctorStateSignal = signal<{ status: AsyncStatus; data: DoctorReport | null; error: string | null }>({
  status: 'ready',
  data: null,
  error: null,
});

export const configStateSignal = signal<{ status: AsyncStatus; data: readonly ConfigExplainRow[]; error: string | null }>({
  status: 'loading',
  data: [],
  error: null,
});

export const topologyStateSignal = signal<{ status: AsyncStatus; data: NatsTopology | null; error: string | null }>({
  status: 'loading',
  data: null,
  error: null,
});

export const extensionDetailSignal = signal<{
  name: string | null;
  status: AsyncStatus;
  data: ExtensionDetailPayload | null;
  error: string | null;
}>({
  name: null,
  status: 'loading',
  data: null,
  error: null,
});

export const extensionLogsSignal = signal<{
  name: string | null;
  status: AsyncStatus;
  data: ExtensionLogsPayload | null;
  error: string | null;
}>({
  name: null,
  status: 'ready',
  data: null,
  error: null,
});

export const modeSignal = computed(() => snapshotSignal.value?.mode ?? 'readonly');
export const actingOperatorSignal = computed(() => snapshotSignal.value?.actingOperator ?? null);

function readStoredTheme(): ThemePreference {
  if (typeof window === 'undefined') return 'system';
  try {
    const raw = window.localStorage.getItem(THEME_KEY);
    if (raw === 'dark' || raw === 'light' || raw === 'system') return raw;
  } catch {
    // storage disabled
  }
  return 'system';
}

export function resolveEffectiveTheme(pref: ThemePreference): 'dark' | 'light' {
  if (pref === 'dark' || pref === 'light') return pref;
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    return window.matchMedia('(prefers-color-scheme: light)').matches ? 'light' : 'dark';
  }
  return 'dark';
}

export function applyTheme(pref: ThemePreference): void {
  themeSignal.value = pref;
  if (typeof document !== 'undefined') {
    document.documentElement.setAttribute('data-theme', resolveEffectiveTheme(pref));
  }
  if (typeof window !== 'undefined') {
    try {
      window.localStorage.setItem(THEME_KEY, pref);
    } catch {
      // ignore storage errors
    }
  }
}

function isNarrow(): boolean {
  return typeof window !== 'undefined' && typeof window.matchMedia === 'function'
    ? window.matchMedia('(max-width: 1179px)').matches
    : false;
}

export function navigate(next: Partial<AppRoute>): void {
  const cur = routeSignal.value;
  const merged: AppRoute = {
    ...(cur.connectionId === undefined ? {} : { connectionId: cur.connectionId }),
    tab: next.tab ?? cur.tab,
    trace: next.trace ?? cur.trace,
    selection: next.selection !== undefined ? next.selection : cur.selection,
    params: next.params ?? cur.params,
  };
  const hash = buildHashRoute(merged);
  routeSignal.value = merged;
  sideOpenSignal.value = false;
  if (typeof window !== 'undefined' && window.location.hash !== hash) {
    window.history.pushState(null, '', hash);
  }
}

function firstRoomScope(snap: UiSnapshot): TraceScope | null {
  const ordered = sortRoomsByActivity(snap.rooms, snap.envelopes);
  const first = ordered.find((r) => r.state === 'open') ?? ordered[0];
  return first ? { kind: 'room', name: first.name } : null;
}

const MAILBOX_SCOPES = new Set(['inbox', 'requests', 'timeouts']);

export function navigateTab(tab: NavTab): void {
  composerNoticesSignal.value = [];
  if (tab === 'rooms') {
    const snap = snapshotSignal.value;
    const cur = routeSignal.value;
    if (snap && (snap.mode === 'readonly' || !snap.status.identity) && MAILBOX_SCOPES.has(cur.trace.kind)) {
      const room = firstRoomScope(snap);
      if (room) {
        navigate({ tab, trace: room, selection: null, params: {} });
        return;
      }
    }
  }
  navigate({ tab, selection: null, params: {} });
}

function applyIncomingSnapshot(snap: UiSnapshot): void {
  batch(() => {
    // Make a legacy entry link shareable for the actual named profile.
    const id = snap.status.connectionId;
    if (id && CONNECTION_ID.test(id)) {
      pinTabProfile(id);
    }
    if (routeSignal.value.connectionId === undefined && id && CONNECTION_ID.test(id)) {
      routeSignal.value = { ...routeSignal.value, connectionId: id };
      window.history.replaceState(null, '', buildHashRoute(routeSignal.value));
      client = new BusApiClient('.', id);
      // A reconnect must remain bound even if the server default changes.
      const scoped = client;
      queueMicrotask(() => {
        if (client !== scoped || !closeConnection) return;
        closeConnection();
        closeConnection = openConnection();
      });
    }
    snapshotSignal.value = snap;
    loadStatusSignal.value = 'ready';
    loadErrorSignal.value = null;
    if (snap.doctor) {
      doctorStateSignal.value = { status: 'ready', data: snap.doctor, error: null };
    }
    // R1: Passive readonly bridge without identity has no mailbox; land on first room.
    const cur = routeSignal.value;
    if (snap.ready && snap.connected && (snap.mode === 'readonly' || !snap.status.identity) && cur.tab === 'rooms' && MAILBOX_SCOPES.has(cur.trace.kind)) {
      const room = firstRoomScope(snap);
      if (room) {
        const nextRoute: AppRoute = { ...cur, trace: room };
        routeSignal.value = nextRoute;
        if (typeof window !== 'undefined') {
          window.history.replaceState(null, '', buildHashRoute(nextRoute));
        }
      }
    }
  });
}

export function navigateTrace(trace: TraceScope): void {
  composerNoticesSignal.value = [];
  const cur = routeSignal.value;
  if (cur.tab !== 'rooms' || scopeKeyOf(cur.trace) !== scopeKeyOf(trace)) {
    replyTargetIdSignal.value = null;
  }
  navigate({ tab: 'rooms', trace, selection: null, params: {} });
}

/** Open the actual conversation rather than keeping a filter that hides the reply. */
export function openMessageThread(id: string): void {
  const snap = snapshotSignal.peek();
  const env = snap?.envelopes.find((item) => item.id === id);
  if (!env || !snap) return;
  const room = roomAudience(env);
  const peer = env.from === snap.status.identity ? env.to : env.from;
  const trace: TraceScope = room ? { kind: 'room', name: room } : { kind: 'direct', peer };
  batch(() => {
    if (scopeKeyOf(routeSignal.peek().trace) !== scopeKeyOf(trace)) replyTargetIdSignal.value = null;
    navigate({ tab: 'rooms', trace, selection: null, params: env.thread ? { thread: env.thread } : {} });
    if (isNarrow()) detailsOpenSignal.value = false;
    messageJumpSignal.value = id;
  });
}

export function selectItem(selection: SelectionTarget | null): void {
  navigate({ selection });
  if (selection) {
    detailsOpenSignal.value = true;
  }
}

export function setQueryParam(key: string, value: string): void {
  if (key === 'thread') {
    composerNoticesSignal.value = [];
  }
  const nextParams: Record<string, string> = { ...routeSignal.value.params };
  if (value === '') {
    delete nextParams[key];
  } else {
    nextParams[key] = value;
  }
  navigate({ params: nextParams });
}

let snapshotRequest: AbortController | null = null;

function cancelSnapshotRequest(): void {
  snapshotRequest?.abort();
  snapshotRequest = null;
}

export async function refreshSnapshot(): Promise<void> {
  cancelSnapshotRequest();
  const request = new AbortController();
  snapshotRequest = request;
  const timeout = setTimeout(() => request.abort(), 15_000);
  request.signal.addEventListener('abort', () => clearTimeout(timeout), { once: true });
  loadStatusSignal.value = snapshotSignal.value ? 'ready' : 'loading';
  try {
    const snap = await client.getSnapshot(request.signal);
    if (snapshotRequest === request) applyIncomingSnapshot(snap);
  } catch (err: unknown) {
    if (snapshotRequest !== request) return;
    const msg = request.signal.aborted ? 'Snapshot request timed out' : err instanceof Error ? err.message : String(err);
    if (snapshotSignal.value) {
      pushToast(`Could not refresh: ${msg}`, 'error');
      return;
    }
    batch(() => {
      loadStatusSignal.value = 'error';
      loadErrorSignal.value = msg;
    });
  } finally {
    clearTimeout(timeout);
    if (snapshotRequest === request) snapshotRequest = null;
  }
}

let archivedFetchPromise: Promise<void> | null = null;
export async function loadArchivedRooms(): Promise<void> {
  if (archivedFetchPromise) return archivedFetchPromise;
  const started = generation;
  archivedFetchPromise = client
    .getArchivedRooms()
    .then((archived) => {
      if (started !== generation) return;
      const snap = snapshotSignal.value;
      if (!snap || archived.length === 0) return;
      const byName = new Map(snap.rooms.map((r) => [r.name, r]));
      for (const room of archived) {
        byName.set(room.name, room);
      }
      const merged = [...byName.values()].sort((a, b) => a.name.localeCompare(b.name));
      snapshotSignal.value = {
        ...snap,
        rooms: merged,
        archivedRoomsCount: Math.max(snap.archivedRoomsCount, merged.filter((r) => r.state === 'archived').length),
      };
    })
    .catch((err: unknown) => {
      if (started !== generation) return;
      archivedFetchPromise = null;
      pushToast(`Could not load archived rooms: ${err instanceof Error ? err.message : String(err)}`, 'error');
    });
  return archivedFetchPromise;
}

export async function loadDoctor(offline = false): Promise<void> {
  const started = generation;
  doctorStateSignal.value = { ...doctorStateSignal.value, status: 'loading', error: null };
  try {
    const report = await client.getDoctor(offline);
    if (started !== generation) return;
    doctorStateSignal.value = { status: 'ready', data: report, error: null };
  } catch (err: unknown) {
    if (started !== generation) return;
    doctorStateSignal.value = {
      ...doctorStateSignal.value,
      status: 'error',
      error: err instanceof Error ? err.message : String(err),
    };
  }
}

/** The bus's longest-sentence limit, read from its config. null until read, or when the config does not set it. */
export const sentenceLimitSignal = signal<number | null>(null);
let sentenceLimitRequested = false;

/** Reads the sentence limit once, for the composer's plain-language hint. */
export function ensureSentenceLimit(): void {
  if (sentenceLimitRequested) return;
  const started = generation;
  sentenceLimitRequested = true;
  client.getConfigExplain().then(
    (rows) => {
      if (started === generation) sentenceLimitSignal.value = sentenceLimitFromConfig(rows);
    },
    () => {
      if (started === generation) sentenceLimitRequested = false;
    },
  );
}

export async function loadConfigAndTopology(): Promise<void> {
  const started = generation;
  configStateSignal.value = { ...configStateSignal.value, status: 'loading', error: null };
  topologyStateSignal.value = { ...topologyStateSignal.value, status: 'loading', error: null };
  const [cfgRes, topoRes] = await Promise.allSettled([
    client.getConfigExplain(),
    client.getNatsTopology(),
  ]);
  if (started !== generation) return;
  if (cfgRes.status === 'fulfilled') {
    configStateSignal.value = { status: 'ready', data: cfgRes.value, error: null };
    sentenceLimitSignal.value = sentenceLimitFromConfig(cfgRes.value);
  } else {
    configStateSignal.value = {
      status: 'error',
      data: [],
      error: cfgRes.reason instanceof Error ? cfgRes.reason.message : String(cfgRes.reason),
    };
  }
  if (topoRes.status === 'fulfilled') {
    topologyStateSignal.value = { status: 'ready', data: topoRes.value, error: null };
  } else {
    topologyStateSignal.value = {
      status: 'error',
      data: null,
      error: topoRes.reason instanceof Error ? topoRes.reason.message : String(topoRes.reason),
    };
  }
}

/**
 * Loads one extension's detail. A slow answer for an extension you have since
 * left is dropped, so it can never overwrite the detail you opened next.
 */
export async function loadExtensionDetail(name: string): Promise<void> {
  const started = generation;
  extensionDetailSignal.value = { name, status: 'loading', data: null, error: null };
  try {
    const detail = await client.getExtensionDetail(name);
    if (started !== generation || extensionDetailSignal.value.name !== name) return;
    extensionDetailSignal.value = { name, status: 'ready', data: detail, error: null };
  } catch (err: unknown) {
    if (started !== generation || extensionDetailSignal.value.name !== name) return;
    extensionDetailSignal.value = {
      name,
      status: 'error',
      data: null,
      error: err instanceof Error ? err.message : String(err),
    };
  }
}

export async function loadExtensionLogs(name: string): Promise<void> {
  const started = generation;
  extensionLogsSignal.value = { name, status: 'loading', data: null, error: null };
  try {
    const logs = await client.getExtensionLogs(name);
    if (started !== generation || extensionLogsSignal.value.name !== name) return;
    extensionLogsSignal.value = { name, status: 'ready', data: logs, error: null };
  } catch (err: unknown) {
    if (started !== generation || extensionLogsSignal.value.name !== name) return;
    extensionLogsSignal.value = {
      name,
      status: 'error',
      data: null,
      error: err instanceof Error ? err.message : String(err),
    };
  }
}

export function resetExtensionLogs(): void {
  extensionLogsSignal.value = { name: null, status: 'ready', data: null, error: null };
}

export interface ActionOutcome {
  readonly ok: boolean;
  readonly error: string | null;
}

export interface ActionOptions {
  /** Busy key target; defaults to the payload's name, room, adapter or id. */
  readonly target?: string;
  /** Toast shown on success, in words. */
  readonly success?: string;
  /** Prefix for the failure toast, such as "Could not restart audit-tap". */
  readonly failure?: string;
}

function targetOf(payload: Readonly<Record<string, unknown>>): string {
  for (const key of ['name', 'room', 'adapter', 'id']) {
    const v = payload[key];
    if (typeof v === 'string' && v) return v;
  }
  return '';
}

/**
 * Runs one operator action. Its busy state is keyed to the action and its target,
 * and a failure is reported as a toast wherever the action started, as well as
 * being returned to the caller for an inline message.
 */
export async function runOperatorAction(
  action: string,
  payload: Readonly<Record<string, unknown>> = {},
  options: ActionOptions = {},
): Promise<ActionOutcome> {
  const started = generation;
  const left = { ok: false, error: 'The connection changed. Check the original namespace before retrying.' };
  const key = busyKey(action, options.target ?? targetOf(payload));
  const isCompose = action === 'send' || action === 'reply';
  if (isCompose) {
    composerNoticesSignal.value = [];
  }
  setBusy(key, true);
  try {
    const res = await client.executeAction<Record<string, unknown> | undefined>(action, payload);
    if (started !== generation) return left;
    if (isCompose && res && Array.isArray(res['notices'])) {
      const notices = res['notices'].filter(
        (n): n is string => typeof n === 'string' && n.trim().length > 0,
      );
      composerNoticesSignal.value = notices;
    }
    if (options.success) pushToast(options.success);
    return { ok: true, error: null };
  } catch (err: unknown) {
    if (started !== generation) return left;
    const message = err instanceof Error ? err.message : String(err);
    pushToast(`${options.failure ?? `Could not run ${action.replace(/_/g, ' ')}`}: ${message}`, 'error');
    return { ok: false, error: message };
  } finally {
    if (started === generation) setBusy(key, false);
  }
}

type PresenceUpdate = { readonly presence: 'active'; readonly clear_viewing: true } |
  { readonly presence: 'viewing'; readonly viewing_room: string };

/** A joined operator has a mailbox. Only a nonmember watches as a viewer. */
export function roomPresence(snapshot: UiSnapshot | null, roomName: string): PresenceUpdate {
  const room = snapshot?.rooms.find((entry) => entry.name === roomName);
  const joined = room?.members.some((member) =>
    member.status === 'member' && member.address === snapshot?.status.identity,
  );
  return roomName && !joined ? { presence: 'viewing', viewing_room: roomName } : { clear_viewing: true, presence: 'active' };
}

function sendPresence(clear: boolean, keepalive = false): void {
  if (modeSignal.value !== 'operator' || (!clear && connectionSignal.value.status !== 'connected')) return;
  const r = routeSignal.value;
  const roomName = !clear && r.tab === 'rooms' && r.trace.kind === 'room' ? r.trace.name : '';
  const payload = roomPresence(snapshotSignal.value, roomName);
  void client.executeAction('presence', payload, keepalive).catch(() => {});
}

let closeConnection: (() => void) | null = null;
let lastAppliedSeq = 0;

function applyIncomingDelta(delta: UiDeltaEvent, seq: number): void {
  const current = snapshotSignal.value;
  if (!current || (lastAppliedSeq > 0 && seq !== lastAppliedSeq + 1)) {
    void refreshSnapshot();
    return;
  }
  lastAppliedSeq = seq;
  snapshotSignal.value = applyUiDelta(current, delta);
}

function openConnection(): () => void {
  if (routeSignal.value.connectionId !== undefined && !CONNECTION_ID.test(routeSignal.value.connectionId)) {
    const reason = 'Invalid namespace link. Choose an available connection.';
    streamSignal.value = { status: 'disconnected', attempt: 0, reason };
    loadErrorSignal.value = reason;
    loadStatusSignal.value = 'error';
    return cancelSnapshotRequest;
  }
  // The first event already carries the entire view. Fall back to HTTP only
  // when the stream is delayed, for example by an intermediary buffering it.
  let bootstrap: ReturnType<typeof setTimeout> | null = null;
  const cancelBootstrap = (): void => {
    if (bootstrap !== null) clearTimeout(bootstrap);
    bootstrap = null;
    cancelSnapshotRequest();
  };

  const stopStream = client.connectStream({
    onSnapshot(snap, seq) {
      cancelBootstrap();
      lastAppliedSeq = seq;
      applyIncomingSnapshot(snap);
    },
    onDelta(delta, seq) {
      cancelBootstrap();
      applyIncomingDelta(delta, seq);
    },
    onSequenceGap() {
      cancelBootstrap();
      lastAppliedSeq = 0;
      void refreshSnapshot();
    },
    onStateChange(status, attempt, reason) {
      if (status === 'disconnected') cancelBootstrap();
      if (status === 'connecting' && !snapshotSignal.value && bootstrap === null) {
        bootstrap = setTimeout(() => {
          bootstrap = null;
          if (!snapshotRequest) void refreshSnapshot();
        }, 1500);
      }
      streamSignal.value = { status, attempt, reason };
    },
  });

  return () => {
    cancelBootstrap();
    stopStream();
  };
}

function resetConnectionState(): void {
  generation++;
  lastAppliedSeq = 0;
  snapshotSignal.value = null;
  loadStatusSignal.value = 'loading';
  loadErrorSignal.value = null;
  streamSignal.value = { status: 'connecting', attempt: 0, reason: null };
  replyTargetIdSignal.value = null;
  messageJumpSignal.value = null;
  composerNoticesSignal.value = [];
  toastsSignal.value = [];
  busyKeysSignal.value = new Set();
  archivedFetchPromise = null;
  sentenceLimitRequested = false;
  sentenceLimitSignal.value = null;
  doctorStateSignal.value = { status: 'ready', data: null, error: null };
  configStateSignal.value = { status: 'loading', data: [], error: null };
  topologyStateSignal.value = { status: 'loading', data: null, error: null };
  extensionDetailSignal.value = { name: null, status: 'loading', data: null, error: null };
  resetExtensionLogs();
  paletteOpenSignal.value = false;
}

function applyRoute(target: AppRoute): void {
  const previous = routeSignal.value;
  const changing = previous.connectionId !== target.connectionId;
  batch(() => {
    if (changing) {
      const id = previous.connectionId ?? snapshotSignal.value?.status.connectionId;
      if (id) locations.set(id, previous);
      sendPresence(true, true);
      closeConnection?.();
      resetConnectionState();
      client = target.connectionId === undefined ? busApi : new BusApiClient('.', target.connectionId);
    } else if (target.tab !== previous.tab || scopeKeyOf(target.trace) !== scopeKeyOf(previous.trace)) {
      replyTargetIdSignal.value = null;
      messageJumpSignal.value = null;
    }
    routeSignal.value = target;
    sideOpenSignal.value = false;
    if (target.selection || isNarrow()) detailsOpenSignal.value = Boolean(target.selection);
    if (changing) closeConnection = openConnection();
  });
}

/** The active profile is a property of this tab, never a global server setting. */
export function switchNamespace(id: string, mention?: NamespaceMention): void {
  if (!CONNECTION_ID.test(id)) return;
  pinTabProfile(id);
  if (!mention && id === (routeSignal.value.connectionId ?? snapshotSignal.value?.status.connectionId)) return;
  const previous = locations.get(id);
  const target: AppRoute = {
    ...(mention ? parseHashRoute('#/room/' + encodeURIComponent(mention.room)) : previous ?? parseHashRoute('#/inbox')),
    connectionId: id,
  };
  const hash = buildHashRoute(target);
  if (window.location.hash !== hash) window.history.pushState(null, '', hash);
  batch(() => {
    applyRoute(target);
    if (mention) messageJumpSignal.value = mention.id;
  });
}

export function startStoreLifecycle(): () => void {
  applyTheme(themeSignal.value);

  const mq =
    typeof window !== 'undefined' && typeof window.matchMedia === 'function'
      ? window.matchMedia('(prefers-color-scheme: light)')
      : null;
  const onMediaChange = (): void => {
    if (themeSignal.value === 'system') applyTheme('system');
  };
  mq?.addEventListener('change', onMediaChange);

  // Crossing into drawer widths closes the drawers, so a panel that was a
  // column on a wide screen does not cover the page as a modal drawer.
  const narrowMq =
    typeof window !== 'undefined' && typeof window.matchMedia === 'function'
      ? window.matchMedia('(max-width: 1179px)')
      : null;
  const sideMq =
    typeof window !== 'undefined' && typeof window.matchMedia === 'function'
      ? window.matchMedia('(max-width: 899px)')
      : null;
  const onNarrowChange = (): void => {
    detailsOpenSignal.value = !narrowMq?.matches;
  };
  const onSideChange = (): void => {
    sideOpenSignal.value = false;
  };
  narrowMq?.addEventListener('change', onNarrowChange);
  sideMq?.addEventListener('change', onSideChange);

  const onHashChange = (): void => {
    applyRoute(parseHashRoute(window.location.hash));
  };
  window.addEventListener('hashchange', onHashChange);
  window.addEventListener('popstate', onHashChange);

  const onKeyDown = (e: KeyboardEvent): void => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault();
      paletteOpenSignal.value = !paletteOpenSignal.value;
    } else if (e.key === 'Escape' && !e.defaultPrevented) {
      if (paletteOpenSignal.value) {
        paletteOpenSignal.value = false;
      } else if (sideOpenSignal.value) {
        sideOpenSignal.value = false;
      } else if (routeSignal.value.selection) {
        selectItem(null);
      } else if (detailsOpenSignal.value && isNarrow()) {
        detailsOpenSignal.value = false;
      }
    }
  };
  window.addEventListener('keydown', onKeyDown);

  const parsedInitial = parseHashRoute(window.location.hash);
  const pinnedProfile = parsedInitial.connectionId === undefined ? readPinnedTabProfile() : null;
  const initial: AppRoute =
    pinnedProfile !== null ? { ...parsedInitial, connectionId: pinnedProfile } : parsedInitial;
  if (initial.connectionId !== undefined && CONNECTION_ID.test(initial.connectionId)) {
    pinTabProfile(initial.connectionId);
  }
  routeSignal.value = initial;
  client = initial.connectionId === undefined ? busApi : new BusApiClient('.', initial.connectionId);
  closeConnection = openConnection();

  const presenceTimer = setInterval(() => {
    if (document.visibilityState === 'visible') {
      sendPresence(false);
    }
  }, 25000);

  const onVisibility = (): void => {
    if (document.visibilityState === 'hidden') {
      sendPresence(true, true);
    } else {
      sendPresence(false);
    }
  };
  const onPageHide = (): void => {
    sendPresence(true, true);
  };

  document.addEventListener('visibilitychange', onVisibility);
  window.addEventListener('pagehide', onPageHide);

  return () => {
    closeConnection?.();
    closeConnection = null;
    generation++;
    client = busApi;
    locations.clear();
    clearInterval(presenceTimer);
    mq?.removeEventListener('change', onMediaChange);
    narrowMq?.removeEventListener('change', onNarrowChange);
    sideMq?.removeEventListener('change', onSideChange);
    window.removeEventListener('hashchange', onHashChange);
    window.removeEventListener('popstate', onHashChange);
    window.removeEventListener('keydown', onKeyDown);
    document.removeEventListener('visibilitychange', onVisibility);
    window.removeEventListener('pagehide', onPageHide);
  };
}
