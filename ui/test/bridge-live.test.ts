// @vitest-environment node
import { appendFileSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi, type MockInstance } from 'vitest';
import { CliBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BusBridgeFacade } from '../server/facade';

const operator = { handle: 'observer', name: 'Observer' };

interface Gate {
  readonly promise: Promise<void>;
  readonly resolve: () => void;
}

interface Message {
  readonly id: string;
  readonly ts: string;
  readonly room: string;
  readonly to: string;
  readonly from: string;
  readonly body: string;
}

interface Fixture {
  readonly facade: BusBridgeFacade;
  readonly read: MockInstance<CliBusSource['callTool']>;
  readonly command: MockInstance<CliBusSource['runCli']>;
  readonly frames: string[];
  readonly watch: () => () => void;
  readonly notify: () => void;
}

function deferred(): Gate {
  let resolve = (): void => {};
  const promise = new Promise<void>(done => { resolve = done; });
  return { promise, resolve };
}

function message(id: number): Message {
  return { id: String(id), ts: new Date(1700000000000 + id).toISOString(), room: 'build', to: 'build', from: 'sender', body: 'Ready' };
}

function fixture(path?: string, mode: 'operator' | 'readonly' = 'operator'): Fixture {
  const config = loadConfig({
    AGENT_BUS_UI_MODE: mode, AGENT_BUS_OPERATOR_HANDLE: mode === 'operator' ? operator.handle : undefined, AGENT_BUS_UI_WIRETAP: path,
  });
  const source = new CliBusSource(config);
  const read = vi.spyOn(source, 'callTool').mockResolvedValue([]);
  const command = vi.spyOn(source, 'runCli').mockResolvedValue({});
  let notify = (_uri: string): void => {};
  vi.spyOn(source, 'onResourceUpdated').mockImplementation((receive) => {
    notify = receive;
    return () => { notify = () => {}; };
  });
  const facade = new BusBridgeFacade(config, source);
  const frames: string[] = [];
  const watch = (): (() => void) => facade.subscribeEvents({
    write(frame) {
      if (frame.includes('event: snapshot') || frame.includes('event: delta')) frames.push(frame);
      return true;
    },
  }, 0);
  return { facade, read, command, frames, watch, notify: (): void => notify('agent-bus://inbox/unread') };
}

