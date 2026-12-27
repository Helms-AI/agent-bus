import { AGENT_RE } from '../envelope.mjs';
import { BusError } from '../errors.mjs';

export const DEFAULT_NAMESPACE = 'agent_bus';
export const MAX_BODY = 65536;
export const PAGE_SIZE = 64;

export function subjects(namespace = DEFAULT_NAMESPACE) {
  if (typeof namespace !== 'string' || !/^[A-Za-z][A-Za-z0-9_-]{0,47}$/.test(namespace)) {
    throw new BusError('bad_config', 'NATS namespace must be a single 1–48 character subject token starting with a letter');
  }
  return { namespace, stream: 'ABUS_' + namespace, events: namespace + '.events',
    rpc: namespace + '.rpc.', reply: namespace + '.reply.', wake: namespace + '.wake.',
    presence: namespace + '.presence.' };
}

export function agentToken(agent) {
  if (typeof agent !== 'string' || !AGENT_RE.test(agent)) throw new BusError('bad_address', 'invalid NATS agent address');
  return Buffer.from(agent).toString('hex');
}

export function tokenAgent(token) {
  if (!/^(?:[a-f0-9]{2}){1,64}$/.test(token)) return null;
  const name = Buffer.from(token, 'hex').toString();
  return AGENT_RE.test(name) && agentToken(name) === token ? name : null;
}

export function checkCursor(cursor) {
  if (cursor === undefined || cursor === null) return 0;
  if (typeof cursor !== 'string' || !/^\d{1,16}$/.test(cursor) || !Number.isSafeInteger(Number(cursor))) {
    throw new BusError('bad_cursor', 'invalid NATS history cursor');
  }
  return Number(cursor);
}

export const cursorFor = (seq) => String(seq).padStart(16, '0');
