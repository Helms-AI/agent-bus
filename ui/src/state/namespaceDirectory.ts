import { signal } from '@preact/signals';
import { namespaceMentions } from '../../server/namespace-mentions';
import type { NamespaceDirectory, NamespaceSummary } from '../../server/namespaces';
import { busApi } from '../api/client';
import { CONNECTION_ID } from '../domain/namespaces';
import type { UiSnapshot } from '../domain/types';
import { mentionReads } from './mentionReads';

export const TAB_PROFILE_KEY = 'agent-bus.tab-profile';

export const directorySignal = signal<NamespaceDirectory | null>(null);

/** Read the per-tab pinned profile ID from sessionStorage, ignoring invalid values. */
export function readPinnedTabProfile(): string | null {
  if (typeof window === 'undefined') return null;
  try {
    const raw = window.sessionStorage.getItem(TAB_PROFILE_KEY);
    if (raw && CONNECTION_ID.test(raw)) return raw;
  } catch {
    // sessionStorage unavailable
  }
  return null;
}

/** Pin the active profile ID for this browser tab only (never cross-tab). */
export function pinTabProfile(id: string): void {
  if (typeof window === 'undefined' || !CONNECTION_ID.test(id)) return;
  try {
    window.sessionStorage.setItem(TAB_PROFILE_KEY, id);
  } catch {
    // sessionStorage unavailable
  }
}

/** Clear this tab's pinned profile ID. */
export function clearPinnedTabProfile(): void {
  if (typeof window === 'undefined') return;
  try {
    window.sessionStorage.removeItem(TAB_PROFILE_KEY);
  } catch {
    // sessionStorage unavailable
  }
}

/**
 * Resolve the effective profile for this tab:
 * 1. Explicit route connectionId (if valid and present in directory when loaded)
 * 2. Per-tab sessionStorage pin (if present in directory when loaded)
 * 3. Server defaultId (fallback 'default')
 */
export function resolveTabProfile(directory: NamespaceDirectory | null, explicitId?: string): string {
  const known = directory ? new Set(directory.namespaces.map((row) => row.id)) : null;
  if (explicitId && CONNECTION_ID.test(explicitId) && (!known || known.has(explicitId))) {
    return explicitId;
  }
  const pinned = readPinnedTabProfile();
  if (pinned && (!known || known.has(pinned))) {
    return pinned;
  }
  return directory?.defaultId ?? 'default';
}

/** Only the active connection has a live room feed. The other connections
 * supply metadata for the current operator, without message bodies. */
export function namespaceRows(directory: NamespaceDirectory | null, active: UiSnapshot | null): readonly NamespaceSummary[] {
  const rows = directory?.namespaces ?? [];
  const activeId = active?.status.connectionId ?? resolveTabProfile(directory);
  const summaries = rows.filter((row) => !active || row.id !== activeId).map((row) =>
    active?.mode === 'readonly' ? { ...row, mentions: [] } : mentionReads.summary(row),
  );
  if (!active) return summaries;
  const status = active.status;
  const current: NamespaceSummary = {
    id: activeId,
    namespace: status.namespace ?? null,
    busMode: status.busMode,
    connected: active.connected && active.ready && !active.lastError,
    identity: status.identity,
    mentions: namespaceMentions(active),
  };
  const index = rows.findIndex((row) => row.id === activeId);
  summaries.splice(Math.max(0, index), 0, mentionReads.summary(current));
  return summaries;
}

export function startNamespaceDirectory(): () => void {
  let closed = false;
  let pending: AbortController | null = null;
  const refresh = async (): Promise<void> => {
    if (closed || pending || document.hidden) return;
    const request = new AbortController();
    pending = request;
    const timeout = setTimeout(() => request.abort(), 10_000);
    try {
      const result = await busApi.getNamespaces(request.signal);
      if (!closed) directorySignal.value = result;
    } catch {
      const current = directorySignal.value;
      if (!closed && current) {
        directorySignal.value = { ...current, namespaces: current.namespaces.map((row) => ({
          ...row, connected: false, mentions: [],
        })) };
      }
    } finally {
      clearTimeout(timeout);
      pending = null;
    }
  };
  const wake = (): void => { void refresh(); };
  wake();
  const timer = setInterval(wake, 5000);
  document.addEventListener('visibilitychange', wake);
  window.addEventListener('online', wake);
  return () => {
    closed = true;
    clearInterval(timer);
    pending?.abort();
    document.removeEventListener('visibilitychange', wake);
    window.removeEventListener('online', wake);
  };
}
