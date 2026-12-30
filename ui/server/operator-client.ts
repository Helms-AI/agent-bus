import { scrubText } from './scrub.js';

export class UnsupportedTool extends Error {}

export class OperatorToolError extends Error {
  constructor(message: string, readonly result?: unknown) {
    super(message);
  }
}

export function readTimeout(name: string): number {
  // An inbox peek can include history and verification across remote adapters.
  return name === 'inbox' ? 30000 : 12000;
}

const subscriptionDelays = [1000, 2000, 4000, 8000, 16000, 30000] as const;

class RpcError extends Error {
  constructor(message: string, readonly code: number | undefined) {
    super(message);
  }
}

function subscriptionUnsupported(error: unknown): boolean {
  return error instanceof RpcError && (
    error.code === -32002 || error.code === -32601 || error.code === -32602 ||
    error.message === 'resource does not support subscription' ||
    error.message === 'Subscription requires a live MCP connection.'
  );
}

function subscriptionsDisabled(result: unknown): boolean {
  if (!result || typeof result !== 'object' || !('capabilities' in result)) return false;
  const capabilities = result.capabilities;
  if (!capabilities || typeof capabilities !== 'object' || !('resources' in capabilities)) return false;
  const resources = capabilities.resources;
  return typeof resources === 'object' && resources !== null && 'subscribe' in resources && resources.subscribe === false;
}

interface PendingRpc {
  readonly resolve: (value: unknown) => void;
  readonly reject: (err: Error) => void;
  readonly timer: ReturnType<typeof setTimeout>;
}

export interface McpToolResult {
  readonly isError?: boolean;
  readonly content?: readonly McpTextContent[];
}

export interface McpTextContent {
  readonly type?: string;
  readonly text?: string;
}

export interface OperatorToolDescriptor {
  readonly name: string;
  readonly description?: string;
  readonly inputSchema: object;
}

export interface OperatorResourceResult {
  readonly contents: readonly OperatorResourceContent[];
}

export interface OperatorResourceContent {
  readonly uri: string;
  readonly mimeType: string;
  readonly text: string;
}

export function unwrapMcpToolResult<T>(name: string, res: McpToolResult): T {
  const text = res.content?.find((c) => typeof c.text === 'string')?.text ?? '{}';
  if (res.isError) {
    let msg = text;
    let result: unknown;
    try {
      const parsed = JSON.parse(scrubText(text)) as Record<string, unknown>;
      if (Array.isArray(parsed['delivered']) && Array.isArray(parsed['failed'])) {
        throw new OperatorToolError('Agent Bus reported delivery failures', parsed);
      }
      result = parsed;
      // doctor and extension_health return structured JSON reports alongside isError: true when checks fail
      if (
        (name === 'doctor' && Array.isArray(parsed['checks'])) ||
        (name === 'extension_health' && typeof parsed['ok'] === 'boolean' && !('error' in parsed))
      ) {
        return parsed as T;
      }
      const errObj = parsed['error'] as { message?: string } | undefined;
      msg = errObj?.message ?? (typeof parsed['message'] === 'string' ? parsed['message'] : text);
    } catch (error) {
      if (error instanceof OperatorToolError) throw error;
      // plain error text
    }
    throw new OperatorToolError(scrubText(msg), result);
  }
  try {
    return JSON.parse(text) as T;
  } catch {
    return text as unknown as T;
  }
}

/** The host owns process credentials and passes complete MCP JSON lines. */
export interface OperatorTransport {
  send(line: string): void;
  close(): void;
}

export interface OperatorTransportObserver {
  onLine(line: string): void;
  onClose(error: Error): void;
}

export type ConnectionListener = (connected: boolean) => void;

export interface OperatorClientOptions {
  readonly connect: (observer: OperatorTransportObserver) => OperatorTransport;
  readonly resources: readonly string[];
}

export class OperatorClient {
  private readonly options: OperatorClientOptions;
  private transport: OperatorTransport | null = null;
  private nextId = 1;
  private responses = 0;
  private readonly pending = new Map<number, PendingRpc>();
  private readonly subscriptions = new Set<string>();
  private readonly connectionListeners = new Set<ConnectionListener>();
  private readonly listeners = new Set<(uri: string) => void>();
  private ready = false;
  private stopped = false;
  private readyPromise: Promise<void> | null = null;
  private subscriptionTimer: ReturnType<typeof setTimeout> | null = null;
  private restartTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(options: OperatorClientOptions) {
    this.options = options;
  }

