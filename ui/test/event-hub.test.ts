import { describe, expect, it, vi } from 'vitest';
import { SseEventHub } from '../server/event-hub.js';

describe('complete snapshot streams', () => {
  it('detaches blocked writers on shutdown and restarts with a new initial frame', () => {
    const hub = new SseEventHub<number>();
    const sink = { write: vi.fn(() => false), once: vi.fn(), off: vi.fn(), destroy: vi.fn() };
    hub.subscribe(sink, 0, () => 0);
    hub.emitSnapshot(1);
    hub.heartbeat();
    expect(sink.write).toHaveBeenCalledTimes(1);
    hub.close();
    expect(sink.off).toHaveBeenCalledWith('drain', sink.once.mock.calls[0]?.[1]);
    expect(sink.destroy).toHaveBeenCalledTimes(1);
    expect(hub.clientCount).toBe(0);
    const frames: string[] = [];
    hub.subscribe({ write(text) { frames.push(text); return true; } }, 10, () => 99);
    expect(frames[0]).toContain('data: 99');
  });
  it('drops a broken stream without interrupting healthy subscribers or advancing equivalent state', () => {
    const hub = new SseEventHub<number>();
    const healthy = { write: vi.fn<(frame: string) => boolean>(() => true), end: vi.fn() };
    const broken = { write: vi.fn().mockReturnValueOnce(true).mockImplementation(() => {
      throw new Error('stream closed during write');
    }) };
    hub.subscribe(broken, 0, () => 0);
    hub.subscribe(healthy, 0, () => 0);
    hub.emitSnapshot(1);
    expect(hub.clientCount).toBe(1);
    expect(healthy.write).toHaveBeenLastCalledWith('id: 1\nevent: snapshot\ndata: 1\n\n');
    hub.emitSnapshot(1, (previous, next) => previous === next);
    expect(hub.seq).toBe(1);
    expect(healthy.write).toHaveBeenCalledTimes(2);
    hub.heartbeat();
    expect(healthy.write.mock.lastCall?.[0]).toMatch(/^event: heartbeat\ndata: .*"seq":1/);
    expect(broken.write).toHaveBeenCalledTimes(2);
    hub.close();
    expect(healthy.end).toHaveBeenCalledOnce();
    expect(hub.clientCount).toBe(0);
  });

  it('sends a single latest snapshot on resume and rebinds the operator per connection', () => {
    const hub = new SseEventHub<string>();
    const frames: string[] = [];
    for (const state of ['start', 'obsolete', 'recent']) hub.emitSnapshot(state);
    const stop = hub.subscribe({ write(text) { frames.push(text); return true; } }, 1,
      () => 'initial', value => 'alice-' + value);
    expect(frames).toHaveLength(1);
    expect(frames[0]).toContain('alice-recent');
    const other: string[] = [];
    hub.subscribe({ write(text) { other.push(text); return true; } }, 0,
      () => 'initial', value => 'bob-' + value);
    hub.emitSnapshot('new');
    expect(other[0]).toContain('bob-initial');
    expect(other[1]).toContain('bob-new');
    expect(frames[1]).toContain('alice-new');
    stop();
    hub.emitSnapshot('final');
    expect(frames).toHaveLength(2);
  });

  it('keeps only the latest update under backpressure and releases closed clients', () => {
    const hub = new SseEventHub<number>();
    const frames: string[] = [];
    let drain: () => void = () => { throw new Error('Missing drain handler'); };
    const stop = hub.subscribe({
      write(frame) { frames.push(frame); return false; },
      once(_, callback) { drain = callback; },
    }, 100, () => 0);
    for (let n = 1; n <= 100; n++) hub.emitSnapshot(n);
    hub.heartbeat();
    expect(frames).toHaveLength(1);
    drain();
    expect(frames).toHaveLength(2);
    expect(frames[1]).toContain('data: 100\n');
    hub.emitSnapshot(101);
    stop();
    drain();
    expect(frames).toHaveLength(2);
    expect(hub.clientCount).toBe(0);
  });
});

