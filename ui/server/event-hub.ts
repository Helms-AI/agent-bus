/** Each snapshot is complete. On reconnect or slow writes a client needs only
 * the latest state. Operator attribution is projected at the connection. */
export interface SseSink {
  write(chunk: string): boolean;
  once?(event: 'drain', listener: () => void): void;
  off?(event: 'drain', listener: () => void): void;
  end?(): void;
  destroy?(): void;
}

interface SnapshotFrame<T> {
  readonly id: number;
  readonly data: T;
  encoded?: string;
}

type Project<T> = (state: T) => T;
type Equivalent<T> = (previous: T, current: T) => boolean;

interface Subscriber<T> {
  readonly sink: SseSink;
  readonly project: Project<T> | undefined;
  drain: (() => void) | null;
  pending: boolean;
}

function encode<T>(id: number, data: T): string {
  return `id: ${id}\nevent: snapshot\ndata: ${JSON.stringify(data)}\n\n`;
}

export class SseEventHub<T> {
  private latest: SnapshotFrame<T> | undefined;
  private readonly clients = new Set<Subscriber<T>>();

  get seq(): number {
    return this.latest?.id ?? 0;
  }

  get clientCount(): number {
    return this.clients.size;
  }

  emitSnapshot(data: T, equivalent?: Equivalent<T>): void {
    if (this.latest && equivalent?.(this.latest.data, data)) return;
    this.latest = { id: this.seq + 1, data };
    for (const client of this.clients) this.offer(client, this.latest);
  }

  subscribe(sink: SseSink, lastId: number, initial: () => T, project?: Project<T>): () => void {
    const client: Subscriber<T> = { sink, project, drain: null, pending: false };
    // A new or restarted connection may send an ID ahead of this process.
    const frame = this.latest && lastId > 0 && lastId < this.seq
      ? this.latest
      : { id: this.seq, data: initial() };
    this.clients.add(client);
    this.offer(client, frame);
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
  }

  private detach(client: Subscriber<T>): void {
    this.clients.delete(client);
    if (client.drain) client.sink.off?.('drain', client.drain);
    client.drain = null;
  }

  heartbeat(): void {
    const frame = `event: heartbeat\ndata: ${JSON.stringify({ ts: new Date().toISOString(), seq: this.seq })}\n\n`;
    for (const client of this.clients) {
      if (!client.drain) this.write(client, frame);
    }
  }

  private offer(client: Subscriber<T>, frame: SnapshotFrame<T>): void {
    if (client.drain) {
      client.pending = true;
      return;
    }
    const text = client.project
      ? encode(frame.id, client.project(frame.data))
      : (frame.encoded ??= encode(frame.id, frame.data));
    this.write(client, text);
  }

  private write(client: Subscriber<T>, text: string): void {
    try {
      if (client.sink.write(text) || !client.sink.once) return;
      client.drain = () => {
        client.drain = null;
        if (this.clients.has(client) && client.pending && this.latest) {
          client.pending = false;
          this.offer(client, this.latest);
        }
      };
      client.sink.once('drain', client.drain);
    } catch {
      this.detach(client);
    }
  }
}
