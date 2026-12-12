import { signal } from '@preact/signals';
import { roomAudience } from '../../server/attention';
import type { NamespaceDirectory, NamespaceSummary } from '../../server/namespaces';
import { busApi } from '../api/client';
import type { UiSnapshot } from '../domain/types';
import { mentionReads } from './mentionReads';

export const directorySignal = signal<NamespaceDirectory | null>(null);

/** Only the active connection has a live room feed. The other connections
 * supply metadata for the current operator, without message bodies. */
export function namespaceRows(directory: NamespaceDirectory | null, active: UiSnapshot | null): readonly NamespaceSummary[] {
  const rows = directory?.namespaces ?? [];
  const activeId = active?.status.connectionId ?? directory?.defaultId ?? 'default';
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
    mentions: mentionReads.unread(active).map((env) => ({
      id: env.id, room: roomAudience(env) ?? '', from: env.from, ts: env.ts,
      requested: env.needs === 'answer' && Boolean(status.identity && env.responders?.includes(status.identity)),
    })),
  };
  const index = rows.findIndex((row) => row.id === activeId);
  summaries.splice(Math.max(0, index), 0, current);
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