describe('typed incremental delta streams', () => {
  interface TestSnap {
    readonly items: readonly string[];
    readonly privateNote?: string;
  }
  type TestDelta =
    | { readonly kind: 'add'; readonly item: string; readonly isPrivate?: boolean }
    | { readonly kind: 'status'; readonly ok: boolean };

  it('emits typed delta frame on single update instead of full snapshot', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>();
    const frames: string[] = [];
    hub.emitSnapshot({ items: ['a'] });
    hub.subscribe({ write(text) { frames.push(text); return true; } }, 0, () => ({ items: ['a'] }));
    expect(frames).toHaveLength(1);
    expect(frames[0]).toContain('event: snapshot\n');

    hub.emitDelta({ kind: 'add', item: 'b' }, { items: ['a', 'b'] });
    expect(frames).toHaveLength(2);
    expect(frames[1]).toBe('id: 2\nevent: delta\ndata: {"kind":"add","item":"b"}\n\n');
    expect(hub.seq).toBe(2);
  });

  it('replays missed deltas from ring buffer when Last-Event-ID is in range', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>({ ringSize: 4, collapseThreshold: 4 });
    hub.emitSnapshot({ items: ['0'] }); // seq 1
    hub.emitDelta({ kind: 'add', item: '1' }, { items: ['0', '1'] }); // seq 2
    hub.emitDelta({ kind: 'add', item: '2' }, { items: ['0', '1', '2'] }); // seq 3
    hub.emitDelta({ kind: 'add', item: '3' }, { items: ['0', '1', '2', '3'] }); // seq 4

    const frames: string[] = [];
    hub.subscribe({ write(text) { frames.push(text); return true; } }, 2, () => ({ items: [] }));
    expect(frames).toHaveLength(2);
    expect(frames[0]).toBe('id: 3\nevent: delta\ndata: {"kind":"add","item":"2"}\n\n');
    expect(frames[1]).toBe('id: 4\nevent: delta\ndata: {"kind":"add","item":"3"}\n\n');
  });

  it('collapses to snapshot when Last-Event-ID is older than ringSize', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>({ ringSize: 3, collapseThreshold: 10 });
    hub.emitSnapshot({ items: ['0'] }); // seq 1
    for (let i = 1; i <= 5; i++) {
      hub.emitDelta({ kind: 'add', item: String(i) }, { items: ['0', String(i)] });
    }
    // seq is 6, ring holds [4, 5, 6]; lastId=2 is older than ring
    const frames: string[] = [];
    hub.subscribe({ write(text) { frames.push(text); return true; } }, 2, () => ({ items: [] }));
    expect(frames).toHaveLength(1);
    expect(frames[0]).toContain('id: 6\nevent: snapshot\n');
    expect(frames[0]).toContain('"5"');
  });

  it('collapses slow draining client to single snapshot after collapseThreshold', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>({ ringSize: 32, collapseThreshold: 3 });
    const frames: string[] = [];
    let drain: () => void = () => { throw new Error('Missing drain handler'); };
    hub.emitSnapshot({ items: ['0'] });
    hub.subscribe({
      write(frame) { frames.push(frame); return false; },
      once(_, cb) { drain = cb; },
    }, 0, () => ({ items: ['0'] }));
    expect(frames).toHaveLength(1);

    // Queue 4 deltas (> collapseThreshold 3) while client is blocked
    for (let i = 1; i <= 4; i++) {
      hub.emitDelta({ kind: 'add', item: String(i) }, { items: ['0', String(i)] });
    }
    expect(frames).toHaveLength(1);
    drain();
    // Folded into a single snapshot frame instead of 4 deltas
    expect(frames).toHaveLength(2);
    expect(frames[1]).toContain('id: 5\nevent: snapshot\n');
    expect(frames[1]).toContain('"4"');
  });

  it('preserves snapshot-only mode and enforces per-connection projectDelta', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>();
    const snapshotOnlyFrames: string[] = [];
    const projectedFrames: string[] = [];
    hub.emitSnapshot({ items: ['a'], privateNote: 'secret' });

    hub.subscribe(
      { write(t) { snapshotOnlyFrames.push(t); return true; } },
      0,
      () => ({ items: ['a'], privateNote: 'secret' }),
      undefined,
      undefined,
      'snapshot',
    );
    hub.subscribe(
      { write(t) { projectedFrames.push(t); return true; } },
      0,
      () => ({ items: ['a'], privateNote: 'secret' }),
      (snap) => ({ items: snap.items }),
      (delta) => (delta.kind === 'add' && delta.isPrivate ? null : delta),
    );

    hub.emitDelta({ kind: 'add', item: 'dm', isPrivate: true }, { items: ['a'], privateNote: 'dm-secret' });
    expect(snapshotOnlyFrames[1]).toContain('event: snapshot\n');
    // Filtered delta must never leak privateNote or dm
    expect(projectedFrames[1]).not.toContain('dm-secret');
    expect(projectedFrames[1]).not.toContain('"dm"');
    expect(projectedFrames[1]).toContain('id: 2\nevent: snapshot\n');

    hub.emitDelta({ kind: 'add', item: 'public' }, { items: ['a', 'public'], privateNote: 'dm-secret' });
    expect(projectedFrames[2]).toBe('id: 3\nevent: delta\ndata: {"kind":"add","item":"public"}\n\n');
  });

  it('replays missed deltas up to collapseThreshold and folds to snapshot when missed count exceeds threshold', () => {
    const hub = new SseEventHub<TestSnap, TestDelta>({ ringSize: 16, collapseThreshold: 2 });
    hub.emitSnapshot({ items: ['0'] }); // seq 1
    hub.emitDelta({ kind: 'add', item: '1' }, { items: ['0', '1'] }); // seq 2
    hub.emitDelta({ kind: 'add', item: '2' }, { items: ['0', '1', '2'] }); // seq 3
    hub.emitDelta({ kind: 'add', item: '3' }, { items: ['0', '1', '2', '3'] }); // seq 4

    const exactFrames: string[] = [];
    hub.subscribe({ write(t) { exactFrames.push(t); return true; } }, 2, () => ({ items: [] }));
    expect(exactFrames).toHaveLength(2);
    expect(exactFrames[0]).toContain('id: 3\nevent: delta\n');
    expect(exactFrames[1]).toContain('id: 4\nevent: delta\n');

    const foldedFrames: string[] = [];
    hub.subscribe({ write(t) { foldedFrames.push(t); return true; } }, 1, () => ({ items: [] }));
    expect(foldedFrames).toHaveLength(1);
    expect(foldedFrames[0]).toContain('id: 4\nevent: snapshot\n');
  });
});
