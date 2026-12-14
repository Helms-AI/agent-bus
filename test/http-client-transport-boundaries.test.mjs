import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { test } from 'node:test';
import { HttpClient, isLoopbackIp, isPrivateIp } from '../lib/net/http-client.mjs';

/** @typedef {{ origin: string, close: () => Promise<void> }} LoopbackServer */

/** @param {import('node:http').RequestListener} handler @returns {Promise<LoopbackServer>} */
async function local(handler) {
  const server = createServer(handler);
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  const address = server.address();
  assert(address && typeof address === 'object');
  return {
    origin: 'http://127.0.0.1:' + address.port,
    async close() {
      await new Promise(resolve => server.close(() => resolve(undefined)));
    },
  };
}

test('HTTP retry policy handles date Retry-After, falls back on invalid headers and never retries a client error', async () => {
  let calls = 0;
  const server = await local((_request, response) => {
    calls += 1;
    if (calls === 1) {
      response.writeHead(429, { 'Retry-After': new Date(Date.now() + 5_000).toUTCString() });
    } else if (calls === 2) {
      response.writeHead(429, { 'Retry-After': 'invalid fixture value' });
    } else {
      response.writeHead(422);
    }
    response.end('fixture response');
  });
  try {
    /** @type {number[]} */
    const delays = [];
    const client = new HttpClient({
      allowHttp: true, baseBackoffMs: 40, maxRetries: 3,
      sleepFn: ms => delays.push(ms),
    });
    const result = await client.request(server.origin);
    assert.equal(result.status, 422);
    assert.equal(result.ok, false);
    assert.equal(calls, 3);
    assert.equal(delays.length, 2);
    assert(delays[0] >= 0 && delays[0] <= 5_000);
    assert.equal(delays[1], 80);
  } finally {
    await server.close();
  }
});

test('HTTP async lookup handles accepted loopback addresses and refuses empty or invalid answers before dispatch', async () => {
  let calls = 0;
  const server = await local((_request, response) => {
    calls += 1;
    response.setHeader('Connection', 'close');

    response.end('fixture');
  });
  try {
    const url = server.origin.replace('127.0.0.1', 'fixture.localhost');
    const lookup = new HttpClient({
      allowHttp: true, maxRetries: 0,
      async lookup(host, opts) {
        assert.equal(host, 'fixture.localhost');
        assert.equal(opts.all, true);
        return '127.0.0.1';
      },
    });
    assert.equal((await lookup.request(url)).body, 'fixture');

    const emptyLookup = new HttpClient({ allowHttp: true, maxRetries: 0, async lookup() { return []; } });
    await assert.rejects(emptyLookup.request(url), { code: 'http_error', message: /no addresses/ });
    const invalidLookup = new HttpClient({
      allowHttp: true, maxRetries: 0,
      async lookup() { return [{ address: 'invalid fixture address', family: 4 }]; },
    });
    await assert.rejects(invalidLookup.request(url), { code: 'ssrf_blocked', message: /invalid IP address/ });
    const failedLookup = new HttpClient({
      allowHttp: true, maxRetries: 0,
      async lookup() { throw new Error('fixture resolver failure'); },
    });
    await assert.rejects(failedLookup.request(url), { code: 'http_error', message: /resolver failure/ });
    assert.equal(calls, 1);
  } finally {
    await server.close();
  }
});

test('HTTP request preserves explicit header overrides and reports JSON errors before or after dispatch', async () => {
  let calls = 0;
  const server = await local((request, response) => {
    calls += 1;
    const body = [];
    request.on('data', chunk => body.push(chunk));
    request.on('end', () => {
      assert.equal(request.method, 'PATCH');
      assert.equal(request.headers['user-agent'], 'fixture agent');
      assert.equal(request.headers['x-review'], 'override');
      assert.equal(request.headers['content-length'], '3');
      assert.deepEqual(Buffer.concat(body), Buffer.from([1, 2, 3]));
      response.end('invalid-json');
    });
  });
  try {
    const client = new HttpClient({ allowHttp: true, defaultHeaders: { 'X-Review': 'original', Ignored: null } });
    const response = await client.request(server.origin, {
      method: 'patch',
      headers: { 'x-review': 'override', 'content-length': 3, 'user-agent': 'fixture agent' },
      body: new Uint8Array([1, 2, 3]),
    });
    assert.throws(() => response.json(), { code: 'invalid_json' });
    await assert.rejects(client.request(server.origin, { body: { unsupported: true } }), { code: 'bad_request' });
    const circular = { self: null };
    circular.self = circular;
    await assert.rejects(client.postJson(server.origin, circular), { code: 'bad_request', message: /serialize JSON/ });
    assert.equal(calls, 1);
  } finally {
    await server.close();
  }
});

test('HTTP abort during built-in backoff cancels dispatch of the next attempt', async () => {
  let calls = 0;
  const controller = new AbortController();
  let timer;
  const server = await local((_request, response) => {
    calls += 1;
    response.writeHead(503);
    response.end('unavailable', () => { timer = setTimeout(() => controller.abort(), 20); });
  });
  try {
    const client = new HttpClient({ allowHttp: true, baseBackoffMs: 1_000 });
    await assert.rejects(client.request(server.origin, { signal: controller.signal }), { code: 'aborted' });
    assert.equal(calls, 1);
  } finally {
    clearTimeout(timer);
    await server.close();
  }
});

test('HTTP validation handles translated addresses and rejects invalid resource limits', () => {
  assert.equal(isLoopbackIp('::ffff:127.0.0.2'), true);
  assert.equal(isLoopbackIp('::ffff:192.0.2.1'), false);
  assert.equal(isLoopbackIp('::1'), true);
  assert.equal(isPrivateIp('0:0:0:0:ffff:0:a00:1'), true);
  assert.equal(isPrivateIp('64:ff9b::a00:1'), true);
  assert.equal(isPrivateIp('fec0::1'), true);
  assert.equal(isPrivateIp('definitely not an address'), false);
  for (const config of [{ timeoutMs: 0 }, { maxResponseBytes: 0 }, { maxRetries: -1 }, { baseBackoffMs: -1 }]) {
    assert.throws(() => new HttpClient(config), { code: 'bad_config' });
  }
});
