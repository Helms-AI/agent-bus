// @vitest-environment node
import { appendFileSync, mkdirSync, mkdtempSync, renameSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { WiretapTailer, type WiretapEvent } from '../server/wiretap.js';

function row(seq: number): string {
  return JSON.stringify({ seq, kind: 'post', envelope: { id: String(seq), body: 'Café' } }) + '\n';
}

describe('console read-only wiretap', () => {
  let dir: string;
  let file: string;
  let log: WiretapTailer;

  beforeEach(() => {
    dir = mkdtempSync(join(tmpdir(), 'wiretap-'));
    file = join(dir, 'stream.ndjson');
    log = new WiretapTailer(file);
  });
  afterEach(() => rmSync(dir, { recursive: true, force: true }));

  it('keeps partial UTF-8 across writes and ignores replayed rows after rotation', () => {
    const bytes = Buffer.from(row(1));
    const split = bytes.indexOf('é') + 1;
    writeFileSync(file, bytes.subarray(0, split));
    expect(log.poll()).toEqual([]);
    appendFileSync(file, bytes.subarray(split));
    expect(log.poll()).toMatchObject([{ seq: 1, envelope: { body: 'Café' } }]);
    renameSync(file, join(dir, 'old'));
    expect(log.poll()).toEqual([]);
    writeFileSync(file, row(1) + row(2));
    expect(log.poll().map(event => event.seq)).toEqual([2]);
  });

  it('wakes on a file change before the polling fallback and cancels on shutdown', async () => {
    const events: WiretapEvent[] = [];
    const changed = vi.fn(() => { events.push(...log.poll()); });
    const stop = log.follow(changed, 60_000);
    try {
      await vi.waitFor(() => expect(changed).toHaveBeenCalled());
      writeFileSync(file, row(1));
      appendFileSync(file, row(2));
      await vi.waitFor(() => expect(events.map(event => event.seq)).toEqual([1, 2]));
    } finally {
      stop();
    }
    changed.mockClear();
    appendFileSync(file, row(3));
    await new Promise(resolve => setTimeout(resolve, 60));
    expect(changed).not.toHaveBeenCalled();
  });

  it('drains a large file in chunks and keeps polling when watching is unavailable', async () => {
    const events: WiretapEvent[] = [];
    const path = join(dir, 'later', 'log');
    const late = new WiretapTailer(path);
    const changed = vi.fn(() => { events.push(...late.poll()); });
    const stop = late.follow(changed, 100);
    try {
      await vi.waitFor(() => expect(changed).toHaveBeenCalled());
      mkdirSync(join(dir, 'later'));
      writeFileSync(path, row(1) + '\n'.repeat(1024 * 1024) + row(2));
      await vi.waitFor(() => expect(events.map(event => event.seq)).toEqual([1, 2]));
      expect(changed.mock.calls.length).toBeGreaterThanOrEqual(3);
    } finally {
      stop();
    }
  });
});
