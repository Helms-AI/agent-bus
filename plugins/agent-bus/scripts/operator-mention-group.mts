// Host adapter for independent Agent Bus profiles. The host supplies the public
// listener constructor and a dedicated messaging port per trusted session.
// There is no SDK import, auto-discovery of profiles or shared event stream.
export interface OperatorScope {
  readonly id: string;
  readonly profile: string;
  readonly namespace: string;
}

interface PersonalMessage {
  readonly id: string;
  readonly from: string;
  readonly room: string;
  readonly body: string;
  readonly mentions: readonly string[];
  readonly conversationId?: string;
  readonly responders?: readonly string[];
}

type Notice =
  | { readonly detail: 'full'; readonly message: PersonalMessage; readonly replyExpected: boolean }
  | { readonly detail: 'metadata'; readonly id: string; readonly from: string; readonly room: string }
  | { readonly detail: 'counts'; readonly count: 1 };

export type ScopedOperatorMentionNotice = Notice & { readonly scope: OperatorScope };
export type FullOperatorMention = Extract<ScopedOperatorMentionNotice, { detail: 'full' }>;

export interface OperatorReply {
  readonly body: string;
  readonly submissionId: string;
}

interface ReplyRequest extends OperatorReply {
  readonly replyTo: string;
}

interface Delivery {
  readonly delivered: boolean;
  readonly messageId?: string | null;
}

type StatusRequest = Readonly<Record<string, never>>;

interface OperatorStatus {
  readonly connected: boolean;
  readonly actorKind?: string;
  readonly endpoint?: string;
}

interface Invocation<T> {
  readonly ok: boolean;
  readonly provider: string | null;
  readonly result?: T;
  readonly error?: { readonly code: string };
}

export interface OperatorPort {
  pinProvider(): this;
  invoke(operation: 'status', params: StatusRequest): Promise<Invocation<OperatorStatus>>;
  reply(input: ReplyRequest): Promise<Invocation<Delivery>>;
}

interface ListenerSettings<TPort extends OperatorPort> {
  readonly operator: TPort;
  readonly endpoint: string;
  readonly source: string;
  readonly cursor?: string;
  readonly signal?: AbortSignal;
  readonly detail?: Notice['detail'] | 'off';
  readonly onMention: (notice: Notice) => Promise<void>;
}

export interface OperatorConnection<TPort extends OperatorPort>
  extends Omit<ListenerSettings<TPort>, 'source' | 'onMention'> {
  readonly scope: OperatorScope;
}

interface Listener {
  readonly cursor: string | undefined;
  resume(): Promise<number>;
  onMessageReceived(event: unknown): Promise<number>;
}

export interface OperatorGroupOptions<TPort extends OperatorPort> {
  readonly Listener: new (options: ListenerSettings<TPort>) => Listener;
  readonly connections: readonly OperatorConnection<TPort>[];
  readonly onMention: (notice: ScopedOperatorMentionNotice) => void | Promise<void>;
}

interface Session {
  readonly scope: OperatorScope;
  readonly listener: Listener;
  readonly enabled: boolean;
  readonly signal: AbortSignal | undefined;
  reporting: Promise<void>;
}

interface Origin {
  readonly parent: string;
  readonly operator: OperatorPort;
  readonly endpoint: string;
  readonly signal: AbortSignal | undefined;
}

interface Checkpoint {
  readonly scope: OperatorScope;
  readonly cursor: string | undefined;
}

export type ResumeResult = Checkpoint & (
  | { readonly ok: true; readonly delivered: number }
  | { readonly ok: false; readonly error: Error }
);

export interface OperatorWatchOptions {
  readonly intervalMs?: number;
  readonly signal?: AbortSignal;
  readonly onResult: (result: ResumeResult) => void | Promise<void>;
}

export type StopOperatorWatch = () => void;

function validId(value: string): boolean {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\p{Cc}\s]/u.test(value);
}

// A recovery timer must not keep a host alive after its watch streams close.
function schedule(run: () => void, intervalMs: number): StopOperatorWatch {
  const timer = setTimeout(run, intervalMs);
  const handle: unknown = timer;
  if (handle && typeof handle === 'object' && 'unref' in handle && typeof handle.unref === 'function') handle.unref();
  return () => clearTimeout(timer);
}

export class OperatorMentionGroup<TPort extends OperatorPort> {
  readonly #sessions = new Map<string, Session>();
  readonly #origins = new WeakMap<FullOperatorMention, Origin>();
  #watching = false;

