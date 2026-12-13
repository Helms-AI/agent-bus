import fs from 'node:fs';
import path from 'node:path';
import { randomUUID } from 'node:crypto';
import type { UiConfig } from './config.js';
import type { OperatorAttribution } from './types.js';

export type WakeMode = 'off' | 'notify' | 'resume' | 'launch';
export interface WakePolicy {
  readonly mentions: WakeMode;
  readonly requests: WakeMode;
}
export interface WakeView extends WakePolicy {
  readonly target: string;
  readonly online: boolean;
  readonly modes: readonly WakeMode[];
  readonly state: string;
}

function privatePath(file: string, directory: boolean): void {
  const info = fs.lstatSync(file);
  if (
    (directory ? !info.isDirectory() : !info.isFile()) ||
    info.uid !== process.getuid?.() ||
    info.mode & 0o077
  )
    throw Error('Unsafe wake state');
}
function read(file: string): unknown {
  if (!fs.existsSync(file)) return null;
  privatePath(file, false);
  return JSON.parse(fs.readFileSync(file, 'utf8'));
}
function prop(value: unknown, key: string): unknown {
  return value && typeof value === 'object' && Object.hasOwn(value, key)
    ? Reflect.get(value, key)
    : undefined;
}
function mode(value: unknown): value is WakeMode {
  return value === 'off' || value === 'notify' || value === 'resume' || value === 'launch';
}

// Only fixed, server-authorized bindings may be projected to a local operator.
export function wakeView(
  config: UiConfig,
  operator: OperatorAttribution | null,
  profile: string,
  namespace: string | null,
  update?: unknown,
): WakeView | null {
  const root = process.env['AGENT_BUS_WAKE_DIR'];
  if (
    !root ||
    !path.isAbsolute(root) ||
    !namespace ||
    !operator ||
    config.mode !== 'operator' ||
    config.trustProxy ||
    config.configuredOperator?.handle !== operator.handle ||
    !['127.0.0.1', 'localhost', '::1'].includes(config.host)
  )
    return null;
  const targets = (process.env['AGENT_BUS_UI_WAKE_TARGETS'] ?? '')
    .split(',')
    .filter((id) => id.startsWith(profile + '.'));
  const target = targets[0];
  if (
    !target ||
    targets.length !== 1 ||
    !/^[a-z0-9][a-z0-9_-]{0,63}\.(agent|operator)\.[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(target)
  )
    return null;
  const directory = path.join(root, target);
  privatePath(root, true);
  privatePath(directory, true);
  const binding = read(path.join(directory, 'binding.json'));
  const kind = prop(binding, 'kind');
  const endpoint = prop(binding, 'endpoint');
  if (
    prop(binding, 'namespace') !== namespace ||
    prop(binding, 'profile') !== profile ||
    target !== [profile, kind, endpoint].join('.') ||
    (kind === 'operator' && endpoint !== operator.handle)
  )
    return null;
  const heartbeat = read(path.join(directory, 'heartbeat.json'));
  const allowed = prop(heartbeat, 'allowed');
  if (!Array.isArray(allowed) || !allowed.every(mode)) return null;
  const modes: WakeMode[] = ['off', ...allowed.filter((m) => kind === 'agent' || m === 'notify')];
  const file = path.join(directory, 'preferences.json');
  const prefs = update ??
    read(file) ?? { mentions: 'notify', requests: modes.includes('resume') ? 'resume' : 'notify' };
  const mentions = prop(prefs, 'mentions');
  const requests = prop(prefs, 'requests');
  if (
    !mode(mentions) ||
    !mode(requests) ||
    mentions === 'launch' ||
    !modes.includes(mentions) ||
    !modes.includes(requests)
  )
    return null;
  if (update !== undefined) {
    if (prop(update, 'target') !== target || prop(update, 'namespace') !== namespace) return null;
    const tmp = file + '.' + randomUUID();
    fs.writeFileSync(tmp, JSON.stringify({ mentions, requests }), { mode: 0o600, flag: 'wx' });
    fs.renameSync(tmp, file);
  }
  const receipts = prop(read(path.join(directory, 'checkpoint.json')), 'receipts');
  const state = Array.isArray(receipts) ? prop(receipts.at(-1), 'state') : null;
  const at = prop(heartbeat, 'at');
  return {
    target,
    modes,
    mentions,
    requests,
    online: prop(heartbeat, 'online') === true && typeof at === 'number' && Date.now() - at < 45000,
    state:
      typeof state === 'string' && ['queued', 'requested', 'accepted', 'pending', 'declined'].includes(state)
        ? state
        : 'No requests',
  };
}
