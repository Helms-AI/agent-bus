import fs from 'node:fs';
import { basename, dirname } from 'node:path';
import { BoundedLines } from './lines.js';

const readBytes = 1024 * 1024;
const maxRecordBytes = 16 * readBytes;
const refreshMs = 25;

/**
 * EIP Wire Tap + Idempotent Receiver:
 * Incrementally ingests an optional NDJSON wiretap file when AGENT_BUS_UI_WIRETAP
 * is configured. Tracks sequence watermarks and deduplicates by envelope id.
 */

export interface WiretapPostEvent {
  readonly kind: 'post';
  readonly signatureVerified: boolean;
  readonly seq: number;
  readonly ts: string;
  readonly envelope: Record<string, unknown>;
}

export interface WiretapRoomCreateEvent {
  readonly kind: 'create';
  readonly seq: number;
  readonly ts: string;
  readonly room: Record<string, unknown>;
  readonly actor: string | null;
}

export interface WiretapRoomMembersEvent {
  readonly kind: 'members';
  readonly seq: number;
  readonly ts: string;
  readonly roomName: string;
  readonly changes: readonly { address: string; status: string }[];
}

export interface WiretapRoomArchiveEvent {
  readonly kind: 'archive';
  readonly seq: number;
  readonly ts: string;
  readonly roomName: string;
  readonly at: string;
}

export interface WiretapProtocolEvent {
  readonly kind: 'protocol';
  readonly seq: number;
  readonly ts: string;
  readonly sequence: number;
  readonly revision: string;
}

export interface WiretapPresenceEvent {
  readonly kind: 'presence';
  readonly seq: number;
  readonly ts: string;
  readonly address: string;
  readonly actorKind: 'operator' | 'agent';
  readonly room: string;
  readonly state: 'active' | 'viewing' | 'composing';
  readonly expiresAt: string;
}

export type WiretapEvent =
  | WiretapPostEvent
  | WiretapRoomCreateEvent
  | WiretapRoomMembersEvent
  | WiretapRoomArchiveEvent
  | WiretapProtocolEvent
  | WiretapPresenceEvent;

export class WiretapTailer {
  private readonly filePath: string;
  private lastSeq = 0;
  private lastByteOffset = 0;
  private lastInode = -1;
  private lines = new BoundedLines(maxRecordBytes);
  private more = false;
  private readable = false;

  constructor(filePath: string) {
    this.filePath = filePath;
  }

  get watermark(): number {
    return this.lastSeq;
  }

  get available(): boolean {
    return this.readable;
  }

  /** The directory survives a rename during log rotation. Notifications can
   * disappear on network and container mounts, so keep a polling fallback. */
  follow(onChange: () => void, intervalMs: number): () => void {
    const file = basename(this.filePath);
    let watcher: fs.FSWatcher | undefined;
    let pending: ReturnType<typeof setTimeout> | undefined;
    let closed = false;
    const schedule = (): void => {
      if (closed || pending) return;
      pending = setTimeout(() => {
        pending = undefined;
        onChange();
        if (this.more) schedule();
      }, refreshMs);
    };
    try {
      watcher = fs.watch(dirname(this.filePath), { persistent: false }, (_, name) => {
        if (!name || name === file) schedule();
      });
      watcher.on('error', () => watcher?.close());
    } catch {
      // The log directory may first appear after startup.
    }
    const fallback = setInterval(schedule, intervalMs);
    schedule();
    return () => {
      closed = true;
      watcher?.close();
      clearInterval(fallback);
      if (pending) clearTimeout(pending);
    };
  }

