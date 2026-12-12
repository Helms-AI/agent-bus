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

function validId(value: string): boolean {
  return typeof value === 'string' && value.length > 0 && value.length <= 512 && !/[\p{Cc}\s]/u.test(value);
}

export class OperatorMentionGroup<TPort extends OperatorPort> {
  readonly #sessions = new Map<string, Session>();
  readonly #origins = new WeakMap<FullOperatorMention, Origin>();

  constructor({ Listener, connections, onMention }: OperatorGroupOptions<TPort>) {
    const ports = new Set<TPort>();
    for (const connection of connections) {
      const { id, profile, namespace } = connection.scope;
      const { operator, endpoint, signal } = connection;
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
          const scoped = Object.freeze({ ...notice, scope });
          if (scoped.detail !== 'full') return onMention(scoped);
          this.#origins.set(scoped, { parent: scoped.message.id, operator, endpoint, signal });
          try {
            await onMention(scoped);
          } catch (error) {
            this.#origins.delete(scoped);
            throw error;
          }
        },
      });
      this.#sessions.set(id, { scope, listener });
    }
  }

  #listener(id: string): Listener {
    const session = this.#sessions.get(id);
    if (!session) throw new TypeError('Unknown operator connection');
    return session.listener;
  }

  cursor(id: string): string | undefined {
    return this.#listener(id).cursor;
  }

  async onMessageReceived(id: string, event: unknown): Promise<number> {
    return this.#listener(id).onMessageReceived(event);
  }

  async resume(id: string): Promise<number> {
    return this.#listener(id).resume();
  }

  async resumeAll(): Promise<readonly ResumeResult[]> {
    return Promise.all(Array.from(this.#sessions.values(), async ({ scope, listener }): Promise<ResumeResult> => {
      try {
        const delivered = await listener.resume();
        return { scope, cursor: listener.cursor, ok: true, delivered };
      } catch (failure) {
        const error = failure instanceof Error ? failure : new Error('Operator inbox unavailable');
        return { scope, cursor: listener.cursor, ok: false, error };
      }
    }));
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
