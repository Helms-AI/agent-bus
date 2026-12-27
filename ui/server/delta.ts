import { isDeepStrictEqual } from 'node:util';
import type { EnvelopeRecord, RoomRecord, RoomViewer, UiDeltaEvent, UiSnapshot } from './types.js';

const MAX_ENVELOPES = 500;
const MAX_BATCH_DELTAS = 16;

function chronological(a: EnvelopeRecord, b: EnvelopeRecord): number {
  return Date.parse(a.ts) - Date.parse(b.ts) || a.seq - b.seq;
}

/**
 * Pure snapshot diff that emits typed incremental deltas when only delta-eligible
 * domains changed, or returns `null` when a full snapshot resync is required.
 */
export function diffSnapshots(prev: UiSnapshot, next: UiSnapshot): readonly UiDeltaEvent[] | null {
  if (isDeepStrictEqual({ ...prev, ts: next.ts, lastSyncAt: next.lastSyncAt }, next)) {
    return [];
  }

  // Any structural, auxiliary, or lifecycle change falls back to a full snapshot.
  if (
    prev.ready !== next.ready ||
    prev.lastError !== next.lastError ||
    prev.mode !== next.mode ||
    !isDeepStrictEqual(prev.actingOperator, next.actingOperator) ||
    prev.sourceKind !== next.sourceKind ||
    prev.wiretapConfigured !== next.wiretapConfigured ||
    !isDeepStrictEqual(prev.adapters, next.adapters) ||
    !isDeepStrictEqual(prev.service, next.service) ||
    !isDeepStrictEqual(prev.updates, next.updates) ||
    !isDeepStrictEqual(prev.openRequestIds, next.openRequestIds) ||
    !isDeepStrictEqual(prev.timeoutIds, next.timeoutIds) ||
    !isDeepStrictEqual(prev.records, next.records) ||
    !isDeepStrictEqual(prev.protocol, next.protocol) ||
    !isDeepStrictEqual(prev.extensions, next.extensions) ||
    !isDeepStrictEqual(prev.supervisors, next.supervisors) ||
    !isDeepStrictEqual(prev.enrollment, next.enrollment) ||
    !isDeepStrictEqual(prev.doctor, next.doctor)
  ) {
    return null;
  }

  const deltas: UiDeltaEvent[] = [];

  if (prev.connected !== next.connected || !isDeepStrictEqual(prev.status, next.status)) {
    deltas.push({ kind: 'status_patch', connected: next.connected, status: next.status });
  }

  // Identities (presence_delta): removals require a full snapshot.
  const prevIdentities = new Map(prev.identities.map((id) => [id.address, id]));
  const nextIdentities = new Map(next.identities.map((id) => [id.address, id]));
  for (const addr of prevIdentities.keys()) {
    if (!nextIdentities.has(addr)) return null;
  }
  const changedIdentities = new Set<string>();
  for (const id of next.identities) {
    const old = prevIdentities.get(id.address);
    if (!old || !isDeepStrictEqual(old, id)) {
      changedIdentities.add(id.address);
      deltas.push({ kind: 'presence_delta', identity: id });
    }
  }

  // Rooms (room_upsert): removals require a full snapshot.
  const prevRooms = new Map(prev.rooms.map((r) => [r.name, r]));
  const nextRooms = new Map(next.rooms.map((r) => [r.name, r]));
  for (const name of prevRooms.keys()) {
    if (!nextRooms.has(name)) return null;
  }
  for (const room of next.rooms) {
    const old = prevRooms.get(room.name);
    if (!old) {
      deltas.push({ kind: 'room_upsert', room });
      continue;
    }
    if (!isDeepStrictEqual(old, room)) {
      // If only viewers changed due to an already-emitted presence_delta, skip redundant room_upsert.
      const onlyViewersChanged = isDeepStrictEqual({ ...old, viewers: room.viewers }, room);
      if (!onlyViewersChanged || changedIdentities.size === 0) {
        deltas.push({ kind: 'room_upsert', room });
      }
    }
  }

  const expectedArchived = Math.max(
    prev.archivedRoomsCount,
    next.rooms.filter((r) => r.state === 'archived').length,
  );
  if (next.archivedRoomsCount !== expectedArchived) {
    return null;
  }

  // Envelopes (envelope_upsert / reaction_set): allow sliding-window eviction at 500 cap.
  const prevEnvelopes = new Map(prev.envelopes.map((e) => [e.id, e]));
  const nextEnvelopeIds = new Set(next.envelopes.map((e) => e.id));
  let newEnvelopeCount = 0;
  for (const env of next.envelopes) {
    if (!prevEnvelopes.has(env.id)) newEnvelopeCount += 1;
  }

  let evictedCount = 0;
  for (let i = 0; i < prev.envelopes.length; i += 1) {
    const oldEnv = prev.envelopes[i];
    if (!oldEnv) continue;
    if (!nextEnvelopeIds.has(oldEnv.id)) {
      // Only allow eviction from the oldest prefix when the 500-envelope window slides.
      if (next.envelopes.length < MAX_ENVELOPES || i >= newEnvelopeCount) {
        return null;
      }
      evictedCount += 1;
    }
  }
  if (evictedCount > newEnvelopeCount) return null;

  for (const env of next.envelopes) {
    const old = prevEnvelopes.get(env.id);
    if (!old) {
      deltas.push({ kind: 'envelope_upsert', envelope: env });
      continue;
    }
    if (!isDeepStrictEqual(old, env)) {
      const onlySeenByChanged = isDeepStrictEqual({ ...old, seenBy: env.seenBy }, env);
      if (onlySeenByChanged) {
        const reactions = env.seenBy && env.seenBy.length > 0
          ? [{ emoji: 'eyes', actors: env.seenBy }]
          : [];
        deltas.push({ kind: 'reaction_set', envelopeId: env.id, reactions });
      } else {
        deltas.push({ kind: 'envelope_upsert', envelope: env });
      }
    }
  }

  if (deltas.length > MAX_BATCH_DELTAS) return null;
  return deltas;
}

