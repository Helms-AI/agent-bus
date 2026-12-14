import type { UiSnapshot } from '../../src/domain/types';

export const fixtureTime = '2026-12-14T12:00:00Z';

export function operatorSnapshot(overrides: Partial<UiSnapshot> = {}): UiSnapshot {
  return {
    ts: fixtureTime, ready: true, connected: true, lastSyncAt: fixtureTime, lastError: null,
    mode: 'operator', actingOperator: { handle: 'reviewer', name: 'Reviewer' },
    sourceKind: 'mcp', wiretapConfigured: false, archivedRoomsCount: 0,
    status: { identity: 'reviewer', version: '2.14.0', busMode: 'nats', routes: ['nats'], endpointHost: null },
    adapters: [],
    service: { state: '', startedAt: fixtureTime, uptime: 'one hour', healthy: false, supervisorId: 'primary',
      failedExtensions: [{ name: 'wiretap', reason: 'Retry scheduled' }] },
    updates: { currentVersion: '2.14.0', latestVersion: '2.15.0', updateAvailable: true },
    identities: [], rooms: [], envelopes: [], openRequestIds: [], timeoutIds: [], records: [],
    protocol: { head: null, versions: [], adoption: [] }, extensions: [], supervisors: [],
    enrollment: { autoApprove: { state: 'off', ruleCount: 0 }, pending: [] }, doctor: null,
    ...overrides,
  };
}
