import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { BusApiClient } from '../src/api/client';
import { operatorSnapshot } from './fixtures/operator-snapshot';

describe('Console browser API', () => {
  const http = vi.fn<typeof fetch>();
  const client = new BusApiClient('/console/', 'review');

  beforeEach(() => {
    http.mockReset();
    vi.stubGlobal('fetch', http);
  });
  afterEach(() => vi.unstubAllGlobals());

  it('pins snapshots to the requested connection and refuses invalid connection IDs before a request', async () => {
    const base = operatorSnapshot();
    const frame = { ...base, status: { ...base.status, connectionId: 'review' } };
    http.mockResolvedValueOnce(Response.json(frame))
      .mockResolvedValueOnce(Response.json({ ...frame, status: { ...frame.status, connectionId: 'other' } }))
      .mockResolvedValueOnce(Response.json(null));
    const { signal } = new AbortController();
    await expect(client.getSnapshot(signal)).resolves.toEqual(frame);
    expect(http).toHaveBeenCalledWith('/console/api/namespaces/review/snapshot', { cache: 'no-store', signal });
    await expect(client.getSnapshot()).rejects.toThrow('different connection');
    await expect(client.getSnapshot()).rejects.toThrow(/invalid bridge snapshot/i);
    await expect(new BusApiClient('.', 'review/other').getSnapshot()).rejects.toThrow('Invalid namespace connection');
    expect(http).toHaveBeenCalledTimes(3);
  });

  it('reads the global namespace directory and checks its payload before exposing it', async () => {
    const directory = {
      defaultId: 'review',
      namespaces: [{ id: 'review', namespace: null, identity: null, busMode: 'local', connected: true, mentions: [] }],
    };
    http.mockResolvedValueOnce(Response.json(directory))
      .mockResolvedValueOnce(Response.json({ defaultId: 'invalid path', namespaces: [] }))
      .mockResolvedValueOnce(Response.json({ error: 'Directory unavailable' }, { status: 503 }));
    const { signal } = new AbortController();
    await expect(client.getNamespaces(signal)).resolves.toEqual(directory);
    expect(http).toHaveBeenCalledWith('/console/api/namespaces', { cache: 'no-store', signal });
    await expect(client.getNamespaces(signal)).rejects.toThrow('Invalid namespace directory');
    await expect(client.getNamespaces(signal)).rejects.toThrow('Directory unavailable');
  });

  it('decodes operator results and reports structured and non-JSON failures', async () => {
    http.mockResolvedValueOnce(Response.json({ ok: true, result: { revision: 'new' } }))
      .mockResolvedValueOnce(Response.json({ ok: false, error: 'Operation refused' }))
      .mockResolvedValueOnce(new Response('upstream unavailable', { status: 502 }));
    await expect(client.executeAction<{ readonly revision: string }>('protocol_reload', {}, true))
      .resolves.toEqual({ revision: 'new' });
    expect(http).toHaveBeenCalledWith('/console/api/namespaces/review/actions/protocol_reload', {
      method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}', keepalive: true,
    });
    await expect(client.executeAction('protocol_reload')).rejects.toThrow('Operation refused');
    await expect(client.executeAction('protocol_reload')).rejects.toThrow('Request failed (502)');
  });

  it('scopes diagnostics and archive reads without caching and encodes extension names as one segment', async () => {
    const requestCases = [
      { path: '/doctor?offline=1', read: () => client.getDoctor(true), response: {}, expected: {} },
      { path: '/config', read: () => client.getConfigExplain(), response: { rows: [] }, expected: [] },
      { path: '/grants', read: () => client.getNatsTopology(), response: { stream: null, buckets: [], grants: [] },
        expected: { stream: null, buckets: [], grants: [] } },
      { path: '/rooms/archived', read: () => client.getArchivedRooms(), response: { rooms: [] }, expected: [] },
      { path: '/extensions/scope%2Ftap/detail', read: () => client.getExtensionDetail('scope/tap'),
        response: { name: 'scope/tap' }, expected: { name: 'scope/tap' } },
      { path: '/extensions/scope%2Ftap/logs', read: () => client.getExtensionLogs('scope/tap'),
        response: { name: 'scope/tap', lines: [] }, expected: { name: 'scope/tap', lines: [] } },
    ];
    for (const { path, read, response, expected } of requestCases) {
      http.mockResolvedValueOnce(Response.json(response)).mockResolvedValueOnce(new Response('unavailable', { status: 503 }));
      await expect(read()).resolves.toEqual(expected);
      expect(http).toHaveBeenLastCalledWith('/console/api/namespaces/review' + path, { cache: 'no-store' });
      await expect(read()).rejects.toThrow('HTTP 503');
    }
  });
});
