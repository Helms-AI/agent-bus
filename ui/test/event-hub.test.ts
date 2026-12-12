import { describe, expect, it } from 'vitest';
import { SseEventHub } from '../server/event-hub.js';

describe('complete snapshot streams', () => {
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
