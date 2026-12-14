// @vitest-environment node
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  OperatorClient,
  OperatorToolError,
  type OperatorTransport,
  type OperatorTransportObserver,
} from '../server/operator-client';

interface RequestFrame {
  readonly id?: number;
  readonly method: string;
  readonly params: { readonly uri?: string };
}

class TestTransport implements OperatorTransport {
  readonly requests: RequestFrame[] = [];
  closed = false;
  invalidResource = false;
  partialFailure = false;

  constructor(private readonly observer: OperatorTransportObserver) {}

  send(line: string): void {
    const request = JSON.parse(line) as RequestFrame;
    this.requests.push(request);
    if (request.id === undefined) return;
    const result = request.method === 'resources/read'
      ? { contents: [{
        uri: this.invalidResource ? 'agent-bus://unexpected' : request.params.uri,
        mimeType: 'application/json',
        text: '{"unread":2}',
      }] }
      : request.method === 'tools/call' && this.partialFailure
        ? { isError: true, content: [{ text: JSON.stringify({
          delivered: [{ adapter: 'local' }], failed: [{ adapter: 'nats' }],
        }) }] }
        : {};
    this.observer.onLine(JSON.stringify({ id: request.id, result }));
  }

  notify(uri: string): void {
    this.observer.onLine(JSON.stringify({ method: 'notifications/resources/updated', params: { uri } }));
  }

  disconnect(): void {
    this.observer.onClose(new Error('connection lost'));
  }

  close(): void {
    this.closed = true;
  }
}

describe('host-injected operator SDK', () => {
  const inbox = 'agent-bus://inbox/unread';

  afterEach(() => vi.useRealTimers());

  it('resubscribes after reconnect and validates resource replies against the requested URI', async () => {
    vi.useFakeTimers();
    const transports: TestTransport[] = [];
    const client = new OperatorClient({
      resources: [inbox],
      connect(observer) {
        const transport = new TestTransport(observer);
        transports.push(transport);
        return transport;
      },
    });
    const connectionChanged = vi.fn();
    const updated = vi.fn();
    client.onConnectionChanged(connectionChanged);
    client.onResourceUpdated(updated);

    try {
      await client.start();
      const first = transports[0];
      if (!first) throw new Error('First transport missing');
      expect(first.requests.map(frame => frame.method)).toEqual([
        'initialize', 'notifications/initialized', 'resources/subscribe',
      ]);
      expect(client.subscribedResources).toEqual([inbox]);
      first.partialFailure = true;
      const routeError = await client.callTool('send').catch((error: unknown) => error);
      expect(routeError).toBeInstanceOf(OperatorToolError);
      expect(routeError).toHaveProperty('result', {
        delivered: [{ adapter: 'local' }], failed: [{ adapter: 'nats' }],
      });
      first.notify(inbox);
      expect(updated).toHaveBeenCalledExactlyOnceWith(inbox);
      await expect(client.readResource(inbox)).resolves.toEqual({
        contents: [{ uri: inbox, mimeType: 'application/json', text: '{"unread":2}' }],
      });
      first.invalidResource = true;
      await expect(client.readResource(inbox)).rejects.toThrow('Invalid MCP resource content');

      first.disconnect();
      expect(first.closed).toBe(true);
      expect(client.subscribedResources).toEqual([]);
      await vi.advanceTimersByTimeAsync(2000);
      const second = transports[1];
      if (!second) throw new Error('Replacement transport missing');
      expect(second.requests.at(-1)).toMatchObject({
        method: 'resources/subscribe', params: { uri: inbox },
      });
      first.notify(inbox);
      second.notify(inbox);
      expect(updated).toHaveBeenCalledTimes(2);
      expect(connectionChanged.mock.calls).toEqual([[true], [false], [true]]);
    } finally {
      await client.stop();
    }
    await vi.advanceTimersByTimeAsync(5000);
    expect(transports).toHaveLength(2);
  });
});
