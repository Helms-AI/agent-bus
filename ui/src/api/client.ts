import type { WakeView } from '../../server/wake';
import type { NamespaceDirectory } from '../../server/namespaces';
import { isUiDeltaEvent } from '../domain/delta';
import { CONNECTION_ID, isNamespaceDirectory } from '../domain/namespaces';
import type {
  ConfigExplainRow,
  ConnectionState,
  DoctorReport,
  ExtensionDetailPayload,
  ExtensionLogsPayload,
  NatsTopology,
  RoomRecord,
  UiDeltaEvent,
  UiSnapshot,
} from '../domain/types';

/**
 * The ONLY client file permitted to invoke fetch() or EventSource.
 * Implements EIP Channel Adapter + Idempotent Receiver (Last-Event-ID replay
 * and bounded exponential reconnect) behind a typed GoF Facade.
 */

export interface StreamHandlers {
  readonly onSnapshot: (snapshot: UiSnapshot, seq: number) => void;
  readonly onDelta?: (delta: UiDeltaEvent, seq: number) => void;
  readonly onSequenceGap?: (expected: number, received: number) => void;
  readonly onStateChange: (state: ConnectionState['status'], attempt: number, reason: string | null) => void;
}

// The bridge sends a heartbeat every four seconds, even in an idle room.
const STREAM_TIMEOUT_MS = 12_000;

/** Check the bridge frame before changing the cursor or replacing a good view. */
function isSnapshot(value: unknown): value is UiSnapshot {
  if (!value || typeof value !== 'object') return false;
  const frame: Partial<UiSnapshot> = value;
  return typeof frame.ts === 'string' && typeof frame.ready === 'boolean' && typeof frame.connected === 'boolean'
    && (frame.lastError === null || typeof frame.lastError === 'string')
    && (frame.mode === 'readonly' || frame.mode === 'operator')
    && Array.isArray(frame.status?.routes) && Array.isArray(frame.service?.failedExtensions)
    && typeof frame.updates?.updateAvailable === 'boolean'
    && Array.isArray(frame.identities) && Array.isArray(frame.rooms) && Array.isArray(frame.envelopes)
    && Array.isArray(frame.openRequestIds) && Array.isArray(frame.timeoutIds) && Array.isArray(frame.records)
    && Array.isArray(frame.adapters) && Array.isArray(frame.extensions) && Array.isArray(frame.supervisors)
    && Array.isArray(frame.protocol?.versions) && Array.isArray(frame.protocol?.adoption)
    && Array.isArray(frame.enrollment?.pending) && typeof frame.enrollment?.autoApprove?.state === 'string';
}

function decodeSnapshot(value: unknown): UiSnapshot {
  if (!isSnapshot(value)) throw new Error('Invalid bridge snapshot');
  return value;
}

function heartbeatSequence(data: string): number | null {
  try {
    const frame: unknown = JSON.parse(data);
    if (frame && typeof frame === 'object' && 'seq' in frame && typeof frame.seq === 'number'
      && Number.isSafeInteger(frame.seq) && frame.seq >= 0) return frame.seq;
  } catch {
    // A malformed heartbeat cannot extend the deadline.
  }
  return null;
}

export class BusApiClient {
  private readonly baseUrl: string;

  constructor(baseUrl = '.', private readonly connectionId?: string) {
    this.baseUrl = baseUrl.replace(/\/+$/, '');
  }

  private url(path: string): string {
    if (this.connectionId === undefined) return this.baseUrl + path;
    if (!CONNECTION_ID.test(this.connectionId)) throw new Error('Invalid namespace connection');
    return `${this.baseUrl}/api/namespaces/${this.connectionId}${path.slice(4)}`;
  }

  async seen(id:string):Promise<void>{
    const res=await fetch(this.url('/api/seen'),{method:'POST',headers:{'Content-Type':'application/json','X-Message-Read':'1'},body:JSON.stringify({id})});
    if(!res.ok)throw new Error('Read receipt unavailable');
  }

  async wake(update?: WakeView,namespace?:string):Promise<WakeView|null>{
    const res=await fetch(this.url('/api/wake'),update?{method:'POST',headers:{'Content-Type':'application/json','X-Wake-Preferences':'1'},
      body:JSON.stringify({namespace,target:update.target,mentions:update.mentions,requests:update.requests})}:{cache:'no-store'});
    if(!res.ok)throw new Error('Wake listener unavailable');
    return res.json();
  }

