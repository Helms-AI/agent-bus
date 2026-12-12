import { signal } from '@preact/signals';
import { personalMentions } from '../domain/mentions';
import type { EnvelopeRecord, UiSnapshot } from '../domain/types';

/** Only an explicit jump or opening details marks a mention read locally.
 * This never acknowledges or answers a bus request. */
export class MentionReadStore {
  private readonly seen = signal<ReadonlySet<string>>(new Set());
  private key = '';

  private load(snapshot: UiSnapshot): void {
    const key = JSON.stringify(['agent-bus.mentions', snapshot.status.namespace, snapshot.status.identity]);
    if (this.key === key) return;
    this.key = key;
    let ids: readonly string[] = [];
    try {
      const raw: unknown = JSON.parse(window.localStorage.getItem(key) ?? '[]');
      if (Array.isArray(raw)) ids = raw.filter((item): item is string => typeof item === 'string');
    } catch {
      // Private browsing can disable local storage. Keep in-memory state.
    }
    this.seen.value = new Set(ids);
  }

  unread(snapshot: UiSnapshot | null): readonly EnvelopeRecord[] {
    if (!snapshot?.status.identity || snapshot.mode === 'readonly') return [];
    this.load(snapshot);
    return personalMentions(snapshot, this.seen.value);
  }

  read(snapshot: UiSnapshot | null, id: string): void {
    if (!this.unread(snapshot).some((env) => env.id === id)) return;
    const ids = [...this.seen.value, id].slice(-1000);
    this.seen.value = new Set(ids);
    try {
      window.localStorage.setItem(this.key, JSON.stringify(ids));
    } catch {
      // No storage access is required for the current session.
    }
  }
}

export const mentionReads = new MentionReadStore();