  get connected(): boolean {
    return this.ready;
  }

  get subscribedResources(): readonly string[] {
    return [...this.subscriptions];
  }

  async start(): Promise<void> {
    this.stopped = false;
    await this.ensureConnected();
  }

  async stop(): Promise<void> {
    this.stopped = true;
    if (this.restartTimer) {
      clearTimeout(this.restartTimer);
      this.restartTimer = null;
    }
    this.disconnect(new Error('MCP source stopped'));
  }

  onConnectionChanged(handler: ConnectionListener): () => void {
    this.connectionListeners.add(handler);
    return () => {
      this.connectionListeners.delete(handler);
    };
  }

  private setConnected(connected: boolean): void {
    if (this.ready === connected) return;
    this.ready = connected;
    for (const listener of this.connectionListeners) {
      try {
        listener(connected);
      } catch {
        // Isolate subscriber faults.
      }
    }
  }

  onResourceUpdated(handler: (uri: string) => void): () => void {
    this.listeners.add(handler);
    return () => {
      this.listeners.delete(handler);
    };
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    await this.ensureConnected();
    const res = (await this.rpc('tools/call', { name, arguments: args }, readTimeout(name))) as McpToolResult;
    return unwrapMcpToolResult<T>(name, res);
  }

  async listTools(): Promise<readonly OperatorToolDescriptor[]> {
    await this.ensureConnected();
    const result = await this.rpc('tools/list', {}, 12000);
    if (!result || typeof result !== 'object' || !('tools' in result) ||
        !Array.isArray(result.tools)) {
      throw new Error('Invalid MCP tool catalog');
    }
    const tools: readonly unknown[] = result.tools;
    return tools.map((tool): OperatorToolDescriptor => {
      if (!tool || typeof tool !== 'object' || !('name' in tool) || typeof tool.name !== 'string' ||
          !('inputSchema' in tool) || !tool.inputSchema || typeof tool.inputSchema !== 'object') {
        throw new Error('Invalid MCP tool descriptor');
      }
      const description = 'description' in tool && typeof tool.description === 'string'
        ? tool.description
        : undefined;
      return {
        name: tool.name,
        inputSchema: tool.inputSchema,
        ...(description !== undefined ? { description } : {}),
      };
    });
  }

  async readResource(uri: string): Promise<OperatorResourceResult> {
    await this.ensureConnected();
    const result = await this.rpc('resources/read', { uri }, 12000);
    if (!result || typeof result !== 'object' || !('contents' in result) ||
        !Array.isArray(result.contents)) {
      throw new Error('Invalid MCP resource response');
    }
    const entries: readonly unknown[] = result.contents;
    const contents = entries.map((entry): OperatorResourceContent => {
      if (!entry || typeof entry !== 'object' || !('uri' in entry) || entry.uri !== uri ||
          !('mimeType' in entry) || typeof entry.mimeType !== 'string' ||
          !('text' in entry) || typeof entry.text !== 'string') {
        throw new Error('Invalid MCP resource content');
      }
      return { uri, mimeType: entry.mimeType, text: entry.text };
    });
    return { contents };
  }

  private async ensureConnected(): Promise<void> {
    if (this.stopped) throw new Error('MCP source stopped');
    if (this.readyPromise) return this.readyPromise;
    const handshake = this.spawnAndHandshake();
    this.readyPromise = handshake;
    try {
      await handshake;
      if (this.readyPromise !== handshake) throw new Error('MCP session closed');
      this.setConnected(true);
    } catch (err) {
      if (this.readyPromise === handshake) this.disconnect(new Error('MCP handshake failed'));
      throw err;
    }
  }

  private disconnect(error: Error): void {
    const transport = this.transport;
    this.transport = null;
    if (this.subscriptionTimer !== null) {
      clearTimeout(this.subscriptionTimer);
      this.subscriptionTimer = null;
    }
    this.subscriptions.clear();
    this.readyPromise = null;
    this.rejectAllPending(error);
    transport?.close();
    this.setConnected(false);
    if (this.stopped || this.restartTimer) return;
    this.restartTimer = setTimeout(() => {
      this.restartTimer = null;
      void this.ensureConnected().catch(() => {});
    }, 2000);
  }

