// @vitest-environment node
import { afterEach, describe, expect, it, vi } from 'vitest';
import { CliBusSource, HybridBusSource, McpBusSource } from '../server/bus-source';
import { loadConfig } from '../server/config';
import {
  OperatorClient, UnsupportedTool, unwrapMcpToolResult,
  type OperatorTransportObserver,
} from '../server/operator-client';

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

describe('Console read scheduling', () => {
  it('shares four CLI slots and rejects queued reads on stop without starting them', async () => {
    const source = new CliBusSource(loadConfig({}));
    const finish: Array<() => void> = [];
    const run = vi.spyOn(source, 'runCli').mockImplementation(async () => {
      await new Promise<void>(done => { finish.push(done); });
      return 'complete';
    });
    const active = ['doctor', 'extension_logs', 'room_members', 'status'].map(name => source.callTool(name));
    const next = source.callTool('requests');
    const last = source.callTool('timeouts');
    expect(run).toHaveBeenCalledTimes(4);
    expect(run.mock.calls.slice(0, 3).map(call => call[0])).toEqual([
      ['doctor'], ['extension', 'logs', ''], ['room', 'members', ''],
    ]);
    finish.shift()!();
    await active[0];
    expect(run).toHaveBeenCalledTimes(5);
    expect(run.mock.calls[4]?.[0]).toEqual(['requests']);
    const rejected = expect(last).rejects.toThrow('CLI source stopped');
    await source.stop();
    await rejected;
    finish.splice(0).forEach(done => done());
    await expect(Promise.all([...active, next])).resolves.toEqual(Array(5).fill('complete'));
    expect(run).toHaveBeenCalledTimes(5);
  });

  it('uses CLI for supported fallback reads and never repeats supervisor or failed reads', async () => {
    const source = new HybridBusSource(loadConfig({}));
    const connected = vi.spyOn(McpBusSource.prototype, 'connected', 'get').mockReturnValue(true);
    const mcp = vi.spyOn(McpBusSource.prototype, 'callTool').mockRejectedValue(new UnsupportedTool('Unknown tool'));
    const cli = vi.spyOn(CliBusSource.prototype, 'callTool').mockResolvedValue(['local']);
    const run = vi.spyOn(CliBusSource.prototype, 'runCli').mockResolvedValue('ready');
    try {
      await expect(source.callTool('room_list')).resolves.toEqual(['local']);
      await expect(source.callTool('extension_supervisor_status')).rejects.toThrow('Unknown tool');
      await expect(source.callTool('unknown')).rejects.toThrow('Unknown tool');
      mcp.mockRejectedValueOnce(new Error('unavailable'));
      await expect(source.callTool('room_list')).rejects.toThrow('unavailable');
      expect(cli).toHaveBeenCalledTimes(1);
      connected.mockReturnValue(false);
      await expect(source.callTool('inbox', { peek: true })).resolves.toEqual(['local']);
      expect(cli).toHaveBeenLastCalledWith('inbox', { peek: true });
      expect(mcp).toHaveBeenCalledTimes(4);
      await expect(source.runCli(['status'])).resolves.toEqual('ready');
      expect(run).toHaveBeenCalledWith(['status'], undefined);
    } finally {
      await source.stop();
    }
  });
});

describe('operator transport lifecycle', () => {
  it.each(['initialize', 'first subscription', 'last subscription'])('rejects startup if closed at %s', async stage => {
    vi.useFakeTimers();
    let subscriptions = 0;
    const client = new OperatorClient({
      resources: ['first', 'second'],
      connect: observer => ({
        send(line: string): void {
          const frame: unknown = JSON.parse(line);
          if (!frame || typeof frame !== 'object' || !('id' in frame) || !('method' in frame)) return;
          observer.onLine(JSON.stringify({ id: frame.id, result: {} }));
          if (frame.method === 'resources/subscribe') subscriptions++;
          if (subscriptions === ['initialize', 'first subscription', 'last subscription'].indexOf(stage)) {
            observer.onClose(new Error('closed'));
          }
        },
        close(): void {},
      }),
    });
    try {
      await expect(client.start()).rejects.toThrow('MCP session closed');
      expect(client.connected).toBe(false);
      expect(client.subscribedResources).toEqual([]);
    } finally {
      await client.stop();
    }
    expect(vi.getTimerCount()).toBe(0);
  });

  it('cleans up failed sends and handles a default RPC failure on the next request', async () => {
    vi.useFakeTimers();
    let failed = false;
    const client = new OperatorClient({
      resources: [],
      connect: (observer: OperatorTransportObserver) => ({
        send(line: string): void {
          const frame: unknown = JSON.parse(line);
          if (!frame || typeof frame !== 'object' || !('id' in frame) || !('method' in frame)) return;
          if (frame.method === 'initialize') {
            observer.onLine(JSON.stringify({ id: frame.id, result: {} }));
          } else if (!failed) {
            failed = true;
            throw new Error('pipe offline');
          } else {
            observer.onLine(JSON.stringify({ id: frame.id, error: {} }));
          }
        },
        close(): void {},
      }),
    });
    try {
      await client.start();
      await expect(client.listTools()).rejects.toThrow('pipe offline');
      await expect(client.listTools()).rejects.toThrow('MCP error');
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      await client.stop();
    }
  });

  it('preserves plain text, structured messages and empty results from tools', () => {
    expect(unwrapMcpToolResult('status', { content: [{ type: 'image' }] })).toEqual({});
    expect(unwrapMcpToolResult('status', { content: [{ text: 'ready' }] })).toBe('ready');
    expect(() => unwrapMcpToolResult('status', {
      isError: true, content: [{ text: JSON.stringify({ message: 'paused' }) }],
    })).toThrow('paused');
    expect(() => unwrapMcpToolResult('status', {
      isError: true, content: [{ text: JSON.stringify({ reason: 'failed' }) }],
    })).toThrow('failed');
  });
});

it('removes hybrid resource subscribers and preserves timeout options for delegated CLI work', async () => {
  const config = loadConfig({});
  const cli = new CliBusSource(config);
  const mcp = new McpBusSource(config, cli);
  const hybrid = new HybridBusSource(config);
  const unsubscribe = vi.fn<() => void>();
  const subscribe = vi.spyOn(McpBusSource.prototype, 'onResourceUpdated').mockReturnValue(unsubscribe);
  const command = vi.spyOn(cli, 'runCli').mockResolvedValue('ready');
  const receive = vi.fn<(uri: string) => void>();
  try {
    const stop = hybrid.onResourceUpdated(receive);
    expect(subscribe).toHaveBeenCalledWith(receive);
    stop();
    expect(unsubscribe).toHaveBeenCalledTimes(1);
    await expect(mcp.runCli(['status'], { timeoutMs: 500 })).resolves.toBe('ready');
    expect(command).toHaveBeenCalledWith(['status'], { timeoutMs: 500 });
  } finally {
    await Promise.all([cli.stop(), mcp.stop(), hybrid.stop()]);
  }
});