  constructor({ Listener, connections, onMention }: OperatorGroupOptions<TPort>) {
    const ports = new Set<TPort>();
    for (const connection of connections) {
      const { id, profile, namespace } = connection.scope;
      const { operator, endpoint, signal, detail = 'full' } = connection;
      if (![id, profile, namespace, endpoint].every(validId)) throw new TypeError('Invalid operator connection');
      if (this.#sessions.has(id) || ports.has(operator)) throw new TypeError('Duplicate connection ID or port');
      ports.add(operator);
      // Pin before even the first status read. Every related call must use the
      // same descriptor and session, including when a registration is replaced.
      operator.pinProvider();
      const scope = Object.freeze({ id, profile, namespace });
      const listener = new Listener({
        ...connection,
        operator, endpoint, source: 'urn:agent-bus:inbox:' + endpoint,
        onMention: async notice => {
          // The SDK checks cancellation between pages. A host can also close
          // a connection while it is displaying an earlier item on this page.
          signal?.throwIfAborted();
          if (notice.detail !== detail) throw new Error('Unexpected operator notification detail');
          if (notice.detail === 'counts') return onMention(Object.freeze({ detail: 'counts', count: 1, scope }));
          if (notice.detail === 'metadata') {
            const { id, from, room } = notice;
            return onMention(Object.freeze({ detail: 'metadata', id, from, room, scope }));
          }
          const scoped = Object.freeze({ ...notice, scope });
          this.#origins.set(scoped, { parent: scoped.message.id, operator, endpoint, signal });
          try {
            await onMention(scoped);
          } catch (error) {
            this.#origins.delete(scoped);
            throw error;
          }
        },
      });
      this.#sessions.set(id, { scope, listener, signal, enabled: detail !== 'off', reporting: Promise.resolve() });
    }
  }

  #session(id: string): Session {
    const session = this.#sessions.get(id);
    if (!session) throw new TypeError('Unknown operator connection');
    return session;
  }

  cursor(id: string): string | undefined {
    return this.#session(id).listener.cursor;
  }

  async onMessageReceived(id: string, event: unknown): Promise<number> {
    const session = this.#session(id);
    if (!session.enabled) return 0;
    session.signal?.throwIfAborted();
    return session.listener.onMessageReceived(event);
  }

  async resume(id: string): Promise<number> {
    const session = this.#session(id);
    if (!session.enabled) return 0;
    session.signal?.throwIfAborted();
    return session.listener.resume();
  }

  async #reconcile({ scope, listener }: Session): Promise<ResumeResult> {
    try {
      const delivered = await this.resume(scope.id);
      return { scope, cursor: listener.cursor, ok: true, delivered };
    } catch {
      // Host and provider exceptions can contain private message text.
      const error = new Error('Operator inbox reconciliation failed');
      return { scope, cursor: listener.cursor, ok: false, error };
    }
  }

  async resumeAll(): Promise<readonly ResumeResult[]> {
    return Promise.all(Array.from(this.#sessions.values(), session => this.#reconcile(session)));
  }

  /** Reconcile on startup and after each interval, even without a wake hint.
   * The host owns watch streams and persistence. Stop cancels the timers and
   * future reports. Abort the connection signal to end a mailbox session. */
  watch({ intervalMs = 30_000, signal, onResult }: OperatorWatchOptions): StopOperatorWatch {
    if (!Number.isSafeInteger(intervalMs) || intervalMs < 1 || intervalMs > 2_147_483_647) {
      throw new RangeError('Invalid operator watch interval');
    }
    if (typeof onResult !== 'function') throw new TypeError('Expected an operator watch result handler');
    if (signal?.aborted) return () => {};
    if (this.#watching) throw new Error('Operator watch already running');
    this.#watching = true;
    const pending = new Set<StopOperatorWatch>();
    let stopped = false;
    const stop = (): void => {
      if (stopped) return;
      stopped = true;
      this.#watching = false;
      signal?.removeEventListener('abort', stop);
      for (const cancel of pending) cancel();
      pending.clear();
    };
    signal?.addEventListener('abort', stop, { once: true });
    for (const session of this.#sessions.values()) {
      if (!session.enabled || session.signal?.aborted) continue;
      // Each profile waits for its own read and host callback. Hints and
      // reconnects share this listener's SDK inbox reader during the wait.
      const run = async (): Promise<void> => {
        const result = await this.#reconcile(session);
        if (stopped || session.signal?.aborted) return;
        // A stopped watch can still have a checkpoint save in progress.
        // Order saves across restarts, skipping any cancelled while queued.
        session.reporting = session.reporting.then(async () => {
          if (stopped || session.signal?.aborted) return;
          try {
            await onResult(result);
          } catch {
            // Offer the current checkpoint again on the next pass. A private
            // host error must not break other profiles or reach a shared log.
          }
        });
        await session.reporting;
        if (stopped || session.signal?.aborted) return;
        const unschedule = schedule(() => {
          cancel();
          if (!stopped && !session.signal?.aborted) void run();
        }, intervalMs);
        const cancel = (): void => {
          unschedule();
          pending.delete(cancel);
          session.signal?.removeEventListener('abort', cancel);
        };
        pending.add(cancel);
        session.signal?.addEventListener('abort', cancel, { once: true });
      };
      void run();
    }
    return stop;
  }

  /** Call only from a human reply action. The notice and input supply no routing fields. */
  async reply(notice: FullOperatorMention, { body, submissionId }: OperatorReply): Promise<Invocation<Delivery>> {
    const origin = this.#origins.get(notice);
    if (!origin) throw new TypeError('Expected an original full notice from this group');
    if (typeof body !== 'string' || !body.trim() || !validId(submissionId)) throw new TypeError('Invalid operator reply');
    const { operator, endpoint, signal, parent } = origin;
    signal?.throwIfAborted();
    const status = await operator.invoke('status', {});
    if (!status.ok || !status.provider || !status.result?.connected ||
      status.result.actorKind !== 'operator' || status.result.endpoint !== endpoint) {
      throw new Error('Expected the original operator mailbox');
    }
    signal?.throwIfAborted();
    return operator.reply({ replyTo: parent, body, submissionId });
  }
}
