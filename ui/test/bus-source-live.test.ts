// @vitest-environment node
import { EventEmitter } from 'node:events';
import { PassThrough } from 'node:stream';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { CliBusSource, HybridBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import { BoundedLines } from '../server/lines';

const { mockSpawn } = vi.hoisted(() => ({ mockSpawn: vi.fn<() => TestProcess>() }));
vi.mock('node:child_process', async importOriginal => ({
  ...await importOriginal<typeof import('node:child_process')>(),
  spawn: mockSpawn,
}));

interface Request {
  readonly id?: number;
  readonly method: string;
  readonly params: { readonly name?: string; readonly requestId?: number };
}

/** A deterministic stdio transport. No executable or bus is used. */
class TestProcess extends EventEmitter {
  readonly stdin = new PassThrough();
  readonly stdout = new PassThrough();
  readonly stderr = new PassThrough();
  readonly requests: Request[] = [];
  readonly exitCode = null;
  killed = false;

  constructor(fail = false) {
    super();
    this.stdin.on('data', (chunk: Buffer) => {
      const request: Request = JSON.parse(chunk.toString('utf8'));
      this.requests.push(request);
      if (request.method === 'initialize' && fail) {
        this.stdout.write(JSON.stringify({ id: request.id, error: { message: 'Unavailable' } }) + '\n');
      } else if (request.method === 'initialize' || request.method === 'resources/subscribe') {
        this.stdout.write(JSON.stringify({ id: request.id, result: {} }) + '\n');
      }
    });
  }

  reply(): void {
    const request = this.requests.at(-1);
    expect(request?.method).toBe('tools/call');
    this.stdout.write(JSON.stringify({ id: request?.id, result: { content: [{ text: '[1]' }] } }) + '\n');
  }

  kill(): void {
    this.killed = true;
  }
}

describe('bridge source recovery', () => {
  const config = loadConfig({});
  beforeEach(() => {
    vi.useFakeTimers();
    vi.spyOn(CliBusSource.prototype, 'runCli').mockRejectedValue(new Error('Unexpected CLI fallback'));
  });
  afterEach(() => {
    mockSpawn.mockReset();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  it('requests a bounded latest inbox through the CLI fallback', async () => {
    const cli = new CliBusSource(config);
    const command = vi.mocked(cli.runCli).mockResolvedValue([]);
    await cli.callTool('inbox', { all: true, peek: true, latest: true, limit: 250 });
    expect(command).toHaveBeenCalledWith(['inbox', '--all', '--peek', '--latest', '--limit', '250'], expect.anything());
    await cli.callTool('status', { no_register: true, transport_only: true });
    expect(command).toHaveBeenCalledWith(['status', '--no-register', '--transport-only'], expect.anything());
  });

  it('recovers after a failed handshake, restores subscriptions and ignores the old process exiting late', async () => {
    const old = new TestProcess(true);
    const current = new TestProcess();
    mockSpawn.mockReturnValueOnce(old).mockReturnValue(current);
    const source = new HybridBusSource(config);
    await source.start();
    try {
      expect(source.kind).toBe('cli');
      expect(old.killed).toBe(true);
      await vi.advanceTimersByTimeAsync(2100);
      expect(source.kind).toBe('mcp');
      expect(current.requests.filter(request => request.method === 'resources/subscribe')).toHaveLength(4);
      const result = source.callTool('status');
      await vi.advanceTimersByTimeAsync(1);
      old.emit('exit');
      current.reply();
      await expect(result).resolves.toEqual([1]);
    } finally {
      await source.stop();
    }
    await vi.advanceTimersByTimeAsync(10000);
    expect(mockSpawn).toHaveBeenCalledTimes(2);
  });

  it('accepts slow inbox reads and cancels a timed-out request without a second subprocess', async () => {
    const child = new TestProcess();
    mockSpawn.mockReturnValue(child);
    const cli = vi.mocked(CliBusSource.prototype.runCli);
    const source = new HybridBusSource(config);
    await source.start();
    try {
      const inbox = source.callTool('inbox');
      await vi.advanceTimersByTimeAsync(18050);
      child.reply();
      await expect(inbox).resolves.toEqual([1]);
      const stalled = expect(source.callTool('inbox')).rejects.toThrow('timed out');
      await vi.advanceTimersByTimeAsync(1);
      const slowId = child.requests.at(-1)?.id;
      const status = source.callTool('status');
      await vi.advanceTimersByTimeAsync(1);
      child.reply();
      await expect(status).resolves.toEqual([1]);
      await vi.advanceTimersByTimeAsync(30100);
      await stalled;
      expect(child.requests.at(-1)).toMatchObject({
        method: 'notifications/cancelled', params: { requestId: slowId },
      });
      const pending = expect(source.callTool('status')).rejects.toThrow('stopped');
      await vi.advanceTimersByTimeAsync(1);
      await source.stop();
      await pending;
      expect(cli).not.toHaveBeenCalled();
    } finally {
      await source.stop();
    }
  });

  it('replaces a completely unresponsive process after the inbox deadline', async () => {
    const old = new TestProcess();
    const current = new TestProcess();
    mockSpawn.mockReturnValueOnce(old).mockReturnValue(current);
    const source = new HybridBusSource(config);
    await source.start();
    try {
      const stalled = expect(source.callTool('inbox')).rejects.toThrow('timed out');
      await vi.advanceTimersByTimeAsync(30100);
      await stalled;
      expect(old.killed).toBe(true);
      expect(source.kind).toBe('cli');
      await vi.advanceTimersByTimeAsync(2100);
      expect(source.kind).toBe('mcp');
      expect(mockSpawn).toHaveBeenCalledTimes(2);
    } finally {
      await source.stop();
    }
  });

  it('limits parallel CLI reads and rejects queued reads on shutdown', async () => {
    const source = new CliBusSource(config);
    let release = (): void => {};
    const gate = new Promise<void>(resolve => { release = resolve; });
    const cli = vi.mocked(source.runCli).mockImplementation(async () => { await gate; return []; });
    const results = Promise.allSettled(Array.from({ length: 20 }, () => source.callTool('inbox')));
    expect(cli).toHaveBeenCalledTimes(4);
    expect(cli.mock.calls[0]?.[1]?.timeoutMs).toBe(30000);
    await source.stop();
    release();
    expect((await results).filter(result => result.status === 'rejected')).toHaveLength(16);
    expect(cli).toHaveBeenCalledTimes(4);
  });

  it('drops an oversized partial record through its newline and preserves split UTF-8', () => {
    const lines = new BoundedLines(6);
    const rows: string[] = [];
    const consume = (line: string): void => { rows.push(line); };
    lines.push(Buffer.from('123456'), consume);
    lines.push(Buffer.from('7'), consume);
    lines.push(Buffer.from('suffix\nhello\n'), consume);
    const bytes = Buffer.from('café\n');
    lines.push(bytes.subarray(0, 4), consume);
    lines.push(bytes.subarray(4), consume);
    expect(rows).toEqual(['hello', 'café']);
  });
});
