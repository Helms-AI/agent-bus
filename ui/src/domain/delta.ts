import type { EnvelopeRecord, RoomRecord, RoomViewer, UiDeltaEvent, UiSnapshot } from './types';

const MAX_ENVELOPES = 500;

function chronological(a: EnvelopeRecord, b: EnvelopeRecord): number {
  return Date.parse(a.ts) - Date.parse(b.ts) || a.seq - b.seq;
}

function isObject(value: unknown): value is Readonly<Record<string, unknown>> {
  return value !== null && typeof value === 'object' && !Array.isArray(value);
}

/** Strict runtime validation for the 5-variant UiDeltaEvent union. */
export function isUiDeltaEvent(value: unknown): value is UiDeltaEvent {
  if (!isObject(value) || typeof value['kind'] !== 'string') return false;
  switch (value['kind']) {
    case 'envelope_upsert': {
      const env = value['envelope'];
      return isObject(env) && typeof env['id'] === 'string' && typeof env['ts'] === 'string' && typeof env['from'] === 'string';
    }
    case 'reaction_set': {
      return typeof value['envelopeId'] === 'string' && Array.isArray(value['reactions']);
    }
    case 'presence_delta': {
      const id = value['identity'];
      return isObject(id) && typeof id['address'] === 'string' && typeof id['active'] === 'boolean';
    }
    case 'room_upsert': {
      const room = value['room'];
      return isObject(room) && typeof room['name'] === 'string' && Array.isArray(room['members']) && Array.isArray(room['viewers']);
    }
    case 'status_patch': {
      const status = value['status'];
      return typeof value['connected'] === 'boolean' && isObject(status) && Array.isArray(status['routes']);
    }
    default:
      return false;
  }
}

/**
 * Pure reducer applying a single typed incremental delta to the current snapshot.
 * Preserves chronological ordering, the 500-envelope window cap, room viewer
 * projections, and archived room totals without mutating inputs.
 */
export function applyUiDelta(current: UiSnapshot, delta: UiDeltaEvent): UiSnapshot {
  switch (delta.kind) {
    case 'envelope_upsert': {
      const filtered = current.envelopes.filter((env) => env.id !== delta.envelope.id);
      filtered.push(delta.envelope);
      filtered.sort(chronological);
      return {
        ...current,
        envelopes: filtered.slice(-MAX_ENVELOPES),
      };
    }
    case 'reaction_set': {
      const eyes = delta.reactions.find((group) => group.emoji === 'eyes');
      let updated = false;
      const envelopes = current.envelopes.map((env) => {
        if (env.id !== delta.envelopeId) return env;
        updated = true;
        const { seenBy: _prev, ...rest } = env;
        return eyes && eyes.actors.length > 0 ? { ...rest, seenBy: eyes.actors } : rest;
      });
      return updated ? { ...current, envelopes } : current;
    }
    case 'presence_delta': {
      const identity = delta.identity;
      const exists = current.identities.some((item) => item.address === identity.address);
      const identities = exists
        ? current.identities.map((item) => (item.address === identity.address ? identity : item))
        : [...current.identities, identity];

      const viewer: RoomViewer | null = identity.active && identity.viewingRoom
        ? {
            address: identity.address,
            alias: identity.alias,
            actorKind: identity.actorKind,
            operator: identity.operator,
            presence: identity.presence ?? 'viewing',
            since: identity.leaseUntil,
          }
        : null;

      const rooms: RoomRecord[] = current.rooms.map((room) => {
        const without = room.viewers.filter((entry) => entry.address !== identity.address);
        const nextViewers = viewer && identity.viewingRoom === room.name ? [...without, viewer] : without;
        return { ...room, viewers: nextViewers };
      });

      return { ...current, identities, rooms };
    }
    case 'room_upsert': {
      const exists = current.rooms.some((room) => room.name === delta.room.name);
      const rooms = (exists
        ? current.rooms.map((room) => (room.name === delta.room.name ? delta.room : room))
        : [...current.rooms, delta.room]
      ).sort((a, b) => a.name.localeCompare(b.name));

      const archivedRoomsCount = Math.max(
        current.archivedRoomsCount,
        rooms.filter((room) => room.state === 'archived').length,
      );

      return { ...current, rooms, archivedRoomsCount };
    }
    case 'status_patch': {
      return {
        ...current,
        connected: delta.connected,
        status: delta.status,
      };
    }
  }
}
