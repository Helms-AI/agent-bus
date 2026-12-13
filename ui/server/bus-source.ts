import { execFile, spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import { promisify } from 'node:util';
import { parseOperatorHandle, type UiConfig } from './config.js';
import { BoundedLines } from './lines.js';
import { scrubText } from './scrub.js';

const execFileAsync = promisify(execFile);
const maxCliReads = 4;

function readTimeout(name: string): number {
  // An inbox peek can include history and verification across remote adapters.
  return name === 'inbox' ? 30000 : 12000;
}

interface QueuedRead {
  readonly start: () => void;
  readonly reject: (error: Error) => void;
}

class UnsupportedTool extends Error {}

/**
 * GoF Strategy + EIP Channel Adapter:
 * BusSource abstracts transport queries against agent-bus.
 * McpBusSource holds one long-lived `agent-bus mcp` JSON-RPC 2.0 stdio session with
 * resource push subscriptions; CliBusSource invokes `agent-bus <args> --json` as fallback
 * and for per-operator-isolated commands.
 */

export interface BusSource {
  readonly kind: 'mcp' | 'cli';
  start(): Promise<void>;
  stop(): Promise<void>;
  callTool<T>(name: string, args?: Record<string, unknown>): Promise<T>;
  runCli<T>(args: readonly string[], options?: CliRunOptions): Promise<T>;
  onResourceUpdated(handler: (uri: string) => void): () => void;
}

export interface CliRunOptions {
  readonly allowExit4?: boolean;
  readonly timeoutMs?: number;
  readonly envExtra?: Readonly<Record<string, string>>;
}

interface PendingRpc {
  readonly resolve: (value: unknown) => void;
  readonly reject: (err: Error) => void;
  readonly timer: ReturnType<typeof setTimeout>;
}

const TOOL_TO_CLI: Readonly<Record<string, (args: Record<string, unknown>) => string[]>> = {
  status: (a) => [
    'status',
    ...(a['no_register'] ? ['--no-register'] : []),
    ...(a['transport_only'] ? ['--transport-only'] : []),
  ],
  identity_list: () => ['identity', 'list'],
  room_list: (a) => [
    'room',
    'list',
    ...(a['state'] === 'archived' ? ['--state', 'archived'] : ['--all']),
    ...(a['no_register'] ? ['--no-register'] : []),
  ],
  room_members: (a) => {
    // A wiretap may supply the room name. Keep it out of CLI option parsing.
    const room = String(a['name'] ?? a['room'] ?? '');
    if (room.startsWith('-')) throw new Error('Invalid room name');
    return ['room', 'members', room];
  },
  inbox: (a) => {
    const out = ['inbox'];
    if (a['all']) out.push('--all');
    if (a['peek']) out.push('--peek');
    if (a['latest']) out.push('--latest');
    if (typeof a['limit'] === 'number') out.push('--limit', String(a['limit']));
    return out;
  },
  reactions: (a) => ['reactions', '--limit', '500', ...(a['no_register'] ? ['--no-register'] : [])],
  requests: () => ['requests'],
  timeouts: () => ['timeouts'],
  records: (a) => ['records', String(a['action'] ?? 'list')],
  protocol_show: () => ['protocol', 'show'],
  protocol_versions: () => ['protocol', 'versions'],
  protocol_status: () => ['protocol', 'status', '--agents'],
  extension_list: () => ['extension', 'list'],
  extension_supervisor_status: () => ['extension', 'supervisor'],
  extension_health: (a) => (typeof a['name'] === 'string' ? ['extension', 'health', a['name']] : ['extension', 'health']),
  extension_dlq: (a) => ['extension', 'dlq', String(a['action'] ?? 'list'), ...(typeof a['name'] === 'string' ? [a['name']] : [])],
  extension_logs: (a) => [
    'extension',
    'logs',
    String(a['name'] ?? ''),
    ...(typeof a['lines'] === 'number' ? ['--lines', String(a['lines'])] : []),
  ],
  enroll_pending: () => ['enroll', 'pending'],
  enroll_auto_status: () => ['enroll', 'auto-status'],
  doctor: (a) => (a['offline'] ? ['doctor', '--offline'] : ['doctor']),
  config_explain: (a) => (a['no_register'] ? ['config', 'explain', '--no-register'] : ['config', 'explain']),
  service_status: () => ['service', 'status'],
  update_status: () => ['update', 'status'],
};

export function buildBusChildEnv(
  config: UiConfig,
  baseEnv: NodeJS.ProcessEnv = process.env,
  envExtra?: Readonly<Record<string, string>>,
): NodeJS.ProcessEnv {
  const out: NodeJS.ProcessEnv = { ...baseEnv };
  if (config.binding) {
    // A child is bound to a trusted profile, never to the invoking agent,
    // project or another console connection's state directory.
    for (const key of [
      'AGENT_BUS_UI_PROFILES', 'AGENT_BUS_UI_WIRETAP', 'AGENT_BUS_AGENT', 'AGENT_BUS_ROOT',
      'AGENT_BUS_CONNECTION_ID', 'AGENT_BUS_VIEWING_ROOM', 'AGENT_BUS_PRESENCE', 'AGENT_BUS_ACTOR_KIND',
      'AGENT_BUS_OPERATOR_HANDLE', 'AGENT_BUS_OPERATOR_NAME', 'AGENT_BUS_OPERATOR_EMAIL',
    ]) delete out[key];
    out['AGENT_BUS_NO_PROJECT_CONFIG'] = '1';
    out['AGENT_BUS_CONFIG'] = config.binding.configPath;
    if (config.binding.root) out['AGENT_BUS_ROOT'] = config.binding.root;
  }
  if (config.profile) out['AGENT_BUS_PROFILE'] = config.profile;
  if (config.mode === 'readonly' || (config.binding && !config.configuredOperator && !envExtra)) {
    out['AGENT_BUS_NO_REGISTER'] = '1';
  } else if (config.configuredOperator) {
    out['AGENT_BUS_ACTOR_KIND'] = 'operator';
    out['AGENT_BUS_OPERATOR_HANDLE'] = config.configuredOperator.handle;
    out['AGENT_BUS_OPERATOR_NAME'] = config.configuredOperator.name;
    if (config.configuredOperator.email) {
      out['AGENT_BUS_OPERATOR_EMAIL'] = config.configuredOperator.email;
    }
  }
  if (envExtra) {
    Object.assign(out, envExtra);
  }
  // MCP and CLI must sign with the same host/session pair. A process-wide
  // session may only belong to this explicitly configured, non-proxy human.
  const handle = parseOperatorHandle(out['AGENT_BUS_OPERATOR_HANDLE']);
  if (config.mode === 'operator' && handle) {
    const pin = baseEnv['AGENT_BUS_SESSION_ID'];
    const linked = (!config.binding || baseEnv['AGENT_BUS_PROFILE']?.trim() === config.profile) &&
      !config.trustProxy && !config.operatorHeader && !config.operatorNameHeader &&
      baseEnv['AGENT_BUS_ACTOR_KIND'] === 'operator' &&
      parseOperatorHandle(baseEnv['AGENT_BUS_OPERATOR_HANDLE']) === handle &&
      handle === config.configuredOperator?.handle;
    const session = config.binding ? `ui-operator-${config.profile}:${handle}` : `ui-operator-${handle}`;
    out['AGENT_BUS_SESSION_ID'] = linked && pin?.trim() ? pin : session;
    if (handle !== config.configuredOperator?.handle) delete out['AGENT_BUS_OPERATOR_EMAIL'];
    if (!out['AGENT_BUS_HOST']) out['AGENT_BUS_HOST'] = 'operator';
  } else {
    delete out['AGENT_BUS_SESSION_ID'];
  }
  return out;
}

export class CliBusSource implements BusSource {
  readonly kind = 'cli' as const;
  private readonly config: UiConfig;
  private activeReads = 0;
  private readonly waiting: QueuedRead[] = [];
  private controller = new AbortController();

  constructor(config: UiConfig) {
    this.config = config;
  }

  async start(): Promise<void> {
    if (this.controller.signal.aborted) this.controller = new AbortController();
  }

  async stop(): Promise<void> {
    this.controller.abort();
    for (const read of this.waiting.splice(0)) read.reject(new Error('CLI source stopped'));
  }

  onResourceUpdated(_handler: (uri: string) => void): () => void {
    return () => {};
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    const mapper = TOOL_TO_CLI[name];
    if (!mapper) {
      throw new Error(`CLI fallback does not support tool "${name}"`);
    }
    if (this.controller.signal.aborted) throw new Error('CLI source stopped');
    if (this.activeReads >= maxCliReads) {
      await new Promise<void>((start, reject) => { this.waiting.push({ start, reject }); });
    } else {
      this.activeReads++;
    }
    try {
      return await this.runCli<T>(mapper(args), {
        allowExit4: name === 'doctor' || name === 'extension_health',
        timeoutMs: readTimeout(name),
      });
    } finally {
      const next = this.waiting.shift();
      if (next) next.start();
      else this.activeReads--;
    }
  }

  async runCli<T>(args: readonly string[], options: CliRunOptions = {}): Promise<T> {
    if (this.controller.signal.aborted) throw new Error('CLI source stopped');
    const fullArgs: string[] = [];
    if (this.config.profile) {
      fullArgs.push('--profile', this.config.profile);
    }
    fullArgs.push(...args, '--json');

    const env = buildBusChildEnv(this.config, process.env, options.envExtra);

    try {
      const { stdout } = await execFileAsync(this.config.busBin, fullArgs, {
        env,
        signal: this.controller.signal,
        timeout: options.timeoutMs ?? 12000,
        maxBuffer: 8 * 1024 * 1024,
      });
      return JSON.parse(stdout || '{}') as T;
    } catch (err: unknown) {
      const e = err as { code?: number | string; stdout?: string; stderr?: string; message?: string };
      if (options.allowExit4 && e.code === 4 && e.stdout) {
        try {
          return JSON.parse(String(e.stdout)) as T;
        } catch {
          // fall through to scrubbed error
        }
      }
      let detail = String(e.stderr || e.stdout || e.message || err);
      try {
        const parsed = JSON.parse(detail) as { error?: { message?: string } };
        if (parsed.error?.message) detail = parsed.error.message;
      } catch {
        // non-JSON stderr
      }
      throw new Error(scrubText(detail.trim()));
    }
  }
}

export function unwrapMcpToolResult<T>(
  name: string,
  res: { isError?: boolean; content?: Array<{ type?: string; text?: string }> },
): T {
  const text = res.content?.find((c) => typeof c.text === 'string')?.text ?? '{}';
  if (res.isError) {
    let msg = text;
    try {
      const parsed = JSON.parse(text) as Record<string, unknown>;
      // doctor and extension_health return structured JSON reports alongside isError: true when checks fail
      if (
        (name === 'doctor' && Array.isArray(parsed['checks'])) ||
        (name === 'extension_health' && typeof parsed['ok'] === 'boolean' && !('error' in parsed))
      ) {
        return parsed as T;
      }
      const errObj = parsed['error'] as { message?: string } | undefined;
      msg = errObj?.message ?? (typeof parsed['message'] === 'string' ? parsed['message'] : text);
    } catch {
      // plain error text
    }
    throw new Error(scrubText(msg));
  }
  try {
    return JSON.parse(text) as T;
  } catch {
    return text as unknown as T;
  }
}

export class McpBusSource implements BusSource {
  readonly kind = 'mcp' as const;
  private readonly config: UiConfig;
  private readonly cliFallback: CliBusSource;
  private child: ChildProcessWithoutNullStreams | null = null;
  private nextId = 1;
  private responses = 0;
  private readonly pending = new Map<number, PendingRpc>();
  private readonly listeners = new Set<(uri: string) => void>();
  private ready = false;
  private stopped = false;
  private readyPromise: Promise<void> | null = null;
  private restartTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(config: UiConfig, cliFallback: CliBusSource) {
    this.config = config;
    this.cliFallback = cliFallback;
  }

  get connected(): boolean {
    return this.ready;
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

  onResourceUpdated(handler: (uri: string) => void): () => void {
    this.listeners.add(handler);
    return () => {
      this.listeners.delete(handler);
    };
  }

  async runCli<T>(args: readonly string[], options?: CliRunOptions): Promise<T> {
    return this.cliFallback.runCli<T>(args, options);
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    await this.ensureConnected();
    const res = (await this.rpc('tools/call', { name, arguments: args }, readTimeout(name))) as {
      isError?: boolean;
      content?: Array<{ type?: string; text?: string }>;
    };
    return unwrapMcpToolResult<T>(name, res);
  }

  private async ensureConnected(): Promise<void> {
    if (this.stopped) throw new Error('MCP source stopped');
    if (this.readyPromise) return this.readyPromise;
    const handshake = this.spawnAndHandshake();
    this.readyPromise = handshake;
    try {
      await handshake;
      if (this.readyPromise !== handshake) throw new Error('MCP session closed');
      this.ready = true;
    } catch (err) {
      if (this.readyPromise === handshake) this.disconnect(new Error('MCP handshake failed'));
      throw err;
    }
  }

  private disconnect(error: Error): void {
    const child = this.child;
    this.ready = false;
    this.child = null;
    this.readyPromise = null;
    this.rejectAllPending(error);
    if (child && child.exitCode === null && !child.killed) child.kill('SIGTERM');
    if (this.stopped || this.restartTimer) return;
    this.restartTimer = setTimeout(() => {
      this.restartTimer = null;
      void this.ensureConnected().catch(() => {});
    }, 2000);
  }

  private async spawnAndHandshake(): Promise<void> {
    const args: string[] = [];
    if (this.config.profile) {
      args.push('--profile', this.config.profile);
    }
    args.push('mcp');

    const child = spawn(this.config.busBin, args, {
      env: buildBusChildEnv(this.config, process.env),
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    this.child = child;
    // A single inbox response can span many pipe reads. Scope the decoder
    // to this process so late bytes from a replaced child are ignored.
    const lines = new BoundedLines(64 * 1024 * 1024);
    child.stdout.on('data', (chunk: Buffer) => {
      if (this.child === child) lines.push(chunk, line => this.handleLine(line));
    });

    child.stderr.on('data', () => {
      // ignore diagnostic stderr to keep stdio clean
    });

    const failed = (err: Error): void => {
      if (this.child === child) this.disconnect(new Error(scrubText(err.message)));
    };
    child.once('exit', () => failed(new Error('MCP subprocess exited')));
    child.stdout.once('end', () => failed(new Error('MCP output closed')));
    child.on('error', failed);
    child.stdin.on('error', failed);
    child.stdout.on('error', failed);
    child.stderr.on('error', failed);

    await this.rpc(
      'initialize',
      {
        protocolVersion: '2025-11-25',
        capabilities: {},
        clientInfo: { name: 'agent-bus-ui', version: '2.5.1' },
      },
      10000,
    );

    if (this.child !== child) throw new Error('MCP session closed');
    this.notify('notifications/initialized', {});

    // Subscribe to push resources (best effort; non-fatal if mode is local or unconfigured)
    for (const uri of ['agent-bus://inbox/unread', 'agent-bus://protocol/active']) {
      if (this.child !== child) throw new Error('MCP session closed');
      try {
        await this.rpc('resources/subscribe', { uri }, 5000);
      } catch {
        // Subscription optional when broker lacks push support
      }
    }
  }

  private notify(method: string, params: Record<string, unknown>): void {
    if (!this.child || !this.child.stdin.writable) return;
    this.child.stdin.write(JSON.stringify({ jsonrpc: '2.0', method, params }) + '\n');
  }

  private rpc(method: string, params: Record<string, unknown>, timeoutMs: number): Promise<unknown> {
    return new Promise((resolve, reject) => {
      if (!this.child || !this.child.stdin.writable) {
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
        this.child.stdin.write(JSON.stringify({ jsonrpc: '2.0', id, method, params }) + '\n');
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
      error?: { message?: string };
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
        slot.reject(message === 'Unknown tool' ? new UnsupportedTool(message) : new Error(message));
      } else {
        slot.resolve(msg.result);
      }
      return;
    }

    if (msg.method === 'notifications/resources/updated' && typeof msg.params?.uri === 'string') {
      const uri = msg.params.uri;
      for (const listener of this.listeners) {
        try {
          listener(uri);
        } catch {
          // isolate subscriber faults
        }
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

export class HybridBusSource implements BusSource {
  private readonly mcp: McpBusSource;
  private readonly cli: CliBusSource;

  constructor(config: UiConfig) {
    this.cli = new CliBusSource(config);
    this.mcp = new McpBusSource(config, this.cli);
  }

  get kind(): 'mcp' | 'cli' {
    return this.mcp.connected ? 'mcp' : 'cli';
  }

  async start(): Promise<void> {
    try {
      await Promise.all([this.cli.start(), this.mcp.start()]);
    } catch {
      // CLI serves new reads until MCP reconnects and re-subscribes.
    }
  }

  async stop(): Promise<void> {
    await Promise.all([this.mcp.stop(), this.cli.stop()]);
  }

  onResourceUpdated(handler: (uri: string) => void): () => void {
    return this.mcp.onResourceUpdated(handler);
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    if (this.mcp.connected) {
      try {
        return await this.mcp.callTool<T>(name, args);
      } catch (err) {
        // Never duplicate a slow read or retry a denied operation via CLI.
        if (!(err instanceof UnsupportedTool) || !TOOL_TO_CLI[name] || name === 'extension_supervisor_status') throw err;
      }
    }
    return this.cli.callTool<T>(name, args);
  }

  async runCli<T>(args: readonly string[], options?: CliRunOptions): Promise<T> {
    return this.cli.runCli<T>(args, options);
  }
}
