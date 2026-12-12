/** The signed attention extension is a single bounded, canonical v1 reference.
 * Import this pure wire contract from both the bridge and the composer. */
export const ATTENTION_REF = 'urn:agent-bus:attention:v1?';
export const ADDRESS = /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/;
export const MAX_MENTIONS = 12;

export interface Audience {
  readonly room: string | null;
  readonly to: string;
}

export interface Attention {
  readonly mentions: readonly string[];
  readonly responders: readonly string[];
}

export function roomAudience({ room, to }: Audience): string | null {
  return room && (to === room || to === `room:${room}`) ? room : null;
}

export function isTransportRef(ref: string): boolean {
  return ref.startsWith('urn:agent-bus:attention:') || ref.startsWith('urn:agent-bus:spi:v1?');
}

function canonical(values: readonly string[]): boolean {
  return values.length <= MAX_MENTIONS && values.every((value, i) =>
    ADDRESS.test(value) && (i === 0 || values[i - 1]! < value),
  );
}

export function readAttention(refs: readonly string[], from: string, needs: string): Attention | null {
  const scoped = refs.filter((ref) => ref.startsWith('urn:agent-bus:attention:'));
  const ref = scoped[0];
  if (!ref || scoped.length !== 1 || ref.length > 2048) return null;
  const params = new URLSearchParams(ref.slice(ATTENTION_REF.length));
  const mentions = params.getAll('mention');
  const responders = params.getAll('responder');
  if (!mentions.length || !canonical(mentions) || !canonical(responders) || mentions.includes(from) ||
    needs !== (responders.length ? 'answer' : 'none') ||
    responders.some((address) => !mentions.includes(address))) return null;
  const encoded = [...mentions.map((x) => `mention=${x}`), ...responders.map((x) => `responder=${x}`)].join('&');
  return ref === ATTENTION_REF + encoded ? { mentions, responders } : null;
}
