import type { ProtocolAdoptionRow, ProtocolAdoptionState, ProtocolHead, ProtocolVersion } from './types.js';

export interface ProtocolObservation {
  readonly identity: string;
  readonly sequence: number | null;
  readonly revision: string | null;
  readonly status: string | null;
  readonly at: string | null;
  readonly malformed: boolean;
}

export interface ProtocolEvidence {
  readonly head: ProtocolHead | null;
  readonly versions: readonly ProtocolVersion[];
  readonly coverage: readonly ProtocolObservation[];
  readonly receipts: readonly ProtocolObservation[];
}

export function protocolSequence(value: unknown): number | null {
  const number = typeof value === 'string' && /^(0|[1-9]\d*)$/.test(value) ? Number(value) : value;
  return typeof number === 'number' && Number.isSafeInteger(number) && number >= 0 ? number : null;
}

// Older, flat CLI rows can carry just a sequence. Pending coverage is useful
// only when a sequence or last revision can be independently resolved.
function usable(row: ProtocolObservation): boolean {
  return !row.malformed && (row.status === null || row.status === 'loaded' || row.status === 'delivered'
    || row.status === 'current' || row.status === 'pending');
}

/** Follow protocol_status: delivery supersedes loading at the same sequence.
 * For other ties use the latest timestamp, then prefer supported evidence. */
function preferReceipt(next: ProtocolObservation, previous: ProtocolObservation): boolean {
  if (next.sequence !== previous.sequence) return (next.sequence ?? -1) > (previous.sequence ?? -1);
  if (next.status === 'delivered' && previous.status === 'loaded') return true;
  if (previous.status === 'delivered' && next.status === 'loaded') return false;
  if (next.at !== previous.at) return (next.at ?? '') > (previous.at ?? '');
  return usable(next) && !usable(previous);
}

/** A pending session may have an older receipt or none at all. Only a known
 * earlier sequence is evidence that the session is behind the active head. */
export function adoptionRows({ head, versions, coverage, receipts }: ProtocolEvidence): ProtocolAdoptionRow[] {
  const revisions = new Map<string, number>();
  const sequences = new Map<number, string>();
  for (const version of [...versions, head]) {
    if (!version?.revision) continue;
    revisions.set(version.revision, version.sequence);
    sequences.set(version.sequence, version.revision);
  }
  const resolve = (entry: ProtocolObservation): ProtocolObservation => {
    const mapped = entry.revision ? revisions.get(entry.revision) : undefined;
    const sequence = entry.sequence ?? mapped ?? null;
    const expected = sequence === null ? undefined : sequences.get(sequence);
    const conflict = (mapped !== undefined && mapped !== sequence)
      || (expected !== undefined && entry.revision !== null && expected !== entry.revision);
    return { ...entry, sequence, malformed: entry.malformed || conflict };
  };

  // The Go CLI returns receipt history, including several records per session.
  // MCP also provides coverage, which defines which sessions are visible.
  const latest = new Map<string, ProtocolObservation>();
  for (const entry of receipts) {
    const receipt = resolve(entry);
    const previous = latest.get(receipt.identity);
    if (!previous || preferReceipt(receipt, previous)) latest.set(receipt.identity, receipt);
  }
  const sessions = coverage.length ? coverage.map(resolve) : latest.values();
  const rows: ProtocolAdoptionRow[] = [];
  for (const session of sessions) {
    const receipt = latest.get(session.identity);
    const compatible = !receipt || (usable(receipt)
      && (!session.revision || !receipt.revision || session.revision === receipt.revision)
      && (session.sequence === null || receipt.sequence === null || session.sequence === receipt.sequence));
    const sequenceHeld = usable(session) && compatible ? session.sequence ?? receipt?.sequence ?? null : null;
    let state: ProtocolAdoptionState = 'unconfirmed';
    if (head && sequenceHeld !== null) {
      if (sequenceHeld < head.sequence) state = 'behind';
      else if (sequenceHeld === head.sequence) state = 'current';
    }
    rows.push({ identity: session.identity, sequenceHeld, state, lagging: state === 'behind' });
  }
  return rows;
}
