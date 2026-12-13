// Run one process per trusted connection. The host owns its session and decides
// what to do with a wake request. No envelope text leaves the inbox reader.
import { createHash, randomUUID } from 'node:crypto';
import { spawn, execFile } from 'node:child_process';
import { existsSync, lstatSync, mkdirSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { isAbsolute, join } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';

type Mode = 'notify' | 'resume' | 'launch';
type Choice = Mode | 'off';
type State = 'queued' | 'requested' | 'pending' | 'accepted' | 'declined';
interface Policy {
  readonly mentions: Choice;
  readonly requests: Choice;
}
interface Connection {
  readonly directory: string;
  readonly profile: string;
  readonly endpoint: string;
  readonly kind: 'agent' | 'operator';
  readonly namespace: string;
  readonly binary: string;
  readonly provider: string;
  readonly allowed: readonly Mode[];
  readonly since: number;
}
interface Receipt {
  readonly id: string;
  readonly mode: Mode;
  readonly state: State;
}
interface Checkpoint {
  readonly cursor: string;
  readonly receipts: readonly Receipt[];
}
type Call = (op: string, params: Params) => Promise<unknown>;
type Params =
  | { readonly mentionedOnly: true; readonly cursor?: string; readonly limit: number }
  | { readonly requestId: string; readonly mode?: Mode }
  | Readonly<Record<string, never>>;
interface Ports {
  readonly inbox: Call;
  readonly host: Call;
}
interface Notice {
  readonly id: string;
  readonly request: boolean;
  readonly timestamp: number;
  readonly expires: number;
}

function field(value: unknown, key: string): unknown {
  return value && typeof value === 'object' && Object.hasOwn(value, key)
    ? Reflect.get(value, key)
    : undefined;
}

function isMode(value: unknown): value is Mode {
  return value === 'notify' || value === 'resume' || value === 'launch';
}

function isChoice(value: unknown): value is Choice {
  return value === 'off' || isMode(value);
}

function isReceipt(value: unknown): value is Receipt {
  const id = field(value, 'id');
  const state = field(value, 'state');
  return (
    typeof id === 'string' &&
    /^[a-f0-9]{64}$/.test(id) &&
    isMode(field(value, 'mode')) &&
    typeof state === 'string' &&
    ['queued', 'requested', 'pending', 'accepted', 'declined'].includes(state)
  );
}

function load(file: string): unknown {
  if (!existsSync(file)) return undefined;
  const info = lstatSync(file);
  if (!info.isFile() || info.uid !== process.getuid?.() || info.mode & 0o077) throw Error('Unsafe state');
  return JSON.parse(readFileSync(file, 'utf8'));
}

function save(file: string, value: object): void {
  const temp = file + '.' + randomUUID();
  writeFileSync(temp, JSON.stringify(value), { mode: 0o600, flag: 'wx' });
  renameSync(temp, file);
}

function privateDir(path: string): void {
  const info = lstatSync(path);
  if (!info.isDirectory() || info.uid !== process.getuid?.() || info.mode & 0o077)
    throw Error('Private directory required');
}

function policy(c: Connection): Policy {
  const raw = load(join(c.directory, 'preferences.json'));
  if (raw === undefined)
    return { mentions: 'notify', requests: c.allowed.includes('resume') ? 'resume' : 'notify' };
  const mentions = field(raw, 'mentions');
  const requests = field(raw, 'requests');
  if (!isChoice(mentions) || !isChoice(requests) || mentions === 'launch') throw Error('Invalid preferences');
  return { mentions, requests };
}

function notice(value: unknown, endpoint: string): Notice {
  const id = field(value, 'id');
  const timestamp = field(value, 'timestamp');
  const mentions = field(value, 'mentions');
  const responders = field(value, 'responders');
  const ttl = field(value, 'ttlSeconds');
  const deadline = field(value, 'deadline');
  if (
    typeof id !== 'string' ||
    !id ||
    typeof timestamp !== 'string' ||
    !Number.isFinite(Date.parse(timestamp)) ||
    !Array.isArray(mentions) ||
    !mentions.includes(endpoint) ||
    (responders !== undefined && !Array.isArray(responders))
  )
    throw Error('Unbound notification');
  return {
    id,
    request: Array.isArray(responders) && responders.includes(endpoint),
    timestamp: Date.parse(timestamp),
    expires: Math.min(
      typeof ttl === 'number' && ttl > 0 ? Date.parse(timestamp) + ttl * 1000 : Infinity,
      typeof deadline === 'string' && deadline ? Date.parse(deadline) : Infinity,
    ),
  };
}

function transport(command: string, args: string[], contract: string, env: NodeJS.ProcessEnv): Call {
  return async (op, params) => {
    const id = randomUUID();
    const output = await new Promise<string>((resolve, reject) => {
      const child = execFile(
        command,
        args,
        { env, timeout: 10000, maxBuffer: 4194304, encoding: 'utf8' },
        (error, stdout) => (error ? reject(Error('Connection unavailable')) : resolve(stdout)),
      );
      child.stdin?.on('error', reject);
      child.stdin?.end(JSON.stringify({ spi: '0.2', contract, id, op, params }) + '\n');
    });
    const response: unknown = JSON.parse(output);
    if (field(response, 'id') !== id || field(response, 'spi') !== '0.2' || field(response, 'ok') !== true)
      throw Error('Invalid response');
    return field(response, 'result');
  };
}

export async function reconcile(c: Connection, ports: Ports): Promise<void> {
  const file = join(c.directory, 'checkpoint.json');
  const raw = load(file);
  const cursor = raw === undefined ? '' : field(raw, 'cursor');
  const saved: unknown = raw === undefined ? [] : field(raw, 'receipts');
  if (typeof cursor !== 'string' || !Array.isArray(saved) || !saved.every(isReceipt))
    throw Error('Invalid checkpoint');
  const receipts: Receipt[] = [...saved];
  const commit = (position: string): void => save(file, { cursor: position, receipts } satisfies Checkpoint);
  const status = await ports.inbox('status', {});
  if (
    field(status, 'connected') !== true ||
    field(status, 'endpoint') !== c.endpoint ||
    field(status, 'actorKind') !== c.kind
  )
    throw Error('Session mismatch');
  const page = await ports.inbox('inbox', { mentionedOnly: true, limit: 40, ...(cursor ? { cursor } : {}) });
  const messages = field(page, 'messages');
  const next = field(page, 'nextCursor');
  if (!Array.isArray(messages) || typeof next !== 'string' || !next) throw Error('Invalid inbox page');
  let retry = false;
  for (const message of messages) {
    const item = notice(message, c.endpoint);
    if (
      item.timestamp < c.since ||
      !(item.expires > Date.now()) ||
      field(message, 'disposition') === 'deferred'
    )
      continue;
    const id = createHash('sha256')
      .update(JSON.stringify([c.profile, c.namespace, c.kind, c.endpoint, item.id]))
      .digest('hex');
    const prior = receipts.find((r) => r.id === id);
    if (prior?.state === 'accepted' || prior?.state === 'declined') continue;
    const choices = policy(c);
    const mode = item.request ? choices.requests : choices.mentions;
    if (mode === 'off') continue;
    if (
      !c.allowed.includes(mode) ||
      (c.kind === 'operator' && mode !== 'notify') ||
      (prior && prior.mode !== mode)
    ) {
      throw Error('Local mode not authorized');
    }
    const record = (state: State): void => {
      const index = receipts.findIndex((r) => r.id === id);
      if (index >= 0) receipts.splice(index, 1);
      receipts.push({ id, mode, state });
      commit(cursor);
    };
    try {
      if (!prior) record('queued');
      let result: unknown;
      if (prior && prior.state !== 'queued') {
        result = await ports.host('status', { requestId: id });
        if (field(result, 'requestId') !== id) throw Error('Receipt mismatch');
      }
      if (!result || field(result, 'state') === 'unknown') {
        const modes = field(await ports.host('capabilities', {}), 'modes');
        if (!Array.isArray(modes) || !modes.includes(mode)) {
          retry = true;
          continue;
        }
        record('requested');
        result = await ports.host('wake', { requestId: id, mode });
      }
      const state = field(result, 'state');
      if (
        field(result, 'requestId') !== id ||
        (state !== 'accepted' && state !== 'declined' && state !== 'pending')
      )
        throw Error('Invalid receipt');
      record(state);
      if (state === 'pending') retry = true;
    } catch {
      retry = true;
    }
  }
  if (!retry) {
    receipts.splice(0, Math.max(0, receipts.length - 80));
    commit(next);
  } else throw Error('Reconciliation pending');
}

function connection(args: readonly string[]): Connection {
  const [profile, namespace, kind, endpoint, provider, permission = 'notify'] = args;
  const binary = process.env.AGENT_BUS_BIN;
  const root = process.env.AGENT_BUS_WAKE_DIR;
  const allowed = permission.split(',');
  if (
    !root ||
    !isAbsolute(root) ||
    !binary ||
    !isAbsolute(binary) ||
    !provider ||
    !isAbsolute(provider) ||
    !profile ||
    !/^[a-z0-9][a-z0-9_-]{0,63}$/.test(profile) ||
    !namespace ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$/.test(namespace) ||
    !endpoint ||
    !/^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$/.test(endpoint) ||
    (kind !== 'agent' && kind !== 'operator') ||
    !allowed.every(isMode) ||
    !allowed.includes('notify') ||
    (kind === 'operator' && allowed.length !== 1)
  )
    throw Error('Invalid local configuration');
  privateDir(root);
  const directory = join(root, profile + '.' + kind + '.' + endpoint);
  if (!existsSync(directory)) mkdirSync(directory, { mode: 0o700 });
  privateDir(directory);
  const file = join(directory, 'binding.json');
  if (!existsSync(file)) {
    const since = process.env.AGENT_BUS_WAKE_SINCE
      ? Date.parse(process.env.AGENT_BUS_WAKE_SINCE)
      : Date.now();
    if (!Number.isFinite(since)) throw Error('Invalid starting time');
    writeFileSync(file, JSON.stringify({ namespace, profile, kind, endpoint, since, provider }), {
      flag: 'wx',
      mode: 0o600,
    });
  }
  const binding = load(file);
  const since = field(binding, 'since');
  if (
    typeof since !== 'number' ||
    field(binding, 'namespace') !== namespace ||
    field(binding, 'profile') !== profile ||
    field(binding, 'kind') !== kind ||
    field(binding, 'endpoint') !== endpoint ||
    field(binding, 'provider') !== provider
  )
    throw Error('Binding changed');
  return { profile, namespace, kind, endpoint, directory, provider, allowed, binary, since };
}

async function listen(c: Connection): Promise<void> {
  const env = { ...process.env, AGENT_BUS_PROFILE: c.profile, AGENT_BUS_ACTOR_KIND: c.kind };
  const flags = ['--profile', c.profile];
  const ports: Ports = {
    inbox: transport(c.binary, [...flags, 'spi', 'exec'], 'agent-messaging@1', env),
    host: transport(c.provider, [], 'session-wakeup@1', { HOME: process.env.HOME, PATH: '/usr/bin:/bin' }),
  };
  let stopped = false;
  let retry = 1000;
  let signal: (() => void) | undefined;
  let dirty = true;
  let child: ReturnType<typeof spawn> | undefined;
  const trigger = (): void => {
    dirty = true;
    signal?.();
  };
  const stop = (): void => {
    stopped = true;
    child?.kill();
    trigger();
  };
  process.once('SIGINT', stop);
  process.once('SIGTERM', stop);
  const heartbeat = (online: boolean): void =>
    save(join(c.directory, 'heartbeat.json'), { online, at: Date.now(), allowed: c.allowed });
  try {
    while (!stopped) {
      if (!child) {
        const watcher = spawn(c.binary, [...flags, 'spi', 'watch-events', '--mentioned-only'], {
          env,
          stdio: ['ignore', 'pipe', 'ignore'],
        });
        child = watcher;
        watcher.stdout.on('data', trigger);
        const ended = (): void => {
          if (child === watcher) {
            child = undefined;
            trigger();
          }
        };
        watcher.once('error', ended);
        watcher.once('close', ended);
      }
      dirty = false;
      try {
        await reconcile(c, ports);
        heartbeat(Boolean(child));
        retry = 1000;
      } catch {
        heartbeat(false);
        retry = Math.min(30000, retry * 2);
      }
      if (!stopped && (!child || retry > 1000)) await delay(retry);
      else if (!stopped && !dirty)
        await new Promise<void>((resolve) => {
          const timer = setTimeout(resolve, 15000);
          signal = () => {
            clearTimeout(timer);
            resolve();
          };
        });
      signal = undefined;
    }
  } finally {
    child?.kill();
    heartbeat(false);
  }
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    await listen(connection(process.argv.slice(2)));
  } catch {
    console.error('Wake listener stopped. Check the private connection binding.');
    process.exitCode = 1;
  }
}
