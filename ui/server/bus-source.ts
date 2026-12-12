import { execFile, spawn, type ChildProcessWithoutNullStreams } from 'node:child_process';
import { promisify } from 'node:util';
import { parseOperatorHandle, type UiConfig } from './config.js';
import { scrubText } from './scrub.js';

const execFileAsync = promisify(execFile);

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
  status: (a) => (a['no_register'] ? ['status', '--no-register'] : ['status']),
  identity_list: () => ['identity', 'list'],
  room_list: (a) => [
    'room',
    'list',
    ...(a['state'] === 'archived' ? ['--state', 'archived'] : ['--all']),
    ...(a['no_register'] ? ['--no-register'] : []),
  ],
  room_members: (a) => ['room', 'members', String(a['name'] ?? a['room'] ?? '')],
  inbox: (a) => {
    const out = ['inbox'];
    if (a['all']) out.push('--all');
    if (a['peek']) out.push('--peek');
    if (typeof a['limit'] === 'number') out.push('--limit', String(a['limit']));
    return out;
  },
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
  if (config.mode === 'readonly') {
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
    const linked = !config.trustProxy && !config.operatorHeader && !config.operatorNameHeader &&
      baseEnv['AGENT_BUS_ACTOR_KIND'] === 'operator' &&
      parseOperatorHandle(baseEnv['AGENT_BUS_OPERATOR_HANDLE']) === handle &&
      handle === config.configuredOperator?.handle;
    out['AGENT_BUS_SESSION_ID'] = linked && pin?.trim() ? pin : `ui-operator-${handle}`;
    if (!out['AGENT_BUS_HOST']) out['AGENT_BUS_HOST'] = 'operator';
  } else {
    delete out['AGENT_BUS_SESSION_ID'];
  }
  return out;
}

export class CliBusSource implements BusSource {
  readonly kind = 'cli' as const;
  private readonly config: UiConfig;

  constructor(config: UiConfig) {
    this.config = config;
  }

  async start(): Promise<void> {}
  async stop(): Promise<void> {}

  onResourceUpdated(_handler: (uri: string) => void): () => void {
    return () => {};
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    const mapper = TOOL_TO_CLI[name];
    if (!mapper) {
      throw new Error(`CLI fallback does not support tool "${name}"`);
    }
    const cliArgs = mapper(args);
    return this.runCli<T>(cliArgs, { allowExit4: name === 'doctor' || name === 'extension_health' });
  }

  async runCli<T>(args: readonly string[], options: CliRunOptions = {}): Promise<T> {
    const fullArgs: string[] = [];
    if (this.config.profile) {
      fullArgs.push('--profile', this.config.profile);
    }
    fullArgs.push(...args, '--json');

    const env = buildBusChildEnv(this.config, process.env, options.envExtra);

    try {
      const { stdout } = await execFileAsync(this.config.busBin, fullArgs, {
        env,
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
  private readonly pending = new Map<number, PendingRpc>();
  private readonly listeners = new Set<(uri: string) => void>();
  private lineBuffer = '';
  private stopped = false;
  private readyPromise: Promise<void> | null = null;
  private restartTimer: ReturnType<typeof setTimeout> | null = null;

  constructor(config: UiConfig, cliFallback: CliBusSource) {
    this.config = config;
    this.cliFallback = cliFallback;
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
    this.rejectAllPending(new Error('MCP source stopped'));
    if (this.child) {
      this.child.kill('SIGTERM');
      this.child = null;
    }
    this.readyPromise = null;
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
    const res = (await this.rpc('tools/call', { name, arguments: args }, 12000)) as {
      isError?: boolean;
      content?: Array<{ type?: string; text?: string }>;
    };
    return unwrapMcpToolResult<T>(name, res);
  }

  private async ensureConnected(): Promise<void> {
    if (this.child && this.readyPromise) {
      return this.readyPromise;
    }
    this.readyPromise = this.spawnAndHandshake();
    try {
      await this.readyPromise;
    } catch (err) {
      this.readyPromise = null;
      throw err;
    }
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
    this.lineBuffer = '';

    child.stdout.setEncoding('utf8');
    child.stdout.on('data', (chunk: string) => {
      this.lineBuffer += chunk;
      const lines = this.lineBuffer.split('\n');
      this.lineBuffer = lines.pop() ?? '';
      for (const line of lines) {
        const trimmed = line.trim();
        if (trimmed) this.handleLine(trimmed);
      }
    });

    child.stderr.on('data', () => {
      // ignore diagnostic stderr to keep stdio clean
    });

    child.on('exit', () => {
      if (this.child === child) {
        this.child = null;
        this.readyPromise = null;
      }
      this.rejectAllPending(new Error('MCP subprocess exited'));
      if (!this.stopped && !this.restartTimer) {
        this.restartTimer = setTimeout(() => {
          this.restartTimer = null;
          void this.ensureConnected().catch(() => {});
        }, 2000);
      }
    });

    child.on('error', (err) => {
      this.rejectAllPending(new Error(scrubText(err.message)));
    });

    await this.rpc(
      'initialize',
      {
        protocolVersion: '2025-11-25',
        capabilities: {},
        clientInfo: { name: 'agent-bus-ui', version: '2.5.1' },
      },
      10000,
    );

    this.notify('notifications/initialized', {});

    // Subscribe to push resources (best effort; non-fatal if mode is local or unconfigured)
    for (const uri of ['agent-bus://inbox/unread', 'agent-bus://protocol/active']) {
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
      const timer = setTimeout(() => {
        this.pending.delete(id);
        reject(new Error(`MCP request "${method}" timed out`));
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

    if (typeof msg.id === 'number') {
      const slot = this.pending.get(msg.id);
      if (!slot) return;
      clearTimeout(slot.timer);
      this.pending.delete(msg.id);
      if (msg.error) {
        slot.reject(new Error(scrubText(msg.error.message ?? 'MCP error')));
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
  private mcpHealthy = false;

  constructor(config: UiConfig) {
    this.cli = new CliBusSource(config);
    this.mcp = new McpBusSource(config, this.cli);
  }

  get kind(): 'mcp' | 'cli' {
    return this.mcpHealthy ? 'mcp' : 'cli';
  }

  async start(): Promise<void> {
    try {
      await this.mcp.start();
      this.mcpHealthy = true;
    } catch {
      this.mcpHealthy = false;
    }
  }

  async stop(): Promise<void> {
    await this.mcp.stop();
    await this.cli.stop();
  }

  onResourceUpdated(handler: (uri: string) => void): () => void {
    return this.mcp.onResourceUpdated(handler);
  }

  async callTool<T>(name: string, args: Record<string, unknown> = {}): Promise<T> {
    if (this.mcpHealthy) {
      try {
        return await this.mcp.callTool<T>(name, args);
      } catch (err) {
        if (name === 'nats_grants' || name === 'extension_supervisor_status') {
          throw err;
        }
        // Fallback to CLI when MCP cannot answer
        try {
          return await this.cli.callTool<T>(name, args);
        } catch {
          throw err;
        }
      }
    }
    return this.cli.callTool<T>(name, args);
  }

  async runCli<T>(args: readonly string[], options?: CliRunOptions): Promise<T> {
    return this.cli.runCli<T>(args, options);
  }
}
