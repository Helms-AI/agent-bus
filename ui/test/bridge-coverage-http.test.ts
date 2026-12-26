// @vitest-environment node
import { mkdirSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join, sep } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { createUiHttpServer } from '../server/http';
import { NamespaceBridges } from '../server/namespaces';

let dir: string;
let url: string;
let source: CliBusSource;
let bridges: NamespaceBridges;
let listener: ReturnType<typeof createUiHttpServer>;

beforeEach(async () => {
  dir = mkdtempSync(join(tmpdir(), 'bridge-assets-'));
  const config = loadConfig({
    AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_OPERATOR_HANDLE: 'reader', AGENT_BUS_UI_PUBLIC_DIR: dir + sep,
  });
  source = new CliBusSource(config);
  vi.spyOn(source, 'callTool').mockResolvedValue([]);
  vi.spyOn(source, 'runCli').mockResolvedValue({});
  bridges = new NamespaceBridges(config, () => source);
  listener = createUiHttpServer(config, bridges);
  await new Promise<void>((resolve, reject) => {
    listener.once('error', reject);
    listener.listen(0, '127.0.0.1', resolve);
  });
  const address = listener.address();
  if (!address || typeof address === 'string') throw new Error('missing test listener');
  url = 'http://127.0.0.1:' + address.port;
});
afterEach(async () => {
  listener.closeAllConnections();
  await new Promise<void>(resolve => listener.close(() => resolve()));
  await bridges.stop();
  vi.restoreAllMocks();
  rmSync(dir, { recursive: true, force: true });
});

async function api(route: string, status = 200, init?: RequestInit): Promise<unknown> {
  const response = await fetch(url + '/api/' + route, init);
  expect(response.status).toBe(status);
  expect(response.headers.get('cache-control')).toBe('no-store');
  return response.json();
}