  poll(): WiretapEvent[] {
    this.more = false;
    this.readable = false;
    let chunk: Buffer;
    let fd: number | undefined;
    try {
      fd = fs.openSync(this.filePath, fs.constants.O_RDONLY | fs.constants.O_NONBLOCK);
      const stat = fs.fstatSync(fd);
      if (!stat.isFile()) return [];
      if (stat.ino !== this.lastInode || stat.size < this.lastByteOffset) {
        this.lastInode = stat.ino;
        this.lastByteOffset = 0;
        this.lines = new BoundedLines(maxRecordBytes);
      }
      if (stat.size === this.lastByteOffset) {
        this.readable = true;
        return [];
      }
      // Yield between chunks so a large backlog cannot monopolize the server.
      const length = Math.min(readBytes, stat.size - this.lastByteOffset);
      const buf = Buffer.allocUnsafe(length);
      const read = fs.readSync(fd, buf, 0, length, this.lastByteOffset);
      this.readable = true;
      this.lastByteOffset += read;
      this.more = read > 0 && this.lastByteOffset < stat.size;
      chunk = buf.subarray(0, read);
    } catch {
      return [];
    } finally {
      if (fd !== undefined) fs.closeSync(fd);
    }

    const events: WiretapEvent[] = [];
    this.lines.push(chunk, line => {
      const trimmed = line.trim();
      if (!trimmed) return;
      const parsed = parseWiretapLine(trimmed, this.lastSeq);
      if (!parsed) return;
      if (parsed.seq > this.lastSeq) {
        this.lastSeq = parsed.seq;
      }
      events.push(parsed);
    });
    return events;
  }
}

function asRecord(value: unknown): Record<string, unknown> | null {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : null;
}

function asString(value: unknown): string | null {
  return typeof value === 'string' && value.length > 0 ? value : null;
}

function parseWiretapLine(line: string, lastSeq: number): WiretapEvent | null {
  let row: Record<string, unknown> | null = null;
  try {
    row = asRecord(JSON.parse(line));
  } catch {
    return null;
  }
  if (!row) return null;

  const seq = Number(row['seq'] ?? 0) || 0;
  if (seq > 0 && seq <= lastSeq) return null;

  const payload = asRecord(row['payload']) ?? row;
  const kind = asString(payload['kind']) ?? asString(row['kind']);
  const ts = asString(row['ts']) ?? new Date().toISOString();

  if (kind === 'post') {
    const env = asRecord(payload['envelope']);
    if (!env) return null;
    return { kind: 'post', seq, ts, envelope: env, signatureVerified: row['signature_verified'] === true };
  }

  if (kind === 'create') {
    const rawRoom = payload['room'];
    const room =
      typeof rawRoom === 'string'
        ? { name: rawRoom }
        : asRecord(rawRoom);
    if (!room) return null;
    return { kind: 'create', seq, ts, room, actor: asString(payload['actor']) };
  }

  if (kind === 'members') {
    const rawRoom = payload['room'];
    const roomName =
      asString(payload['name']) ??
      asString(rawRoom) ??
      asString(asRecord(rawRoom)?.['name']);
    if (!roomName) return null;
    const rawChanges = Array.isArray(payload['changes']) ? payload['changes'] : [];
    const changes: { address: string; status: string }[] = [];
    for (const item of rawChanges) {
      if (Array.isArray(item) && typeof item[0] === 'string' && typeof item[1] === 'string') {
        changes.push({ address: item[0], status: item[1] });
      } else {
        const rec = asRecord(item);
        const addr = asString(rec?.['address']);
        const status = asString(rec?.['status']);
        if (addr && status) changes.push({ address: addr, status });
      }
    }
    return { kind: 'members', seq, ts, roomName, changes };
  }

  if (kind === 'archive') {
    const rawRoom = payload['room'];
    const roomName =
      asString(payload['name']) ??
      asString(rawRoom) ??
      asString(asRecord(rawRoom)?.['name']);
    if (!roomName) return null;
    return { kind: 'archive', seq, ts, roomName, at: asString(payload['at']) ?? ts };
  }

  if (kind === 'protocol') {
    const ref = asRecord(payload['ref']);
    return {
      kind: 'protocol',
      seq,
      ts,
      sequence: Number(ref?.['sequence'] ?? payload['sequence'] ?? 0) || 0,
      revision: asString(ref?.['revision']) ?? asString(payload['revision']) ?? '',
    };
  }

  if (kind === 'presence') {
    const address = asString(payload['address']);
    const room = asString(payload['room']);
    const state = asString(payload['state']);
    const expiresAt = asString(payload['expires_at']) ?? ts;
    if (!address || !room) return null;
    if (state !== 'active' && state !== 'viewing' && state !== 'composing') return null;
    const actorKind = payload['actor_kind'] === 'operator' ? 'operator' : 'agent';
    return { kind: 'presence', seq, ts, address, actorKind, room, state, expiresAt };
  }

  return null;
}