/**
 * Applies a single delta on the server side to keep intermediate hub snapshots
 * consistent when emitting a small multi-delta batch.
 */
export function applyServerDelta(current: UiSnapshot, delta: UiDeltaEvent): UiSnapshot {
  switch (delta.kind) {
    case 'envelope_upsert': {
      const filtered = current.envelopes.filter((e) => e.id !== delta.envelope.id);
      filtered.push(delta.envelope);
      filtered.sort(chronological);
      return { ...current, envelopes: filtered.slice(-MAX_ENVELOPES) };
    }
    case 'reaction_set': {
      const eyes = delta.reactions.find((r) => r.emoji === 'eyes');
      let found = false;
      const envelopes = current.envelopes.map((env) => {
        if (env.id !== delta.envelopeId) return env;
        found = true;
        const { seenBy: _prev, ...rest } = env;
        return eyes && eyes.actors.length > 0 ? { ...rest, seenBy: eyes.actors } : rest;
      });
      return found ? { ...current, envelopes } : current;
    }
    case 'presence_delta': {
      const id = delta.identity;
      const exists = current.identities.some((item) => item.address === id.address);
      const identities = exists
        ? current.identities.map((item) => (item.address === id.address ? id : item))
        : [...current.identities, id];
      const viewer: RoomViewer | null = id.active && id.viewingRoom
        ? {
            address: id.address,
            alias: id.alias,
            actorKind: id.actorKind,
            operator: id.operator,
            presence: id.presence ?? 'viewing',
            since: id.leaseUntil,
          }
        : null;
      const rooms: RoomRecord[] = current.rooms.map((room) => {
        const without = room.viewers.filter((v) => v.address !== id.address);
        const nextViewers = viewer && id.viewingRoom === room.name ? [...without, viewer] : without;
        return { ...room, viewers: nextViewers };
      });
      return { ...current, identities, rooms };
    }
    case 'room_upsert': {
      const exists = current.rooms.some((r) => r.name === delta.room.name);
      const rooms = (exists
        ? current.rooms.map((r) => (r.name === delta.room.name ? delta.room : r))
        : [...current.rooms, delta.room]
      ).sort((a, b) => a.name.localeCompare(b.name));
      const archivedRoomsCount = Math.max(
        current.archivedRoomsCount,
        rooms.filter((r) => r.state === 'archived').length,
      );
      return { ...current, rooms, archivedRoomsCount };
    }
    case 'status_patch': {
      return { ...current, connected: delta.connected, status: delta.status };
    }
  }
}
