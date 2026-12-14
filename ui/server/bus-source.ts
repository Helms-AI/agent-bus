import { execFile } from 'node:child_process';
import { promisify } from 'node:util';
import { parseOperatorHandle, type UiConfig } from './config.js';
import { OperatorClient, UnsupportedTool, readTimeout } from './operator-client.js';
import { openOperatorProcess } from './operator-node.js';
import { scrubText } from './scrub.js';

const execFileAsync = promisify(execFile);
const maxCliReads = 4;

interface QueuedRead {
  readonly start: () => void;
  readonly reject: (error: Error) => void;
}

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

export { unwrapMcpToolResult } from './operator-client.js';

export class McpBusSource extends OperatorClient implements BusSource {
  readonly kind = 'mcp' as const;
  private readonly cliFallback: CliBusSource;

  constructor(config: UiConfig, cliFallback: CliBusSource) {
    super({
      connect: observer => openOperatorProcess({
        executable: config.busBin,
        profile: config.profile,
        environment: buildBusChildEnv(config),
      }, observer),
      resources: ['agent-bus://inbox/unread', 'agent-bus://protocol/active', 'agent-bus://operator/room-membership',
        'agent-bus://operator/mailbox-dispositions'],
    });
    this.cliFallback = cliFallback;
  }

  async runCli<T>(args: readonly string[], options?: CliRunOptions): Promise<T> {
    return this.cliFallback.runCli<T>(args, options);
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
