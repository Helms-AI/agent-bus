import type { EnvelopeRecord, IdentityRecord, RoomRecord } from '../../src/domain/types';
import { fixtureTime } from './operator-snapshot';

export function message(id: string, over: Partial<EnvelopeRecord> = {}): EnvelopeRecord {
  return {
    id, seq: 1, ts: fixtureTime, from: 'builder', fromAlias: 'Builder', actorKind: 'agent',
    operator: null, signatureState: 'verified', to: 'review', room: 'review', thread: 'changes',
    marker: 'PROGRESS', subject: 'Review changes', body: 'Checking the patch', needs: 'none',
    replyTo: null, refs: [], ttl: null, expiresAt: null, timedOut: false, handled: false,
    held: false, via: [], protocol: null, fields: {}, ...over,
  };
}

export function identity(over: Partial<IdentityRecord> = {}): IdentityRecord {
  return {
    address: 'builder', agentName: null, alias: 'Builder', host: 'codex', actorKind: 'agent',
    operator: null, repository: null, active: true, leaseUntil: null, presence: null,
    viewingRoom: null, collisionPolicy: null, sessionFingerprint: null, metadata: {}, ...over,
  };
}

export function room(name: string, over: Partial<RoomRecord> = {}): RoomRecord {
  return {
    name, owner: 'reviewer', purpose: null, isPrivate: false, state: 'open', archivedAt: null,
    refs: [], membersKnown: true, members: [], viewers: [], ...over,
  };
}
