/**
 * GoF Observer + Strategy + EIP Aggregator/Coalescer:
 * Streams typed incremental deltas alongside full snapshots with a bounded
 * replay ring buffer, per-connection projection, and O(1) slow-consumer folding.
 */
export interface SseSink {
  write(chunk: string): boolean;
  once?(event: 'drain', listener: () => void): void;
  off?(event: 'drain', listener: () => void): void;
  end?(): void;
  destroy?(): void;
}

export type StreamMode = 'delta' | 'snapshot';

export interface DeltaHubOptions {
  readonly ringSize?: number;
  readonly collapseThreshold?: number;
}

interface SnapshotFrame<TSnapshot> {
  readonly id: number;
  readonly data: TSnapshot;
  encoded?: string;
}

interface DeltaFrame<TDelta> {
  readonly id: number;
  readonly data: TDelta;
  encoded?: string;
}

type ProjectSnapshot<TSnapshot> = (state: TSnapshot) => TSnapshot;
type ProjectDelta<TDelta> = (delta: TDelta) => TDelta | null;
type Equivalent<TSnapshot> = (previous: TSnapshot, current: TSnapshot) => boolean;

interface Subscriber<TSnapshot, TDelta> {
  readonly sink: SseSink;
  readonly mode: StreamMode;
  readonly projectSnapshot: ProjectSnapshot<TSnapshot> | undefined;
  readonly projectDelta: ProjectDelta<TDelta> | undefined;
  drain: (() => void) | null;
  pendingSnapshot: boolean;
  pendingDeltas: DeltaFrame<TDelta>[];
}

const DEFAULT_RING_SIZE = 256;
const DEFAULT_COLLAPSE_THRESHOLD = 64;

function encodeSnapshot<TSnapshot>(id: number, data: TSnapshot): string {
  return `id: ${id}\nevent: snapshot\ndata: ${JSON.stringify(data)}\n\n`;
}

function encodeDelta<TDelta>(id: number, data: TDelta): string {
  return `id: ${id}\nevent: delta\ndata: ${JSON.stringify(data)}\n\n`;
}

export class SseEventHub<TSnapshot, TDelta = never> {
  private readonly ringSize: number;
  private readonly collapseThreshold: number;
  private latest: SnapshotFrame<TSnapshot> | undefined;
  private readonly ring: DeltaFrame<TDelta>[] = [];
  private readonly clients = new Set<Subscriber<TSnapshot, TDelta>>();

  constructor(options: DeltaHubOptions = {}) {
    this.ringSize = Math.max(1, Math.floor(options.ringSize ?? DEFAULT_RING_SIZE));
    this.collapseThreshold = Math.max(1, Math.floor(options.collapseThreshold ?? DEFAULT_COLLAPSE_THRESHOLD));
  }

  get seq(): number {
    return this.latest?.id ?? 0;
  }

  get clientCount(): number {
    return this.clients.size;
  }

  emitSnapshot(data: TSnapshot, equivalent?: Equivalent<TSnapshot>): void {
    if (this.latest && equivalent?.(this.latest.data, data)) return;
    this.latest = { id: this.seq + 1, data };
    // A full snapshot resets the contiguous delta chain so reconnecting clients
    // before this sequence always fold cleanly to the new snapshot.
    this.ring.length = 0;
    for (const client of this.clients) this.offerSnapshot(client, this.latest);
  }

  emitDelta(delta: TDelta, nextSnapshot: TSnapshot): void {
    const id = this.seq + 1;
    this.latest = { id, data: nextSnapshot };
    const deltaFrame: DeltaFrame<TDelta> = { id, data: delta };
    this.ring.push(deltaFrame);
    if (this.ring.length > this.ringSize) {
      this.ring.shift();
    }
    for (const client of this.clients) {
      if (client.mode === 'snapshot') {
        this.offerSnapshot(client, this.latest);
      } else {
        this.offerDelta(client, deltaFrame);
      }
    }
  }

