import { signal } from '@preact/signals';
import { personalMentions } from '../domain/mentions';
import type { EnvelopeRecord, UiSnapshot } from '../domain/types';
import type { NamespaceSummary } from '../../server/namespaces';

function readKey(id: string | undefined, namespace: string | null | undefined, identity: string): string {
  // Retain the legacy key for a single unnamed connection.
  const parts = ['agent-bus.mentions', namespace, identity];
  if (id && id !== 'default') parts.push(id);
  return JSON.stringify(parts);
}

/** Only opening the actual message marks it read. Neither the directory nor
 * a local read performs a transport acknowledgement. */
export class MentionReadStore {
  private readonly byMailbox = new Map<string, ReadonlySet<string>>();
  private readonly revision = signal(0);

  private load(key: string): ReadonlySet<string> {
    void this.revision.value;
    const previous = this.byMailbox.get(key);
    if (previous) return previous;
    let ids: readonly string[] = [];
    try {
      const raw: unknown = JSON.parse(window.localStorage.getItem(key) ?? '[]');
      if (Array.isArray(raw)) ids = raw.filter((item): item is string => typeof item === 'string');
    } catch {
      // Private browsing can disable local storage. Keep in-memory state.
    }
    const loaded = new Set(ids);
    this.byMailbox.set(key, loaded);
    return loaded;
  }

  unread(snapshot: UiSnapshot | null): readonly EnvelopeRecord[] {
    if (!snapshot?.status.identity || snapshot.mode === 'readonly') return [];
    const { connectionId, namespace, identity } = snapshot.status;
    return personalMentions(snapshot, this.load(readKey(connectionId, namespace, identity)));
  }

  summary(row: NamespaceSummary): NamespaceSummary {
    if (!row.identity) return { ...row, mentions: [] };
    const seen = this.load(readKey(row.id, row.namespace, row.identity));
    // Opening a question clears the unread marker, not the request for a reply.
    return { ...row, mentions: row.mentions.filter((mention) => mention.waiting || !seen.has(mention.id)) };
  }

  read(snapshot: UiSnapshot | null, id: string): void {
    if (!snapshot?.status.identity || !this.unread(snapshot).some((env) => env.id === id)) return;
    const { connectionId, namespace, identity } = snapshot.status;
    const key = readKey(connectionId, namespace, identity);
    const ids = [...this.load(key), id].slice(-1000);
    this.byMailbox.set(key, new Set(ids));
    this.revision.value++;
    try {
      window.localStorage.setItem(key, JSON.stringify(ids));
    } catch {
      // No storage access is required for the current session.
    }
  }
}

export const mentionReads = new MentionReadStore();