  async getNamespaces(signal: AbortSignal): Promise<NamespaceDirectory> {
    const res = await fetch(this.baseUrl + '/api/namespaces', { cache: 'no-store', signal });
    if (!res.ok) throw new Error(await this.extractError(res));
    const data: unknown = await res.json();
    if (!isNamespaceDirectory(data)) throw new Error('Invalid namespace directory');
    return data;
  }

  private decode(input: unknown): UiSnapshot {
    const frame = decodeSnapshot(input);
    if (this.connectionId !== undefined && this.connectionId !== frame.status.connectionId) {
      throw new Error('The snapshot belongs to a different connection');
    }
    return frame;
  }

  async getSnapshot(signal?: AbortSignal): Promise<UiSnapshot> {
    const res = await fetch(this.url('/api/snapshot'), { cache: 'no-store', signal: signal ?? null });
    if (!res.ok) {
      throw new Error(await this.extractError(res));
    }
    return this.decode(await res.json());
  }

  async getDoctor(offline = false): Promise<DoctorReport> {
    const suffix = offline ? '?offline=1' : '';
    const res = await fetch(this.url(`/api/doctor${suffix}`), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    return (await res.json()) as DoctorReport;
  }

  async getConfigExplain(): Promise<readonly ConfigExplainRow[]> {
    const res = await fetch(this.url('/api/config'), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    const data = (await res.json()) as { rows: ConfigExplainRow[] };
    return data.rows;
  }

  async getNatsTopology(): Promise<NatsTopology> {
    const res = await fetch(this.url('/api/grants'), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    return (await res.json()) as NatsTopology;
  }

  async getArchivedRooms(): Promise<readonly RoomRecord[]> {
    const res = await fetch(this.url('/api/rooms/archived'), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    const data = (await res.json()) as { rooms: RoomRecord[] };
    return data.rooms;
  }

  async getExtensionDetail(name: string): Promise<ExtensionDetailPayload> {
    const res = await fetch(this.url(`/api/extensions/${encodeURIComponent(name)}/detail`), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    return (await res.json()) as ExtensionDetailPayload;
  }

  async getExtensionLogs(name: string): Promise<ExtensionLogsPayload> {
    const res = await fetch(this.url(`/api/extensions/${encodeURIComponent(name)}/logs`), { cache: 'no-store' });
    if (!res.ok) throw new Error(await this.extractError(res));
    return (await res.json()) as ExtensionLogsPayload;
  }

  async executeAction<TResult = unknown>(
    action: string,
    payload: Readonly<Record<string, unknown>> = {},
    keepalive = false,
  ): Promise<TResult> {
    const res = await fetch(this.url(`/api/actions/${encodeURIComponent(action)}`), {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(payload),
      keepalive,
    });
    const parsed = (await res.json().catch(() => ({}))) as { ok?: boolean; error?: string; result?: TResult };
    if (!res.ok || parsed.ok === false) {
      throw new Error(parsed.error ?? `Request failed (${res.status})`);
    }
    return parsed.result as TResult;
  }

  connectStream(handlers: StreamHandlers): () => void {
    let closed = false;
    let suspended = false;
    // Try the bridge at startup even on an isolated machine. A local server
    // may be reachable without the browser reporting internet access.
    let offline = false;
    let source: EventSource | null = null;
    let reconnectTimer: ReturnType<typeof setTimeout> | null = null;
    let attempt = 0;
    let lastEventId = 0;
    let lastSeenAt = Date.now();
    const expired = (): boolean => Date.now() - lastSeenAt > STREAM_TIMEOUT_MS;

    const cleanup = (): void => {
      const prior = source;
      source = null;
      prior?.close();
      if (reconnectTimer !== null) {
        clearTimeout(reconnectTimer);
        reconnectTimer = null;
      }
    };

    const scheduleReconnect = (reason: string): void => {
      if (closed || suspended || offline) return;
      cleanup();
      attempt += 1;
      handlers.onStateChange('reconnecting', attempt, reason);
      if (document.hidden) return;
      const delay = Math.min(8000, 600 * Math.pow(1.6, Math.min(attempt - 1, 5)));
      reconnectTimer = setTimeout(() => {
        reconnectTimer = null;
        if (!document.hidden) open();
      }, delay);
    };

    const open = (): void => {
      if (closed || suspended || offline) return;
      cleanup();
      // Each attempt gets its own deadline, including a slow initial handshake.
      lastSeenAt = Date.now();
      if (attempt === 0) {
        handlers.onStateChange('connecting', 0, null);
      }
      const query = lastEventId > 0 ? `?lastEventId=${lastEventId}` : '';
      let es: EventSource;
      try {
        es = new EventSource(this.url(`/api/events${query}`));
      } catch {
        scheduleReconnect('stream unavailable');
        return;
      }
      source = es;
      let received = false;

      es.addEventListener('heartbeat', (evt) => {
        if (source !== es || !received || !(evt instanceof MessageEvent) || typeof evt.data !== 'string') return;
        const seq = heartbeatSequence(evt.data);
        if (seq === null) return;
        // A heartbeat reports what the bridge sent, not what we applied.
        if (seq !== lastEventId) {
          scheduleReconnect('missed snapshot');
          return;
        }
        lastSeenAt = Date.now();
      });

      es.addEventListener('snapshot', (evt) => {
        if (source !== es || !(evt instanceof MessageEvent) || typeof evt.data !== 'string') return;
        const id = Number(evt.lastEventId);
        if (!Number.isSafeInteger(id) || id < 0) return;
        // A restarted bridge can start again at a lower ID on a new socket.
        if (received && id <= lastEventId) return;
        let snapshot: UiSnapshot;
        try {
          snapshot = this.decode(JSON.parse(evt.data));
        } catch {
          scheduleReconnect('invalid snapshot');
          return;
        }
        lastSeenAt = Date.now();
        lastEventId = id;
        handlers.onSnapshot(snapshot, id);
        if (!received && source === es) {
          received = true;
          attempt = 0;
          handlers.onStateChange('connected', 0, null);
        }
      });

      es.addEventListener('delta', (evt) => {
        if (source !== es || !(evt instanceof MessageEvent) || typeof evt.data !== 'string') return;
        const id = Number(evt.lastEventId);
        if (!Number.isSafeInteger(id) || id <= 0) return;
        if (received && id <= lastEventId) return;
        let parsed: unknown;
        try {
          parsed = JSON.parse(evt.data);
        } catch {
          scheduleReconnect('invalid delta');
          return;
        }
        if (!isUiDeltaEvent(parsed)) {
          scheduleReconnect('invalid delta');
          return;
        }
        if (lastEventId <= 0 || id !== lastEventId + 1) {
          handlers.onSequenceGap?.(lastEventId + 1, id);
          lastEventId = 0;
          scheduleReconnect('sequence gap');
          return;
        }
        if (parsed.kind === 'status_patch' && this.connectionId !== undefined
          && parsed.status.connectionId !== undefined && this.connectionId !== parsed.status.connectionId) {
          scheduleReconnect('mismatched connection');
          return;
        }
        lastSeenAt = Date.now();
        lastEventId = id;
        handlers.onDelta?.(parsed, id);
        if (!received && source === es) {
          received = true;
          attempt = 0;
          handlers.onStateChange('connected', 0, null);
        }
      });

      es.addEventListener('error', () => {
        if (source === es) scheduleReconnect('stream interrupted');
      });
    };

    // A frozen tab may wake with deferred timers and a dead socket. Don't
    // churn connections while timers are throttled or the page is cached.
    const wake = (): void => {
      if (!document.hidden && (!source || expired())) open();
    };
    const goOffline = (): void => {
      if (offline) return;
      offline = true;
      cleanup();
      attempt = 0;
      handlers.onStateChange('disconnected', 0, 'browser offline');
    };
    const goOnline = (): void => {
      offline = false;
      wake();
    };
    const suspend = (): void => {
      suspended = true;
      cleanup();
      if (!offline) handlers.onStateChange('disconnected', 0, 'page suspended');
    };
    const resume = (): void => {
      if (!suspended) return;
      suspended = false;
      attempt = 0;
      wake();
    };
    document.addEventListener('visibilitychange', wake);
    window.addEventListener('offline', goOffline);
    window.addEventListener('online', goOnline);
    window.addEventListener('pagehide', suspend);
    window.addEventListener('pageshow', resume);
    const watchdogTimer = setInterval(() => {
      if (source && !document.hidden && expired()) scheduleReconnect('heartbeat timeout');
    }, 3000);

    open();

    return () => {
      if (closed) return;
      closed = true;
      cleanup();
      clearInterval(watchdogTimer);
      document.removeEventListener('visibilitychange', wake);
      window.removeEventListener('offline', goOffline);
      window.removeEventListener('online', goOnline);
      window.removeEventListener('pagehide', suspend);
      window.removeEventListener('pageshow', resume);
      handlers.onStateChange('disconnected', 0, 'closed');
    };
  }

  private async extractError(res: Response): Promise<string> {
    try {
      const data = (await res.json()) as { error?: string };
      if (data.error) return data.error;
    } catch {
      // non-JSON response
    }
    return `HTTP ${res.status}`;
  }
}

export const busApi = new BusApiClient('.');
