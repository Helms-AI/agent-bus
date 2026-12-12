import { ADDRESS, MAX_MENTIONS, roomAudience } from '../../server/attention';
import type { ActorKind, EnvelopeRecord, IdentityRecord, RoomRecord, UiSnapshot } from './types';

export interface MentionMember {
  readonly address: string;
  readonly label: string;
  readonly kind: ActorKind;
  readonly active: boolean;
  readonly names: readonly string[];
}

export interface MentionToken {
  readonly start: number;
  readonly end: number;
  readonly name: string;
}

export interface MentionPreview {
  readonly members: readonly MentionMember[];
  readonly problem: string | null;
}

const RESERVED = new Set(['all', 'everyone', 'here', 'channel', 'room', 'operator']);

/** Join verified directory entries to actual member mailboxes, including
 * inactive sessions. Viewing presence and an agent's attribution grant nothing. */
export function mentionMembers(
  room: RoomRecord | null,
  identities: readonly IdentityRecord[],
  self: string | null,
): readonly MentionMember[] {
  if (!room?.membersKnown || room.state !== 'open') return [];
  const members: MentionMember[] = [];
  for (const member of room.members) {
    const address = member.address;
    if (member.status !== 'member' || address === self || !ADDRESS.test(address)) continue;
    const candidates = identities.filter((id) => (id.mailbox ?? id.address) === address &&
      !id.needsName && id.presence !== 'viewing' && !id.viewingRoom);
    const first = candidates[0];
    if (!first || candidates.some((id) => id.actorKind !== first.actorKind ||
      (id.actorKind === 'operator' && id.operator?.handle !== first.operator?.handle))) continue;
    const human = first.actorKind === 'operator';
    const label = human ? first.operator?.handle : first.alias || first.agentName;
    const names = new Set([address]);
    for (const id of candidates) {
      names.add(id.address);
      for (const name of human ? [id.operator?.handle] : [id.alias, id.agentName]) {
        if (name && ADDRESS.test(name)) names.add(name);
      }
    }
    members.push({
      address, label: label || address, names: [...names],
      kind: first.actorKind, active: candidates.some((id) => id.active),
    });
  }
  return members;
}

function matches(name: string, members: readonly MentionMember[]): readonly MentionMember[] {
  const key = name.toLowerCase();
  if (RESERVED.has(key)) return [];
  return members.filter((member) => member.names.some((n) => n.toLowerCase() === key));
}

export function insertionName(member: MentionMember, members: readonly MentionMember[]): string {
  return matches(member.label, members).length === 1 ? member.label : member.address;
}

/** Keep offsets in textarea UTF-16 units. Exclude quoted lines, fenced and
 * inline code, escaped text and email addresses. An empty token opens the list. */
export function mentionTokens(text: string): readonly MentionToken[] {
  const result: MentionToken[] = [];
  let quote = '';
  let fence = '';
  let inline = 0;
  let next = 0;
  for (const line of text.split('\n')) {
    const base = next;
    next += line.length + 1;
    const trim = line.trim();
    if (fence) {
      if (trim.startsWith(fence) && [...trim].every((ch) => ch === fence[0])) fence = '';
      continue;
    }
    if (trim.startsWith('>') || /^( {4}|\t)/.test(line)) continue;
    const opening = /^(`{3,}|~{3,})/.exec(trim)?.[0];
    if (opening) {
      fence = opening;
      continue;
    }
    for (let i = 0; i < line.length; i++) {
      const char = line[i]!;
      if (quote) {
        if (char === quote) quote = '';
        continue;
      }
      if (char === '`') {
        const start = i;
        while (line[i + 1] === '`') i++;
        const width = i + 1 - start;
        if (!inline) inline = width;
        else if (width === inline) inline = 0;
        continue;
      }
      if (inline || (i > 0 && !/[\s([{,:;!]/.test(line[i - 1]!))) continue;
      if (char === '"' || char === '“' || char === '‘' || char === "'") {
        quote = char === '“' ? '”' : char === '‘' ? '’' : char;
      } else if (char === '@') {
        const start = i;
        while (i + 1 < line.length && /[A-Za-z0-9_.-]/.test(line[i + 1]!)) i++;
        if (i + 1 < line.length && !/[\s,;:!?)}\]…]/.test(line[i + 1]!)) continue;
        const name = line.slice(start + 1, i + 1).replace(/\.+$/, '');
        if (!name || ADDRESS.test(name)) result.push({ start: base + start, end: base + start + 1 + name.length, name });
      }
    }
  }
  return result;
}

export function previewMentions(text: string, members: readonly MentionMember[]): MentionPreview {
  const selected = new Map<string, MentionMember>();
  for (const { name } of mentionTokens(text)) {
    if (!name) continue;
    const found = matches(name, members);
    if (found.length !== 1) {
      const problem = found.length
        ? `@${name} matches several members. Choose a mailbox from the list.`
        : `@${name} is unavailable. Choose a room member or escape the @ sign with a backslash.`;
      return { members: [], problem };
    }
    const member = found[0]!;
    // Keep the full room's collision check in the preview, even when the
    // writer picked just one of the identically named mailboxes.
    selected.set(member.address, { ...member, label: insertionName(member, members) });
    if (selected.size > MAX_MENTIONS) return { members: [], problem: `Mention up to ${MAX_MENTIONS} mailboxes.` };
  }
  return { members: [...selected.values()], problem: null };
}

export function personalMentions(snapshot: UiSnapshot | null, read: ReadonlySet<string>): readonly EnvelopeRecord[] {
  const self = snapshot?.status.identity;
  if (!self || snapshot?.mode !== 'operator') return [];
  return snapshot.envelopes.filter((env) => roomAudience(env) && env.mentioned && env.mentions?.includes(self)
    && env.signatureState === 'verified' && !env.held && !env.handled && !read.has(env.id) && env.from !== self);
}

/** Keep a canonical address whenever a short label could name another mailbox. */
export function mailboxLabel(address: string, identities: readonly IdentityRecord[]): string {
  const mailbox = (id: IdentityRecord): string => id.mailbox ?? id.address;
  const label = (id: IdentityRecord): string =>
    (id.actorKind === 'operator' ? id.operator?.handle : id.alias) || mailbox(id);
  const first = identities.find((id) => mailbox(id) === address);
  if (!first) return '@' + address;
  const name = label(first);
  const ambiguous = identities.some((id) => mailbox(id) !== address && label(id) === name);
  return '@' + (ambiguous ? address : name);
}