describe('live console reconciliation', () => {
  beforeEach(() => { vi.useFakeTimers(); });
  afterEach(() => { vi.useRealTimers(); vi.restoreAllMocks(); });

  it.each(['status', 'update_status'])('keeps the release version stable when %s arrives first', async (first) => {
    const { facade, read, watch, frames, notify } = fixture();
    const gate = deferred();
    const sender = 'ab12cd34ef56';
    let release = '2.11.1';
    read.mockImplementation(async name => {
      if (name !== 'status' && name !== 'update_status') return [];
      if (name !== first) await gate.promise;
      return { version: name === 'status' ? sender : release };
    });
    const start = facade.start();
    const stop = watch();
    try {
      await vi.advanceTimersByTimeAsync(100);
      const initial = first === 'status' ? sender : release;
      expect(facade.getHealth().version).toBe(initial);
      expect(facade.getSnapshot().status.version).toBe(initial);
      gate.resolve();
      await start;
      expect(facade.getSnapshot().status.version).toBe(release);
      expect(facade.getHealth().version).toBe(release);
      const count = frames.length;
      for (let i = 0; i < 12; i++) {
        notify();
        await vi.advanceTimersByTimeAsync(5000);
      }
      expect(frames).toHaveLength(count);
      expect(facade.getSnapshot().status.version).toBe(release);
      release = '2.11.2';
      await vi.advanceTimersByTimeAsync(5100);
      expect(frames).toHaveLength(count + 1);
      expect(facade.getHealth().version).toBe(release);
      expect(facade.getSnapshot().status.version).toBe(release);
    } finally {
      gate.resolve();
      stop();
      await facade.stop();
    }
  });

  it('orders fractional timestamps by time and sequence when a burst crosses a precision boundary', async () => {
    const { facade, read } = fixture();
    read.mockImplementation(async name => name === 'inbox' ? [
      { ...message(1), ts: '2026-06-01T00:00:00.120Z' },
      { ...message(2), ts: '2026-06-01T00:00:00.120001Z' },
      { ...message(3), ts: '2026-06-01T00:00:01Z' },
      { ...message(4), ts: '2026-06-01T00:00:01.001Z' },
    ] : []);
    try {
      await facade.start();
      expect(facade.getSnapshot().envelopes.map(env => env.id)).toEqual(['1', '2', '3', '4']);
    } finally {
      await facade.stop();
    }
  });

  it.each(['inbox', 'wiretap'])('keeps verification attached to the wiretap payload with %s first', async (first) => {
    const dir = mkdtempSync(join(tmpdir(), 'console-proof-'));
    const path = join(dir, 'events.ndjson');
    const tap = [message(1), message(2)].map((envelope, i) => JSON.stringify({
      seq: 26 + i, kind: 'post', signature_verified: true, envelope,
    }) + '\n').join('');
    writeFileSync(path, first === 'wiretap' ? tap : '');
    const { facade, read, notify } = fixture(path);
    read.mockImplementation(async name => name === 'inbox' ? [
      { ...message(1), session_auth: { sig: 'signature' }, handled: true },
      { ...message(2), body: 'different', session_auth: { sig: 'signature' }, held: true },
    ] : []);
    try {
      await facade.start();
      if (first === 'inbox') {
        expect(facade.getSnapshot().envelopes[0]?.signatureState).toBe('signed');
        appendFileSync(path, tap);
        await vi.advanceTimersByTimeAsync(100);
      }
      notify();
      await vi.advanceTimersByTimeAsync(100);
      expect(facade.getSnapshot().envelopes).toMatchObject([
        { id: '1', seq: 26, signatureState: 'verified', body: 'Ready', handled: true },
        { id: '2', seq: 27, signatureState: 'verified', body: 'Ready', held: false },
      ]);
    } finally {
      await facade.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it('keeps signed metadata intact across matching envelope IDs while accepting an exact disposition update', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-disposition-'));
    const path = join(dir, 'events.ndjson');
    const base = {
      ...message(1), marker: 'QUESTION', needs: 'answer', subject: 'Release review', thread: 'release',
      refs: ['https://example.test/check'], reply_to: null, ttl: 60, via: ['nats'],
    };
    const mismatches = [
      { from: 'other-sender' }, { to: 'room:build' }, { room: 'another-room' },
      { ts: '2026-12-14T12:00:00Z' }, { thread: 'other-thread' }, { reply_to: 'other-parent' },
      { subject: 'Other review' }, { marker: 'PROGRESS' }, { needs: 'none' },
      { ttl: 90 }, { refs: ['https://example.test/other'] }, { fields: { stage: 'other' } },
      { protocol: { id: 'other', revision: 'another-digest', sequence: 2 } }, { via: ['local'] },
    ];
    const envelopes = [...mismatches, {}].map((_, index) => ({ ...base, id: String(index + 1) }));
    writeFileSync(path, envelopes.map((envelope, index) => JSON.stringify({
      seq: index + 1, kind: 'post', signature_verified: true, envelope,
    })).join('\n') + '\n');
    const { facade, read, notify } = fixture(path);
    let handled = false;
    read.mockImplementation(async name => name === 'inbox' ? envelopes.map((env, index) => ({
      ...env, ...mismatches[index], handled, signature_verified: true,
    })) : []);
    try {
      await facade.start();
      expect(facade.getSnapshot().envelopes).toHaveLength(envelopes.length);
      handled = true;
      notify();
      await vi.advanceTimersByTimeAsync(100);
      const snapshot = facade.getSnapshot().envelopes;
      expect(snapshot.map(env => env.handled)).toEqual([...mismatches.map(() => false), true]);
      for (const env of snapshot) {
        expect(env).toMatchObject({
          signatureState: 'verified', subject: base.subject, body: base.body, thread: base.thread, refs: base.refs, via: base.via,
        });
      }
    } finally {
      await facade.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it('keeps heartbeats and the wiretap live during startup and releases them on early shutdown', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-start-'));
    const path = join(dir, 'events.ndjson');
    writeFileSync(path, '');
    const gate = deferred();
    vi.spyOn(CliBusSource.prototype, 'start').mockReturnValue(gate.promise);
    const { facade, read } = fixture(path, 'readonly');
    const frames: string[] = [];
    const end = vi.fn();
    facade.subscribeEvents({ write(frame) { frames.push(frame); return true; }, end }, 0);
    const start = facade.start();
    try {
      appendFileSync(path, JSON.stringify({ seq: 1, kind: 'post', envelope: message(1) }) + '\n');
      await vi.advanceTimersByTimeAsync(4100);
      expect(frames.some(frame => frame.includes('"id":"1"'))).toBe(true);
      expect(frames.at(-1)).toContain('event: heartbeat');
    } finally {
      await facade.stop();
      gate.resolve();
      await start;
      rmSync(dir, { recursive: true, force: true });
    }
    await vi.advanceTimersByTimeAsync(10000);
    expect(end).toHaveBeenCalledTimes(1);
    expect(read).not.toHaveBeenCalled();
    expect(facade.getHealth().clients).toBe(0);
  });

  it('sends no duplicate idle snapshots and keeps a trailing read for changes during a slow inbox request', async () => {
    const { facade, read, watch, frames, notify } = fixture();
    await facade.start();
    const stop = watch();
    try {
      await vi.advanceTimersByTimeAsync(5100);
      expect(frames).toHaveLength(1);
      read.mockClear();
      const gate = deferred();
      let calls = 0;
      read.mockImplementation(async name => {
        if (name !== 'inbox') return [];
        const n = ++calls;
        if (n === 1) await gate.promise;
        return [message(n)];
      });
      notify();
      await vi.advanceTimersByTimeAsync(100);
      expect(calls).toBe(1);
      for (let index = 0; index < 100; index++) notify();
      await vi.advanceTimersByTimeAsync(100);
      expect(calls).toBe(1);
      gate.resolve();
      await vi.advanceTimersByTimeAsync(200);
      expect(calls).toBe(2);
      expect(read.mock.calls.some(([name]) => name === 'extension_list')).toBe(false);
      expect(frames.length).toBeLessThanOrEqual(3);
      expect(frames.at(-1)).toContain('"id":"2"');
    } finally {
      stop();
      await facade.stop();
    }
  });

  it('keeps the inbox live while an unrelated source call stalls, then reports core failure and recovery', async () => {
    const { facade, read, watch, frames, notify } = fixture();
    const gate = deferred();
    let coreDown = false;
    let version = 1;
    read.mockImplementation(async (name, args) => {
      if (name === 'extension_list') await gate.promise;
      if (name === 'status' && !args?.['transport_only']) await gate.promise;
      if (name === 'room_list') return [{ name: 'build', state: 'open', purpose: 'Build reports' }];
      if (coreDown && (name === 'status' || name === 'identity_list')) throw new Error('source offline');
      return name === 'inbox' ? [message(version)] : [];
    });
    const start = facade.start();
    const stop = watch();
    try {
      await vi.advanceTimersByTimeAsync(150);
      expect(frames.at(-1)).toContain('"id":"1"');
      expect(frames.at(-1)).toContain('Build reports');
      version = 2;
      notify();
      await vi.advanceTimersByTimeAsync(150);
      expect(frames.at(-1)).toContain('"id":"2"');
      coreDown = true;
      notify();
      await vi.advanceTimersByTimeAsync(150);
      expect(facade.getHealth()).toMatchObject({ ready: true, ok: false, lastError: expect.stringContaining('source offline') });
      coreDown = false;
      notify();
      await vi.advanceTimersByTimeAsync(150);
      expect(facade.getHealth()).toMatchObject({ ok: true, lastError: null });
    } finally {
      gate.resolve();
      await start;
      stop();
      await facade.stop();
    }
  });

  it('keeps wiretap ingestion independent of snapshot reads and publishes once to all subscribers', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-live-'));
    const path = join(dir, 'events.ndjson');
    writeFileSync(path, '');
    const { facade, watch, frames } = fixture(path);
    await facade.start();
    const stop = watch();
    try {
      appendFileSync(path, JSON.stringify({ seq: 1, kind: 'post', envelope: message(42) }) + '\n');
      facade.getSnapshot();
      expect(frames).toHaveLength(1);
      await vi.advanceTimersByTimeAsync(900);
      expect(frames.filter(f => f.includes('"id":"42"'))).toHaveLength(1);
      expect(frames.at(-1)).toContain('"id":"42"');
    } finally {
      stop();
      await facade.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it('includes the latest equal-priority post past a full page without a wiretap', async () => {
    const { facade, read } = fixture();
    const posts = Array.from({ length: 251 }, (_, index) => message(index + 1));
    read.mockImplementation(async (name, args) => {
      if (name !== 'inbox') return [];
      return args?.['latest'] ? posts.slice(-250) : posts.slice(0, 250);
    });
    await facade.refreshAll();
    expect(read).toHaveBeenCalledWith('inbox', { all: true, peek: true, latest: true, limit: 250 });
    expect(facade.getSnapshot().envelopes.at(-1)?.id).toBe('251');
  });

  it('supports older inbox schemas but never retries a failed read or reports stale operator status as live', async () => {
    const { facade, read } = fixture();
    let failure = '';
    let peeks = 0;
    read.mockImplementation(async (name, args) => {
      if (name === 'status' && failure === name) throw new Error('unavailable');
      if (name !== 'inbox') return [];
      peeks++;
      if (failure === name) throw new Error('private route details');
      if (args?.['latest']) throw new Error('invalid argument latest');
      return [message(1)];
    });
    await facade.refreshAll();
    expect(peeks).toBe(2);
    expect(facade.getHealth().ok).toBe(true);
    failure = 'inbox';
    await facade.refreshAll();
    expect(peeks).toBe(3);
    expect(facade.getHealth()).toMatchObject({ ok: false, lastError: 'Inbox unavailable' });
    expect(facade.getSnapshot().envelopes.at(-1)?.id).toBe('1');
    failure = 'status';
    await facade.refreshAll();
    expect(facade.getHealth().ok).toBe(false);
  });

  it('bounds the retained mailbox even without a wiretap', async () => {
    const { facade, read } = fixture();
    for (let batch = 0; batch < 6; batch++) {
      read.mockImplementation(async name => name === 'inbox'
        ? Array.from({ length: 250 }, (_, index) => message(batch * 250 + index)) : []);
      await facade.refreshAll();
    }
    expect(facade.getHealth().envelopes).toBe(1000);
    const visible = facade.getSnapshot().envelopes;
    expect(visible).toHaveLength(500);
    expect(visible[0]?.id).toBe('1000');
    expect(visible.at(-1)?.id).toBe('1499');
  });

  it('surfaces an operator inbox failure and recovers while auxiliary failures remain isolated', async () => {
    const { facade, read, watch, frames, notify } = fixture();
    let failed = true;
    read.mockImplementation(async name => {
      if (name === 'extension_list' || (failed && name === 'inbox')) throw new Error('read failed');
      return [];
    });
    await facade.start();
    const stop = watch();
    try {
      expect(facade.getHealth()).toMatchObject({ ok: false, lastError: expect.stringContaining('Inbox unavailable') });
      failed = false;
      notify();
      await vi.advanceTimersByTimeAsync(100);
      expect(frames.at(-1)).toContain('"connected":true');
      expect(facade.getHealth()).toMatchObject({ ok: true, lastError: null });
    } finally {
      stop();
      await facade.stop();
    }
  });

  it('publishes wiretap loss, recovery and traffic during a slow passive inbox read', async () => {
    const dir = mkdtempSync(join(tmpdir(), 'console-observer-'));
    const path = join(dir, 'events.ndjson');
    const { facade, read, frames, watch } = fixture(path, 'readonly');
    const gate = deferred();
    read.mockImplementation(async name => {
      if (name === 'inbox') {
        await gate.promise;
        throw new Error('No inbox');
      }
      return [];
    });
    const start = facade.start();
    const stop = watch();
    try {
      await vi.advanceTimersByTimeAsync(100);
      expect(facade.getHealth()).toMatchObject({ ok: false, lastError: 'Room wiretap unavailable' });
      writeFileSync(path, JSON.stringify({ seq: 1, kind: 'post', envelope: message(42) }) + '\n');
      await vi.advanceTimersByTimeAsync(900);
      expect(frames.at(-1)).toContain('"id":"42"');
      expect(facade.getHealth()).toMatchObject({ ok: true, ready: true, lastError: null });
      gate.resolve();
      await start;
      expect(facade.getHealth().ok).toBe(true);
      rmSync(path);
      await vi.advanceTimersByTimeAsync(900);
      expect(frames.at(-1)).toContain('Room wiretap unavailable');
      writeFileSync(path, '');
      await vi.advanceTimersByTimeAsync(900);
      expect(facade.getHealth().ok).toBe(true);
    } finally {
      gate.resolve();
      await start;
      stop();
      await facade.stop();
      rmSync(dir, { recursive: true, force: true });
    }
  });

  it('reports confirmed delivery to its sender before slow reconciliation and keeps direct messages private', async () => {
    const { facade, read, command, watch, frames } = fixture();
    read.mockImplementation(async name => name === 'status' ? { identity: { address: 'sender' } } : []);
    await facade.start();
    const stop = watch();
    const guest: string[] = [];
    const detach = facade.subscribeEvents({ write(frame) { guest.push(frame); return true; } }, 0, { handle: 'guest', name: 'Guest' });
    const gate = deferred();
    read.mockImplementation(async () => { await gate.promise; return []; });
    command.mockResolvedValue({ delivered: ['local'], envelope: { ...message(1), room: null, to: 'other', body: 'Sender only' } });
    let done = false;
    const send = facade.executeAction('send', { to: 'other', body: 'Sender only' }, operator).then(() => { done = true; });
    try {
      await vi.advanceTimersByTimeAsync(100);
      expect(done).toBe(true);
      expect(frames.at(-1)).toContain('Sender only');
      expect(guest.join('')).not.toContain('Sender only');
    } finally {
      gate.resolve();
      await send;
      stop();
      detach();
      await facade.stop();
    }
  });

  it('batches simultaneous presence updates and cancels queued work on shutdown', async () => {
    const { facade, read, command } = fixture();
    await facade.start();
    const report = (): Promise<unknown> => facade.executeAction('presence', { presence: 'active' }, operator);
    try {
      read.mockClear();
      await Promise.all([report(), report(), report()]);
      expect(command).toHaveBeenCalledTimes(3);
      await vi.advanceTimersByTimeAsync(100);
      expect(read.mock.calls.filter(([name]) => name === 'identity_list')).toHaveLength(1);
      expect(read.mock.calls.some(([name]) => name === 'extension_list')).toBe(false);
      await report();
      read.mockClear();
    } finally {
      await facade.stop();
    }
    await vi.advanceTimersByTimeAsync(60000);
    expect(read).not.toHaveBeenCalled();
  });
});

describe('connection labels', () => {
  it('does not advertise a standby namespace or one destination for several routes', async () => {
    const { facade, read } = fixture();
    const backbone = { type: 'nats', adapter: 'east', namespace: 'development', servers: ['tls://example.test:4222'] };
    try {
      for (const routes of [['west'], ['east', 'west'], ['east']]) {
        read.mockImplementation(async name => name === 'status' ? { backbone: { ...backbone, primary_routes: routes } } : []);
        await facade.refreshAll();
        const { status } = facade.getSnapshot();
        if (routes.length === 1 && routes[0] === 'east') {
          expect(status.namespace).toBe('development');
        } else {
          expect(status.namespace).toBeUndefined();
          expect(status.endpointHost).toBeNull();
        }
      }
    } finally {
      await facade.stop();
    }
  });
});
