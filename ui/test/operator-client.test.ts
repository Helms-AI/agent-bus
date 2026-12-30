// @vitest-environment node
import { afterEach, describe, expect, it, vi } from 'vitest';
import {
  OperatorClient,
  OperatorToolError,
  UnsupportedTool,
  type OperatorTransport,
  type OperatorTransportObserver,
} from '../server/operator-client';

interface RequestFrame {
  readonly id?: number;
  readonly method: string;
  readonly params: { readonly uri?: string };
}

interface SubscriptionFailure {
  readonly code: number;
  readonly message: string;
}

class TestTransport implements OperatorTransport {
  readonly failedSubscriptions = new Map<string, SubscriptionFailure | 'timeout'>();
  readonly requests: RequestFrame[] = [];
  readonly replies = new Map<string, unknown>();
  readonly errors = new Map<string, string>();
  closed = false;
  invalidResource = false;
  partialFailure = false;

  constructor(private readonly observer: OperatorTransportObserver) {}

  send(line: string): void {
    const request = JSON.parse(line) as RequestFrame;
    this.requests.push(request);
    if (request.id === undefined) return;
    if (request.method === 'resources/subscribe' && request.params.uri !== undefined) {
      const failure = this.failedSubscriptions.get(request.params.uri);
      if (failure) {
        if (failure !== 'timeout') this.observer.onLine(JSON.stringify({ id: request.id, error: failure }));
        return;
      }
    }
    const message = this.errors.get(request.method);
    if (message !== undefined) {
      this.observer.onLine(JSON.stringify({ id: request.id, error: { message } }));
      return;
    }
    if (this.replies.has(request.method)) {
      this.observer.onLine(JSON.stringify({ id: request.id, result: this.replies.get(request.method) }));
      return;
    }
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

  line(value: string): void {
    this.observer.onLine(value);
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

interface SubscriptionFixture {
  readonly client: OperatorClient;
  readonly servers: TestTransport[];
  readonly first: TestTransport;
}

function subscriptions(resources: readonly string[], setup: (server: TestTransport) => void): SubscriptionFixture {
  const servers: TestTransport[] = [];
  const client = new OperatorClient({
    resources,
    connect(observer) {
      const server = new TestTransport(observer);
      servers.push(server);
      setup(server);
      return server;
    },
  });
  return {
    client,
    servers,
    get first(): TestTransport {
      const server = servers[0];
      if (!server) throw new Error('Transport missing');
      return server;
    },
  };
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

  it('restores only missing subscriptions, invalidates once and never replays a write', async () => {
    vi.useFakeTimers();
    const members = 'agent-bus://operator/room-membership';
    const updated = vi.fn();
    const changed = vi.fn();
    const fixture = subscriptions([members, inbox, members], server => {
      server.failedSubscriptions.set(inbox, { code: -32603, message: 'Temporary outage' });
    });
    const { client } = fixture;
    client.onResourceUpdated(updated);
    client.onConnectionChanged(changed);
    try {
      await client.start();
      const server = fixture.first;
      await client.callTool('send');
      expect(client.subscribedResources).toEqual([members]);
      server.failedSubscriptions.clear();
      await vi.advanceTimersByTimeAsync(1000);
      expect(client.subscribedResources).toEqual([members, inbox]);
      expect(updated).toHaveBeenCalledExactlyOnceWith(inbox);
      expect(changed.mock.calls).toEqual([[true]]);
      await vi.advanceTimersByTimeAsync(120_000);
      expect(fixture.servers).toHaveLength(1);
      expect(server.requests.filter(r => r.method === 'tools/call')).toHaveLength(1);
      expect(server.requests.filter(r => r.method === 'resources/subscribe').map(r => r.params.uri))
        .toEqual([members, inbox, inbox]);
    } finally {
      await client.stop();
    }
  });

  it('backs off transient failures, bounds retries and leaves unsupported resources alone', async () => {
    vi.useFakeTimers();
    const transient = { code: -32603, message: 'Authority unavailable' };
    const unsupported = 'agent-bus://unsupported';
    const unknown = 'agent-bus://unknown';
    const fixture = subscriptions([inbox, unsupported, unknown], server => {
      server.failedSubscriptions.set(inbox, transient);
      server.failedSubscriptions.set(unsupported, { code: -32603, message: 'resource does not support subscription' });
      server.failedSubscriptions.set(unknown, { code: -32002, message: 'Unknown Agent Bus resource' });
    });
    const { client } = fixture;
    try {
      await client.start();
      const server = fixture.first;
      const requests = (): number => server.requests.filter(r => r.params.uri === inbox).length;
      await vi.advanceTimersByTimeAsync(999);
      expect(requests()).toBe(1);
      await vi.advanceTimersByTimeAsync(2000);
      expect(requests()).toBe(2);
      await vi.advanceTimersByTimeAsync(1);
      expect(requests()).toBe(3);
      await vi.advanceTimersByTimeAsync(120_000);
      expect(requests()).toBe(7);
      expect(server.requests.filter(r => r.params.uri === unknown || r.params.uri === unsupported)).toHaveLength(2);
      expect(client.subscribedResources).toEqual([]);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      await client.stop();
    }
  });

  it('skips push when the server explicitly disables subscriptions', async () => {
    vi.useFakeTimers();
    const fixture = subscriptions([inbox], server => {
      server.replies.set('initialize', { capabilities: { resources: { subscribe: false } } });
    });
    const { client } = fixture;
    try {
      await client.start();
      await vi.advanceTimersByTimeAsync(120_000);
      expect(client.connected).toBe(true);
      expect(client.subscribedResources).toEqual([]);
      expect(fixture.first.requests.map(r => r.method))
        .toEqual(['initialize', 'notifications/initialized']);
    } finally {
      await client.stop();
    }
  });

  it('ignores late subscription replies and cancels pending retries on stop', async () => {
    vi.useFakeTimers();
    const updated = vi.fn();
    const fixture = subscriptions([inbox], server => {
      server.failedSubscriptions.set(inbox, 'timeout');
    });
    const { client } = fixture;
    client.onResourceUpdated(updated);
    try {
      const ready = client.start();
      await vi.advanceTimersByTimeAsync(5000);
      await ready;
      const server = fixture.first;
      const first = server.requests.at(-1)?.id;
      await vi.advanceTimersByTimeAsync(1000);
      const retry = server.requests.at(-1)?.id;
      expect(retry).not.toBe(first);
      server.line(JSON.stringify({ id: first, result: {} }));
      expect(client.subscribedResources).toEqual([]);
      await client.stop();
      server.line(JSON.stringify({ id: retry, result: {} }));
      await vi.advanceTimersByTimeAsync(120_000);
      expect(updated).not.toHaveBeenCalled();
      expect(client.subscribedResources).toEqual([]);
      expect(fixture.servers).toHaveLength(1);
      expect(vi.getTimerCount()).toBe(0);
    } finally {
      await client.stop();
    }
  });

  it('validates discovered tools and leaves an unsupported subscription out of the active set', async () => {
    let server: TestTransport | undefined;
    const client = new OperatorClient({
      resources: [inbox],
      connect(observer) {
        server = new TestTransport(observer);
        server.errors.set('resources/subscribe', 'Unavailable');
        return server;
      },
    });

    try {
      await client.start();
      if (!server) throw new Error('Transport missing');
      expect(client.connected).toBe(true);
      expect(client.subscribedResources).toEqual([]);
      const valid = [
        { name: 'room_list', description: 'List rooms', inputSchema: { type: 'object' } },
        { name: 'status', inputSchema: {} },
      ];
      server.replies.set('tools/list', { tools: valid });
      await expect(client.listTools()).resolves.toEqual(valid);
      for (const malformed of [null, {}, { tools: 1 }]) {
        server.replies.set('tools/list', malformed);
        await expect(client.listTools()).rejects.toThrow('Invalid MCP tool catalog');
      }
      for (const malformed of [null, {}, { name: 1 }, { name: 'tool' }, { name: 'tool', inputSchema: 1 }]) {
        server.replies.set('tools/list', { tools: [malformed] });
        await expect(client.listTools()).rejects.toThrow('Invalid MCP tool descriptor');
      }
      server.replies.set('resources/read', { contents: false });
      await expect(client.readResource(inbox)).rejects.toThrow('Invalid MCP resource response');
      server.errors.set('tools/call', 'Unknown tool');
      await expect(client.callTool('obsolete')).rejects.toBeInstanceOf(UnsupportedTool);
    } finally {
      await client.stop();
    }
    await expect(client.listTools()).rejects.toThrow('stopped');
  });

  it('isolates malformed frames and throwing subscribers from other consumers', async () => {
    let server: TestTransport | undefined;
    const client = new OperatorClient({
      resources: [inbox],
      connect(observer) {
        server = new TestTransport(observer);
        return server;
      },
    });
    const received = vi.fn();
    const connection = vi.fn();
    client.onConnectionChanged(() => { throw new Error('connection listener fault'); });
    const offConnection = client.onConnectionChanged(connection);
    client.onResourceUpdated(() => { throw new Error('resource listener fault'); });
    const offResource = client.onResourceUpdated(received);
    try {
      await client.start();
      if (!server) throw new Error('Transport missing');
      for (const line of ['{', 'null', 'false', '{"id":10000,"result":{}}',
        '{"method":"notifications/resources/updated","params":{"uri":true}}']) {
        server.line(line);
      }
      expect(received).not.toHaveBeenCalled();
      server.notify(inbox);
      expect(received).toHaveBeenCalledExactlyOnceWith(inbox);
      expect(connection).toHaveBeenCalledExactlyOnceWith(true);
      offConnection();
      offResource();
      server.notify(inbox);
      expect(received).toHaveBeenCalledTimes(1);
    } finally {
      await client.stop();
    }
    expect(connection).toHaveBeenCalledTimes(1);
  });

});
