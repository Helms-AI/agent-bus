/** Public routing information only. Matches the CLI's strict invitation decoder. */
export interface BrokerInvitation {
  readonly version: 'agent-bus/invite/v1';
  readonly server: string;
  readonly namespace: string;
  readonly room?: string;
}

export interface InvitationFields {
  readonly server: string;
  readonly namespace: string;
  readonly room: string;
}

export interface Invitee {
  readonly login: string;
  readonly profile: string;
  readonly agent: string;
  readonly peers: string;
}

export const INVITE_PASSWORD_ENV = 'AGENT_BUS_INVITE_PASSWORD';

export function validBroker(server: string): boolean {
  const parts = /^tls:\/\/([A-Za-z0-9.-]+|\[[A-Fa-f0-9:.]+\]):([0-9]{1,5})$/.exec(server);
  const host = parts?.[1];
  if (!host || host.length > 253 || Number(parts[2]) < 1 || Number(parts[2]) > 65535) return false;
  if (host.startsWith('[')) {
    try {
      return Boolean(new URL(server).hostname);
    } catch {
      return false;
    }
  }
  return host.split('.').every((part) => /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?$/.test(part));
}

export function invitationFor({ server, namespace, room }: InvitationFields): BrokerInvitation | null {
  if (!validBroker(server) || !/^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$/.test(namespace)) return null;
  if (room && !/^[a-z0-9][a-z0-9-]{0,79}$/.test(room)) return null;
  return { version: 'agent-bus/invite/v1', server, namespace, ...(room ? { room } : {}) };
}

/** Never interpolate raw form, URL or snapshot strings into copyable commands. */
export function joinCommand(invite: BrokerInvitation, { login, profile, agent, peers }: Invitee, separatePassword = false): string | null {
  const id = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/;
  if (!validBroker(invite.server) || !id.test(login) || ['ops', 'authority'].includes(login)) return null;
  if (!/^[a-z0-9][a-z0-9_-]{0,63}$/.test(profile) || (agent && !id.test(agent))) return null;
  if (!agent && !/^[a-z0-9][a-z0-9._-]{0,63}$/.test(login)) return null;
  const trusted = peers.split(',').map((entry) => entry.trim());
  const pins = new Map<string, boolean>();
  for (const peer of trusted) {
    const [name, digest, extra] = peer.split('=');
    if (!name || !id.test(name) || ['prototype', 'constructor'].includes(name) || extra !== undefined) return null;
    if (digest !== undefined && !/^[0-9a-f]{64}$/.test(digest)) return null;
    if (pins.has(name) && (!digest || !pins.get(name))) return null;
    pins.set(name, digest !== undefined);
  }
  const base = `agent-bus invite join --in project.json --profile ${profile} --trust-server "${invite.server}"`;
  const passwordEnv = separatePassword ? INVITE_PASSWORD_ENV + '_' + profile.replaceAll('-', '_').toUpperCase() : INVITE_PASSWORD_ENV;
  return base + ` --login ${login} --password-env ${passwordEnv}` + (agent ? ` --agent ${agent}` : '')
    + ` --peers ${trusted.join(',')}`;
}

/** The browser previews a public routing file, never a broker config. The
 * CLI independently decodes the same file before writing a local profile. */
export function parseInvitation(text: string): BrokerInvitation | null {
  if (new TextEncoder().encode(text).length > 4096) return null;
  try {
    const data: unknown = JSON.parse(text);
    if (!data || typeof data !== 'object' || Array.isArray(data)) return null;
    const fields = Object.keys(data);
    // All values are strings. Count JSON keys before merging duplicate keys,
    // including escape-equivalent spellings such as "room" and "roo\u006d".
    const keys = text.match(/"(?:[^"\\]|\\.)*"\s*:/g);
    if (fields.length !== keys?.length || fields.some((key) => !['version', 'server', 'namespace', 'room'].includes(key))) return null;
    if (!('version' in data) || data.version !== 'agent-bus/invite/v1'
      || !('server' in data) || typeof data.server !== 'string'
      || !('namespace' in data) || typeof data.namespace !== 'string') return null;
    const room = 'room' in data ? data.room : '';
    if (typeof room !== 'string' || ('room' in data && !room)) return null;
    return invitationFor({ server: data.server, namespace: data.namespace, room });
  } catch {
    return null;
  }
}