  private async spawnAndHandshake(): Promise<void> {
    const transport = this.options.connect({
      onLine: line => {
        if (this.transport === transport) this.handleLine(line);
      },
      onClose: error => {
        if (this.transport === transport) this.disconnect(new Error(scrubText(error.message)));
      },
    });
    this.transport = transport;

    const initialized = await this.rpc(
      'initialize',
      {
        protocolVersion: '2025-11-25',
        capabilities: {},
        clientInfo: { name: 'agent-bus-operator-sdk', version: '1.0.0' },
      },
      10000,
    );

    if (this.transport !== transport) throw new Error('MCP session closed');
    this.notify('notifications/initialized', {});

    if (!subscriptionsDisabled(initialized)) {
      await this.subscribe(transport, new Set(this.options.resources), 0);
    }
  }

  // Keep a single retry timer per transport. A partial handshake must not
  // replace the session, reissue a write or resubscribe a healthy resource.
  private async subscribe(transport: OperatorTransport, resources: ReadonlySet<string>, attempt: number): Promise<void> {
    const missing = new Set<string>();
    for (const uri of resources) {
      if (this.transport !== transport) return;
      try {
        await this.rpc('resources/subscribe', { uri }, 5000);
      } catch (error) {
        if (!subscriptionUnsupported(error)) missing.add(uri);
        continue;
      }
      if (this.transport !== transport) return;
      this.subscriptions.add(uri);
      // An update could have arrived before the server established its baseline.
      if (attempt > 0) this.resourceUpdated(uri);
    }
    const delay = subscriptionDelays[attempt];
    if (this.transport !== transport || !missing.size || delay === undefined) return;
    this.subscriptionTimer = setTimeout(() => {
      this.subscriptionTimer = null;
      void this.subscribe(transport, missing, attempt + 1);
    }, delay);
  }

  private notify(method: string, params: Record<string, unknown>): void {
    if (!this.transport) return;
    this.transport.send(JSON.stringify({ jsonrpc: '2.0', method, params }));
  }

  private rpc(method: string, params: Record<string, unknown>, timeoutMs: number): Promise<unknown> {
    return new Promise((resolve, reject) => {
      if (!this.transport) {
        reject(new Error('MCP stdio transport is not open'));
        return;
      }
      const id = this.nextId++;
      const responses = this.responses;
      const timer = setTimeout(() => {
        this.pending.delete(id);
        const error = new Error(`MCP request "${method}" timed out`);
        reject(error);
        if (method === 'tools/call') {
          this.notify('notifications/cancelled', { requestId: id });
          // A slow inbox should not restart a responsive bridge. If nothing
          // answered during the entire inbox deadline, replace this session.
          if (params['name'] === 'inbox' && responses === this.responses) this.disconnect(error);
        }
      }, timeoutMs);

      this.pending.set(id, { resolve, reject, timer });
      try {
        this.transport.send(JSON.stringify({ jsonrpc: '2.0', id, method, params }));
      } catch (err) {
        clearTimeout(timer);
        this.pending.delete(id);
        reject(new Error(scrubText(String(err))));
      }
    });
  }

  private handleLine(line: string): void {
    let msg: {
      id?: number;
      method?: string;
      params?: { uri?: string };
      result?: unknown;
      error?: { message?: string; code?: unknown };
    };
    try {
      msg = JSON.parse(line) as typeof msg;
    } catch {
      return;
    }
    if (!msg || typeof msg !== 'object') return;

    if (typeof msg.id === 'number') {
      const slot = this.pending.get(msg.id);
      if (!slot) return;
      this.responses++;
      clearTimeout(slot.timer);
      this.pending.delete(msg.id);
      if (msg.error) {
        const message = scrubText(msg.error.message ?? 'MCP error');
        const code = typeof msg.error.code === 'number' ? msg.error.code : undefined;
        slot.reject(message === 'Unknown tool' ? new UnsupportedTool(message) : new RpcError(message, code));
      } else {
        slot.resolve(msg.result);
      }
      return;
    }

    if (msg.method === 'notifications/resources/updated' && typeof msg.params?.uri === 'string') {
      this.resourceUpdated(msg.params.uri);
    }
  }

  private resourceUpdated(uri: string): void {
    for (const listener of this.listeners) {
      try {
        listener(uri);
      } catch {
        // Isolate subscriber faults.
      }
    }
  }

  private rejectAllPending(err: Error): void {
    for (const [id, slot] of this.pending) {
      clearTimeout(slot.timer);
      slot.reject(err);
      this.pending.delete(id);
    }
  }
}
