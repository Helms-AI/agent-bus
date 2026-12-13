// Optional host-side adapter. Its only inputs are the local binding and the
// neutral session-wakeup@1 wire contract. Never construct commands from events.
import { execFile } from 'node:child_process';
import { existsSync, lstatSync, readFileSync, renameSync, writeFileSync } from 'node:fs';
import { join, isAbsolute } from 'node:path';
import { randomUUID } from 'node:crypto';
import { createInterface } from 'node:readline';

type Mode = 'notify' | 'resume' | 'launch';
type State = 'accepted' | 'declined' | 'pending' | 'unknown';
interface Receipt {
  readonly requestId: string;
  readonly state: State;
}
interface Capabilities {
  readonly modes: readonly Mode[];
}
interface Request {
  readonly requestId: string;
  readonly mode: Mode;
}
interface WireError {
  readonly code: string;
  readonly message: string;
  readonly retryable: boolean;
}
type Response =
  | { readonly ok: true; readonly result: Receipt | Capabilities }
  | { readonly ok: false; readonly error: WireError };

function field(value: unknown, key: string): unknown {
  return value && typeof value === 'object' && Object.hasOwn(value, key)
    ? Reflect.get(value, key)
    : undefined;
}

function privateFile(file: string, dir = false): void {
  const info = lstatSync(file);
  if (
    info.uid !== process.getuid?.() ||
    (dir ? !info.isDirectory() : !info.isFile()) ||
    (info.mode & 0o077) !== 0
  )
    throw Error('Unsafe host binding');
}

function enabled(root: string): Mode[] {
  const modes: Mode[] = [];
  const options: Mode[] = ['notify', 'resume', 'launch'];
  for (const mode of options) {
    const target = join(root, mode);
    if (!existsSync(target)) continue;
    privateFile(target);
    if ((lstatSync(target).mode & 0o100) !== 0) modes.push(mode);
  }
  return modes;
}

function receipt(file: string, requestId: string, mode?: Mode): Receipt {
  if (!existsSync(file)) return { requestId, state: 'unknown' };
  privateFile(file);
  const saved: unknown = JSON.parse(readFileSync(file, 'utf8'));
  const state = field(saved, 'state');
  if (mode && field(saved, 'mode') !== mode) throw Error('Conflicting request');
  if (state !== 'pending' && state !== 'declined' && state !== 'accepted') throw Error('Invalid receipt');
  return { requestId, state };
}

async function invoke(root: string, request: Request): Promise<Receipt> {
  const { requestId, mode } = request;
  const file = join(root, requestId + '.json');
  try {
    writeFileSync(file, JSON.stringify({ mode, state: 'pending' }), { mode: 0o600, flag: 'wx' });
  } catch (error) {
    if (field(error, 'code') !== 'EEXIST') throw error;
    return receipt(file, requestId, mode);
  }
  // Preserve an uncertain outcome on timeout instead of launching twice.
  const state = await new Promise<State>((resolve) => {
    const child = execFile(
      join(root, mode),
      [],
      {
        cwd: root,
        timeout: 7000,
        maxBuffer: 4096,
        env: { PATH: '/usr/bin:/bin', HOME: process.env.HOME, SESSION_WAKE_REQUEST_ID: requestId },
      },
      (error) => resolve(!error ? 'accepted' : error.killed ? 'pending' : 'declined'),
    );
    child.stdin?.end();
  });
  const temp = file + '.' + randomUUID();
  writeFileSync(temp, JSON.stringify({ mode, state }), { flag: 'wx', mode: 0o600 });
  renameSync(temp, file);
  return { requestId, state };
}

async function handle(root: string, wire: unknown): Promise<Response> {
  const invalid: Response = {
    ok: false,
    error: { code: 'INVALID_PARAMS', message: 'Invalid request', retryable: false },
  };
  const op = field(wire, 'op');
  const params = field(wire, 'params');
  if (
    field(wire, 'spi') !== '0.2' ||
    field(wire, 'contract') !== 'session-wakeup@1' ||
    typeof field(wire, 'id') !== 'string' ||
    !params ||
    typeof params !== 'object' ||
    Array.isArray(params)
  )
    return invalid;
  const keys = Object.keys(params);
  if (op === 'capabilities') return keys.length ? invalid : { ok: true, result: { modes: enabled(root) } };
  if (op !== 'wake' && op !== 'status')
    return {
      ok: false,
      error: { code: 'UNSUPPORTED_OP', message: 'Unsupported operation', retryable: false },
    };
  const requestId = field(params, 'requestId');
  if (typeof requestId !== 'string' || !/^[a-f0-9]{64}$/.test(requestId)) return invalid;
  const file = join(root, requestId + '.json');
  if (op === 'status') return keys.length === 1 ? { ok: true, result: receipt(file, requestId) } : invalid;
  const mode = field(params, 'mode');
  if (keys.length !== 2 || (mode !== 'notify' && mode !== 'resume' && mode !== 'launch')) return invalid;
  if (existsSync(file)) return { ok: true, result: receipt(file, requestId, mode) };
  if (!enabled(root).includes(mode)) return { ok: true, result: { requestId, state: 'declined' } };
  return { ok: true, result: await invoke(root, { mode, requestId }) };
}

const root = process.argv[2];
if (!root || !isAbsolute(root)) throw Error('Private host directory required');
privateFile(root, true);
for await (const line of createInterface({ input: process.stdin })) {
  let id: unknown;
  let reply: Response;
  try {
    const wire: unknown = JSON.parse(line);
    id = field(wire, 'id');
    reply = await handle(root, wire);
  } catch {
    reply = {
      ok: false,
      error: { code: 'UNAVAILABLE', message: 'Cannot verify the local receipt', retryable: true },
    };
  }
  console.log(
    JSON.stringify({
      spi: '0.2',
      id: typeof id === 'string' ? id : null,
      provider: 'local-session',
      ...reply,
    }),
  );
}
