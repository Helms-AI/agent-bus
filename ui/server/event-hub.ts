/** Each snapshot is complete. On reconnect or slow writes a client needs only
 * the latest state. Operator attribution is projected at the connection. */
export interface SseSink {
  write(chunk: string): boolean;
  once?(event: 'drain', listener: () => void): void;
}

interface SnapshotFrame<T> {
  readonly id: number;
  readonly data: T;
  encoded?: string;
}

type Project<T> = (state: T) => T;

interface Subscriber<T> {
  readonly sink: SseSink;
  readonly project: Project<T> | undefined;
  blocked: boolean;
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

  emitSnapshot(data: T): void {
    this.latest = { id: this.seq + 1, data };
    for (const client of this.clients) this.offer(client, this.latest);
  }

  subscribe(sink: SseSink, lastId: number, initial: () => T, project?: Project<T>): () => void {
    const client: Subscriber<T> = { sink, project, blocked: false, pending: false };
    this.clients.add(client);
    // A new or restarted connection may send an ID ahead of this process.
    const frame = this.latest && lastId > 0 && lastId < this.seq
      ? this.latest
      : { id: this.seq, data: initial() };
    this.offer(client, frame);
    return () => { this.clients.delete(client); };
  }

  heartbeat(): void {
    const frame = `event: heartbeat\ndata: ${JSON.stringify({ ts: new Date().toISOString(), seq: this.seq })}\n\n`;
    for (const client of this.clients) {
      if (!client.blocked) this.write(client, frame);
    }
  }

  private offer(client: Subscriber<T>, frame: SnapshotFrame<T>): void {
    if (client.blocked) {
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
      client.blocked = true;
      client.sink.once('drain', () => {
        client.blocked = false;
        if (this.clients.has(client) && client.pending && this.latest) {
          client.pending = false;
          this.offer(client, this.latest);
        }
      });
    } catch {
      this.clients.delete(client);
    }
  }
}