describe('Console HTTP views', () => {
  it('serves a current index and immutable versioned binary assets with separate caching policies', async () => {
    mkdirSync(join(dir, 'assets'));
    writeFileSync(join(dir, 'index.html'), '<main>Demo</main>');
    writeFileSync(join(dir, 'assets', 'font.bin'), Buffer.from([1, 2]));
    const home = await fetch(url);
    expect(home.headers.get('cache-control')).toBe('no-store');
    expect(await home.text()).toBe('<main>Demo</main>');
    const font = await fetch(url + '/assets/font.bin');
    expect(font.headers.get('cache-control')).toContain('immutable');
    expect(font.headers.get('content-type')).toBe('application/octet-stream');
    expect([...new Uint8Array(await font.arrayBuffer())]).toEqual([1, 2]);
    expect((await fetch(url + '/assets')).status).toBe(404);
    expect(await api('unknown', 404)).toMatchObject({ code: 'unknown_endpoint' });
  });

  it('exposes the running connection and routes operator diagnostics through the same source', async () => {
    expect(await api('health', 503)).toMatchObject({ ok: false, ready: false });
    vi.mocked(source.callTool).mockImplementation(async (name, args) => {
      if (name === 'status') return { backbone: { type: 'nats', namespace: 'local' } };
      if (name === 'doctor') return { ok: 1, checks: [null, { id: 'check', text: 'Ready' }] };
      if (name === 'room_list' && args?.['state'] === 'archived') return [{ name: 'old', state: 'archived' }];
      if (name === 'config_explain') return { effective: { ui: { enabled: true } }, sources: { ui: 'site' } };
      if (name === 'nats_grants') return { buckets: ['sessions', {}, { name: 'data' }] };
      return [];
    });
    await bridges.start();
    expect(await api('health')).toMatchObject({ ready: true, ok: true });
    expect(await api('namespaces/default/doctor?offline=1')).toMatchObject({ ok: 1, checks: [{ id: 'check', detail: 'Ready' }] });
    expect(source.callTool).toHaveBeenCalledWith('doctor', { offline: true });
    expect(await api('actions/doctor', 200, { method: 'POST' })).toMatchObject({ result: { ok: 1 } });
    expect(vi.mocked(source.callTool).mock.calls.filter(([name]) => name === 'doctor')).toHaveLength(1);
    expect(await api('config')).toEqual({ rows: [{ key: 'ui.enabled', source: 'site', value: 'true' }] });
    expect(await api('grants')).toMatchObject({ stream: 'ABUS_local', buckets: [{ name: 'sessions', kind: 'kv' }, { name: 'data', kind: 'kv' }] });
    expect(await api('rooms/archived')).toMatchObject({ rooms: [{ name: 'old', state: 'archived' }] });
  });

  it('normalizes extension probes, partial failures and legacy dead-letter entries', async () => {
    vi.mocked(source.callTool).mockImplementation(async name => {
      if (name === 'extension_health') return { sample: { ok: false, code: 'inactive', written: 1, queued_inbound: 4, nacked: 2 } };
      if (name === 'extension_dlq') return { items: [
        false, { id: 'a', sequence: 3, error: { message: 'paused' }, ts: 'yesterday' },
        { error: { code: 'offline' }, failed_at: 'today' }, { error: 'failed' }, { reason: 'retry' }, {},
      ] };
      if (name === 'extension_logs') return { lines: [false, 'running'], supervisor_id: 'node' };
      return null;
    });
    expect(await api('extensions/sample/detail')).toEqual({
      name: 'sample', health: { 'Last error': 'inactive', 'Events written': '1', 'Queued inbound': '4', Nacked: '2' },
      dlq: [
        { id: 'a', seq: 3, error: 'paused', at: 'yesterday', attempts: 1 },
        ...['offline', 'failed', 'retry', 'unknown error'].map((error, i) =>
          ({ id: null, error, at: i === 0 ? 'today' : null, seq: 0, attempts: 1 })),
      ],
    });
    expect(await api('extensions/sample/logs')).toMatchObject({ lines: ['running'], supervisorId: 'node' });
    expect(source.callTool).toHaveBeenCalledWith('extension_logs', { name: 'sample', lines: 100 });
    vi.mocked(source.callTool).mockResolvedValue(null);
    expect(await api('extensions/sample/detail')).toEqual({ name: 'sample', health: {}, dlq: [] });
    expect(await api('extensions/sample/logs')).toMatchObject({ lines: [] });
    for (const view of ['logs', 'detail']) {
      expect(await api('extensions/Bad/' + view, 400)).toMatchObject({ code: 'invalid_extension' });
    }
  });

  it('wraps unexpected failures and drops sensitive diagnostic values', async () => {
    vi.stubEnv('AGENT_BUS_NATS_TOKEN', 'example-value');
    try {
      vi.mocked(source.callTool).mockRejectedValueOnce('unavailable example-value');
      expect(await api('config', 500)).toEqual({ ok: false, code: 'internal_error', error: 'unavailable [REDACTED]' });
    } finally {
      vi.unstubAllEnvs();
    }
  });

  it('starts event streams from the query cursor and gives reconnection headers precedence', async () => {
    const subscribe = vi.spyOn(bridges.get()!, 'subscribeEvents');
    for (const cursor of [undefined, '19']) {
      const response = await fetch(url + '/api/events?lastEventId=8', { headers: cursor ? { 'last-event-id': cursor } : {} });
      expect(response.headers.get('content-type')).toContain('text/event-stream');
      const reader = response.body!.getReader();
      try {
        expect(new TextDecoder().decode((await reader.read()).value)).toContain('retry: 1500');
        expect(subscribe.mock.calls.at(-1)?.[1]).toBe(cursor ? 19 : 8);
      } finally {
        await reader.cancel();
      }
      await vi.waitFor(() => expect(bridges.get()?.getHealth().clients).toBe(0));
    }
  });

  it('streams >95% smaller typed delta frames on 500-message fixture and supports ?mode=snapshot opt-out', async () => {
    const baseMessages = Array.from({ length: 500 }, (_, i) => ({
      id: `msg-${String(i).padStart(4, '0')}`,
      ts: new Date(Date.UTC(2026, 11, 12, 12, 0, i)).toISOString(),
      from: 'worker',
      to: 'ops',
      room: 'ops',
      marker: 'PROGRESS',
      subject: `Update ${i}`,
      body: `Payload line for message ${i} `.repeat(20),
      signature_verified: true,
    }));
    let messages = [...baseMessages];
    vi.mocked(source.callTool).mockImplementation(async (name) => {
      if (name === 'status') return { identity: { address: 'reader' } };
      if (name === 'inbox') return messages;
      if (name === 'room_list') return [{ name: 'ops', state: 'open' }];
      return [];
    });
    await bridges.start();

    const deltaRes = await fetch(url + '/api/events');
    const snapRes = await fetch(url + '/api/events?mode=snapshot');
    const deltaReader = deltaRes.body!.getReader();
    const snapReader = snapRes.body!.getReader();
    const decoder = new TextDecoder();

    async function readEvent(reader: ReadableStreamDefaultReader<Uint8Array>, buf: { text: string }): Promise<string> {
      while (!buf.text.includes('\n\n')) {
        const { value, done } = await reader.read();
        if (done) break;
        buf.text += decoder.decode(value, { stream: true });
      }
      const idx = buf.text.indexOf('\n\n');
      const frame = buf.text.slice(0, idx + 2);
      buf.text = buf.text.slice(idx + 2);
      return frame;
    }

    const deltaBuf = { text: '' };
    const snapBuf = { text: '' };
    try {
      // retry + initial snapshot
      await readEvent(deltaReader, deltaBuf);
      const initialSnap = await readEvent(deltaReader, deltaBuf);
      expect(initialSnap).toContain('event: snapshot\n');
      await readEvent(snapReader, snapBuf);
      await readEvent(snapReader, snapBuf);

      // Append 1 new message (501st -> evicts oldest, keeping 500 window)
      messages = [
        ...baseMessages,
        {
          id: 'msg-0500',
          ts: new Date(Date.UTC(2026, 11, 12, 12, 10, 0)).toISOString(),
          from: 'worker',
          to: 'ops',
          room: 'ops',
          marker: 'PROGRESS',
          subject: 'Update 500',
          body: 'Incremental delta message',
          signature_verified: true,
        },
      ];
      await bridges.get()!.refreshAll();

      const deltaFrame = await readEvent(deltaReader, deltaBuf);
      const legacyFrame = await readEvent(snapReader, snapBuf);
      expect(deltaFrame).toContain('event: delta\n');
      expect(deltaFrame).toContain('"kind":"envelope_upsert"');
      expect(deltaFrame).toContain('"id":"msg-0500"');
      expect(legacyFrame).toContain('event: snapshot\n');
      // Verify >95% byte reduction compared to full snapshot
      expect(Buffer.byteLength(deltaFrame, 'utf8')).toBeLessThan(Buffer.byteLength(initialSnap, 'utf8') * 0.05);

      // Reconnecting with Last-Event-ID of initial snapshot replays the single missed delta
      const initialIdMatch = /^id: (\d+)/m.exec(initialSnap);
      expect(initialIdMatch?.[1]).toBeTruthy();
      const resumeRes = await fetch(url + '/api/events', {
        headers: { 'last-event-id': initialIdMatch![1]! },
      });
      const resumeReader = resumeRes.body!.getReader();
      const resumeBuf = { text: '' };
      try {
        await readEvent(resumeReader, resumeBuf); // retry
        const replayed = await readEvent(resumeReader, resumeBuf);
        expect(replayed).toContain('event: delta\n');
        expect(replayed).toContain('"id":"msg-0500"');
      } finally {
        await resumeReader.cancel();
      }
    } finally {
      await deltaReader.cancel();
      await snapReader.cancel();
    }
  });
});

