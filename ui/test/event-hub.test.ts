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
