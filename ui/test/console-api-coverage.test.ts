import { afterEach, expect, it, vi } from 'vitest';
import type { WakeView } from '../server/wake';
import { BusApiClient } from '../src/api/client';
import { operatorSnapshot } from './fixtures/operator-snapshot';

afterEach(() => {
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

it('scopes receipts and wake preferences to the connection and posts only writable fields', async () => {
  const client = new BusApiClient('/console', 'work');
  const wake: WakeView = {
    target: 'worker', mentions: 'notify', requests: 'off', state: 'ready', online: true, modes: ['notify', 'off'],
  };
  const http = vi.fn<typeof fetch>().mockResolvedValueOnce(new Response(null, { status: 204 }))
    .mockResolvedValueOnce(Response.json(wake)).mockResolvedValueOnce(Response.json(wake))
    .mockResolvedValueOnce(Response.json({}));
  vi.stubGlobal('fetch', http);
  await client.seen('request-1');
  expect(http).toHaveBeenCalledWith('/console/api/namespaces/work/seen', {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Message-Read': '1' },
    body: JSON.stringify({ id: 'request-1' }),
  });
  await expect(client.wake()).resolves.toEqual(wake);
  expect(http).toHaveBeenLastCalledWith('/console/api/namespaces/work/wake', { cache: 'no-store' });
  await expect(client.wake(wake, 'review')).resolves.toEqual(wake);
  expect(http).toHaveBeenLastCalledWith('/console/api/namespaces/work/wake', {
    method: 'POST', headers: { 'Content-Type': 'application/json', 'X-Wake-Preferences': '1' },
    body: JSON.stringify({ namespace: 'review', target: 'worker', mentions: 'notify', requests: 'off' }),
  });
  await client.getDoctor();
  expect(http).toHaveBeenLastCalledWith('/console/api/namespaces/work/doctor', { cache: 'no-store' });
});

it('distinguishes a failed receipt from an unavailable wake listener and snapshot', async () => {
  const client = new BusApiClient();
  vi.stubGlobal('fetch', vi.fn<typeof fetch>().mockImplementation(async () => Response.json({ error: 'Not ready' }, { status: 503 })));
  await expect(client.seen('receipt')).rejects.toThrow('Read receipt unavailable');
  await expect(client.wake()).rejects.toThrow('Wake listener unavailable');
  await expect(client.getSnapshot()).rejects.toThrow('Not ready');
});

it('retries a failed stream constructor, rejects malformed sequences and closes once', () => {
  vi.useFakeTimers();
  vi.spyOn(document, 'hidden', 'get').mockReturnValue(false);
  const socket = Object.assign(new EventTarget(), { close: vi.fn() });
  let attempts = 0;
  vi.stubGlobal('EventSource', class {
    constructor() {
      if (++attempts === 1) throw new Error('Transport unavailable');
      return socket;
    }
  });
  const onStateChange = vi.fn();
  const onSnapshot = vi.fn();
  const stop = new BusApiClient().connectStream({ onStateChange, onSnapshot });
  try {
    expect(onStateChange).toHaveBeenLastCalledWith('reconnecting', 1, 'stream unavailable');
    vi.advanceTimersByTime(600);
    for (const lastEventId of ['-1', '1.2', 'invalid', '1']) {
      socket.dispatchEvent(new MessageEvent('snapshot', { lastEventId, data: JSON.stringify(operatorSnapshot()) }));
    }
    expect(onSnapshot).toHaveBeenCalledTimes(1);
    for (const data of ['{', 'null', '{"seq":-1}', '{"seq":2.4}']) {
      socket.dispatchEvent(new MessageEvent('heartbeat', { data }));
    }
    expect(onStateChange).toHaveBeenLastCalledWith('connected', 0, null);
    window.dispatchEvent(new Event('offline'));
    window.dispatchEvent(new Event('offline'));
    document.dispatchEvent(new Event('visibilitychange'));
    expect(attempts).toBe(2);
    expect(socket.close).toHaveBeenCalledOnce();
  } finally {
    stop();
    stop();
  }
  expect(onStateChange.mock.calls.filter((args) => args[2] === 'closed')).toHaveLength(1);
});