describe('project-scoped operator state', () => {
  afterEach(() => vi.unstubAllEnvs());

  it('records a read once requested for a verified room post from another mailbox', async () => {
    vi.stubEnv('AGENT_BUS_AUTO_SEEN', '1');
    vi.mocked(source.callTool).mockImplementation(async name => {
      if (name === 'status') return { identity: { address: 'reader' } };
      if (name === 'inbox') {
        const event = { to: 'build', room: 'build', from: 'worker', signature_verified: true };
        return [{ ...event, id: 'empty' }, { ...event, id: 'status', body: 'Ready' }];
      }
      return [];
    });
    await bridges.start();
    const route = 'namespaces/default/seen';
    const body = JSON.stringify({ id: 'status' });
    const headers = { origin: url, 'x-message-read': '1' };
    expect(await api(route, 403, { method: 'POST', body })).toBeNull();
    expect(await api(route, 403, { method: 'POST', headers, body: '{}' })).toBeNull();
    expect(await api(route, 403, { method: 'POST', headers, body: JSON.stringify({ id: 'empty' }) })).toBeNull();
    expect(source.runCli).not.toHaveBeenCalled();
    expect(await api(route, 200, { method: 'POST', headers, body })).toEqual({ ok: true });
    expect(source.runCli).toHaveBeenCalledWith(['react', 'status', 'eyes', '--room', 'build']);
  });

  it('limits operator wake choices to notifications and reads back the saved preference and last receipt', async () => {
    const route = 'namespaces/default/wake';
    const target = 'default.operator.reader';
    const root = join(dir, 'wake');
    const directory = join(root, target);
    vi.stubEnv('AGENT_BUS_WAKE_DIR', root);
    vi.stubEnv('AGENT_BUS_UI_WAKE_TARGETS', target);
    mkdirSync(root, { mode: 0o700 });
    mkdirSync(directory, { mode: 0o700 });
    vi.mocked(source.callTool).mockImplementation(async name =>
      name === 'status' ? { backbone: { type: 'nats', namespace: 'review' } } : []);
    await bridges.start();
    const write = (name: string, data: object): void =>
      writeFileSync(join(directory, name + '.json'), JSON.stringify(data), { mode: 0o600 });
    expect(await api(route)).toBeNull();
    write('binding', { namespace: 'review', profile: 'default', endpoint: 'reader', kind: 'operator' });
    expect(await api(route)).toBeNull();
    write('heartbeat', { allowed: ['notify', 'launch', 'resume'], online: true, at: Date.now() - 60000 });
    write('checkpoint', { receipts: [{ state: 'queued' }, { state: 'accepted' }] });
    expect(await api(route)).toEqual({
      target, mentions: 'notify', requests: 'notify', modes: ['off', 'notify'], state: 'accepted', online: false,
    });
    const headers = { origin: url, 'x-wake-preferences': '1' };
    const preferences = { target, namespace: 'review', mentions: 'off', requests: 'notify' };
    const body = JSON.stringify(preferences);
    expect(await api(route, 403, { method: 'POST', body })).toBeNull();
    expect(await api(route, 403, { method: 'POST', headers, body: JSON.stringify({ ...preferences, namespace: 'other' }) })).toBeNull();
    expect(await api(route, 200, { method: 'POST', headers, body })).toMatchObject({ mentions: 'off' });
    expect(await api(route)).toMatchObject({ mentions: 'off' });
    writeFileSync(join(directory, 'heartbeat.json'), '{');
    expect(await api(route, 503)).toBeNull();
  });
});