  subscribe(
    sink: SseSink,
    lastId: number,
    initial: () => TSnapshot,
    projectSnapshot?: ProjectSnapshot<TSnapshot>,
    projectDelta?: ProjectDelta<TDelta>,
    mode: StreamMode = 'delta',
  ): () => void {
    const client: Subscriber<TSnapshot, TDelta> = {
      sink,
      mode,
      projectSnapshot,
      projectDelta,
      drain: null,
      pendingSnapshot: false,
      pendingDeltas: [],
    };
    this.clients.add(client);

    if (this.canReplayDeltas(mode, lastId)) {
      const missed = this.ring.filter((entry) => entry.id > lastId);
      if (missed.length > 0 && missed.length <= this.collapseThreshold) {
        this.replayMissedDeltas(client, missed);
        return () => this.detach(client);
      }
    }

    // A new or restarted connection may send an ID ahead of this process.
    const frame = this.latest && lastId > 0 && lastId <= this.seq
      ? this.latest
      : { id: this.seq, data: initial() };
    this.offerSnapshot(client, frame);
    return () => this.detach(client);
  }

  close(): void {
    for (const client of this.clients) {
      const blocked = Boolean(client.drain);
      this.detach(client);
      if (blocked && client.sink.destroy) client.sink.destroy();
      else client.sink.end?.();
    }
    this.latest = undefined;
    this.ring.length = 0;
  }

  private canReplayDeltas(mode: StreamMode, lastId: number): boolean {
    if (mode !== 'delta' || !this.latest || lastId <= 0 || lastId >= this.seq) return false;
    const oldest = this.ring[0];
    if (!oldest) return false;
    return lastId >= oldest.id - 1;
  }

  private replayMissedDeltas(client: Subscriber<TSnapshot, TDelta>, missed: readonly DeltaFrame<TDelta>[]): void {
    // If any missed delta is filtered out for this connection's projection,
    // collapse to a single projected snapshot to preserve sequence continuity.
    if (client.projectDelta) {
      for (const entry of missed) {
        if (client.projectDelta(entry.data) === null) {
          if (this.latest) this.offerSnapshot(client, this.latest);
          return;
        }
      }
    }
    for (const entry of missed) {
      if (!this.clients.has(client)) return;
      this.offerDelta(client, entry);
    }
  }

  private detach(client: Subscriber<TSnapshot, TDelta>): void {
    this.clients.delete(client);
    if (client.drain) client.sink.off?.('drain', client.drain);
    client.drain = null;
    client.pendingSnapshot = false;
    client.pendingDeltas.length = 0;
  }

  heartbeat(): void {
    const frame = `event: heartbeat\ndata: ${JSON.stringify({ ts: new Date().toISOString(), seq: this.seq })}\n\n`;
    for (const client of this.clients) {
      if (!client.drain) this.write(client, frame);
    }
  }

  private offerSnapshot(client: Subscriber<TSnapshot, TDelta>, frame: SnapshotFrame<TSnapshot>): void {
    if (client.drain) {
      client.pendingDeltas.length = 0;
      client.pendingSnapshot = true;
      return;
    }
    const text = client.projectSnapshot
      ? encodeSnapshot(frame.id, client.projectSnapshot(frame.data))
      : (frame.encoded ??= encodeSnapshot(frame.id, frame.data));
    this.write(client, text);
  }

  private offerDelta(client: Subscriber<TSnapshot, TDelta>, frame: DeltaFrame<TDelta>): void {
    if (client.drain) {
      if (client.pendingSnapshot) return;
      client.pendingDeltas.push(frame);
      if (client.pendingDeltas.length > this.collapseThreshold) {
        client.pendingDeltas.length = 0;
        client.pendingSnapshot = true;
      }
      return;
    }
    if (client.projectDelta) {
      const projected = client.projectDelta(frame.data);
      if (projected === null) {
        // Keep sequence contiguous without leaking unprojected fields.
        if (this.latest && client.projectSnapshot) {
          this.offerSnapshot(client, this.latest);
        }
        return;
      }
      this.write(client, encodeDelta(frame.id, projected));
      return;
    }
    const text = (frame.encoded ??= encodeDelta(frame.id, frame.data));
    this.write(client, text);
  }

  private write(client: Subscriber<TSnapshot, TDelta>, text: string): void {
    try {
      if (client.sink.write(text) || !client.sink.once) return;
      client.drain = () => {
        client.drain = null;
        if (!this.clients.has(client)) return;
        if (client.pendingSnapshot && this.latest) {
          client.pendingSnapshot = false;
          client.pendingDeltas.length = 0;
          this.offerSnapshot(client, this.latest);
          return;
        }
        while (client.pendingDeltas.length > 0 && !client.drain && this.clients.has(client)) {
          const next = client.pendingDeltas.shift();
          if (next) this.offerDelta(client, next);
        }
      };
      client.sink.once('drain', client.drain);
    } catch {
      this.detach(client);
    }
  }
}
