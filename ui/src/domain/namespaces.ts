import type { NamespaceDirectory, NamespaceMention, NamespaceSummary } from '../../server/namespaces';
import type { StatusSummary } from './types';

// Profile aliases are opaque route identifiers. Never interpret arbitrary hash
// segments as URL paths (in particular, "." and ".." are not valid aliases).
export const CONNECTION_ID = /^[a-z0-9][a-z0-9_-]{0,63}$/;

export function namespaceHref(href: string, id?: string): string {
  return id === undefined ? href : `#/namespace/${encodeURIComponent(id)}${href.slice(1)}`;
}

export interface NamespaceLabelSource {
  readonly namespace?: string | null;
  readonly busMode: string;
}

export function namespaceLabel(status: NamespaceLabelSource): string {
  return status.namespace || (status.busMode === 'local' ? 'Local' : status.busMode === 'slack' ? 'Slack' : '');
}

export function destinationName(status: StatusSummary): string {
  const label = status.routes.length > 1 ? 'Multiple routes' : namespaceLabel(status);
  const id = status.connectionId;
  if (!id || id === 'default' || id === label) return label || id || '';
  return label ? `${label} · ${id}` : id;
}

function isMention(input: unknown): input is NamespaceMention {
  if (!input || typeof input !== 'object') return false;
  const item: Partial<NamespaceMention> = input;
  return typeof item.id === 'string' && typeof item.room === 'string' && typeof item.from === 'string'
    && typeof item.ts === 'string' && typeof item.requested === 'boolean'
    && (item.waiting === undefined || item.waiting === false || (item.waiting === true && item.requested));
}

function isSummary(input: unknown): input is NamespaceSummary {
  if (!input || typeof input !== 'object') return false;
  const row: Partial<NamespaceSummary> = input;
  return typeof row.id === 'string' && CONNECTION_ID.test(row.id)
    && (row.namespace === null || typeof row.namespace === 'string')
    && (row.identity === null || typeof row.identity === 'string')
    && typeof row.busMode === 'string' && typeof row.connected === 'boolean'
    && Array.isArray(row.mentions) && row.mentions.every(isMention);
}

export function isNamespaceDirectory(input: unknown): input is NamespaceDirectory {
  if (!input || typeof input !== 'object') return false;
  const directory: Partial<NamespaceDirectory> = input;
  const rows = directory.namespaces;
  return Array.isArray(rows) && rows.every(isSummary)
    && new Set(rows.map((row: NamespaceSummary) => row.id)).size === rows.length
    && rows.some((row: NamespaceSummary) => row.id === directory.defaultId);
}
