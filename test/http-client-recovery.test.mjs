import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createServer } from 'node:http';
import { test } from 'node:test';
import { HttpClient } from '../lib/net/http-client.mjs';

test('HTTP retries a dropped response and leaves a redirect for its caller to handle', async () => {
  let attempts = 0;
  let redirected = 0;
  const server = createServer((request, response) => {
    if (request.url === '/other') {
      redirected += 1;
      response.end('unexpected redirect');
      return;
    }
    attempts += 1;
    if (attempts === 1) {
      response.writeHead(200, { 'Content-Type': 'text/plain', 'Content-Length': '42' });
      response.flushHeaders();
      response.write('incomplete');
      setImmediate(() => response.destroy());
      return;
    }
    response.writeHead(307, { Location: '/other' });
    response.end('ask caller');
  });
  server.listen(0, '127.0.0.1');
  await once(server, 'listening');
  try {
    const address = server.address();
    assert(address && typeof address === 'object');
    const url = 'http://127.0.0.1:' + address.port;
    const waits = [];
    const client = new HttpClient({
      maxRetries: 1,
      baseBackoffMs: 10,
      /** @param {number} ms */
      sleepFn(ms) { waits.push(ms); },
    });
    await assert.rejects(client.request(url), { code: 'invalid_url' });
    const result = await client.request(url, { allowHttp: true });
    assert.equal(result.status, 307);
    assert.equal(result.headers.location, '/other');
    assert.equal(result.body, 'ask caller');
    assert.deepEqual(waits, [10]);
    assert.equal(attempts, 2);
    assert.equal(redirected, 0);
  } finally {
    await new Promise(resolve => server.close(() => resolve(undefined)));
  }
});
