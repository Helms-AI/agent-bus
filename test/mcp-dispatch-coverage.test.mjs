import assert from 'node:assert/strict';
import childProcess from 'node:child_process';
import { EventEmitter } from 'node:events';
import { mkdtemp, rm, writeFile } from 'node:fs/promises';
import { syncBuiltinESMExports } from 'node:module';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { PassThrough, Readable, Writable } from 'node:stream';
import { test } from 'node:test';
import { LocalAdapter } from '../lib/adapters/local.mjs';
import { BusError } from '../lib/errors.mjs';
import { ResourceRegistry, ToolRegistry, createMcpServer } from '../lib/mcp.mjs';

test('MCP stream recovers from malformed JSON and replies to a request split across chunks', async () => {
  const ping = JSON.stringify(req('ping'));
  const input = Readable.from([' \n{invalid}\n' + ping.slice(0, 12), Buffer.from(ping.slice(12) + '\n')]);
  const frames = [];
  const output = new Writable({
    write(chunk, _encoding, done) {
      frames.push(JSON.parse(chunk.toString('utf8')));
      done();
    },
  });
  const server = createMcpServer({ subscriptions: new Map() });
  await server.serve(input, output);
  assert.deepEqual(frames, [
    { jsonrpc: '2.0', id: null, error: { code: -32700, message: 'Invalid JSON' } },
    { jsonrpc: '2.0', id: 1, result: {} },
  ]);
});

/** @typedef {ReturnType<typeof createMcpServer>} Server */
/** @typedef {{ jsonrpc: '2.0', id: number, method: string, params: object }} Request */

/** @param {string} method @param {object} params @returns {Request} */
function req(method, params = {}) {
  return { jsonrpc: '2.0', id: 1, method, params };
}

/** @param {Server} server @param {string} name @param {object} args */
async function call(server, name, args = {}) {
  const reply = await server.handleRequest(req('tools/call', { name, arguments: args }));
  assert.ok(reply?.result, JSON.stringify(reply));
  const { content, isError } = reply.result;
  assert.equal(content[0].type, 'text');
  return { value: JSON.parse(content[0].text), isError };
}

/** @param {Server} server @param {string} uri */
async function read(server, uri) {
  return server.handleRequest(req('resources/read', { uri }));
}

test('in-process MCP exposes local room lifecycle operations and retains router error taxonomy', async () => {
  const invoked = [];
  const bus = { router: {
    async invite(room, agents) { invoked.push(['invite', room, agents]); return { invited: agents }; },
    async join(room) { invoked.push(['join', room]); throw new BusError('not_member', 'Invitation required'); },
    async members(room) { invoked.push(['members', room]); return { members: ['reader'] }; },
    async leave(room) { invoked.push(['leave', room]); return { left: true }; },
    async archive(room) { invoked.push(['archive', room]); return { archived: true }; },
    async syncRooms(room) { invoked.push(['sync', room]); return { synchronized: 1 }; },
  } };
  const server = createMcpServer({ executor: 'in-process', bus, invoke: async () => assert.fail('CLI dispatch') });
  const room = 'fixture';
  assert.deepEqual(await call(server, 'room_invite', { room, agent: 'reader' }), {
    value: { invited: ['reader'] }, isError: false,
  });
  assert.deepEqual(await call(server, 'room_join', { room }), {
    value: { ok: false, code: 'not_member', message: 'Invitation required' }, isError: true,
  });
  assert.deepEqual((await call(server, 'room_members', { room })).value, { members: ['reader'] });
  assert.deepEqual((await call(server, 'room_leave', { room })).value, { left: true });
  assert.deepEqual((await call(server, 'room_archive', { room })).value, { archived: true });
  assert.deepEqual((await call(server, 'room_sync', { room })).value, { synchronized: 1 });
  assert.deepEqual(invoked, [
    ['invite', room, ['reader']], ['join', room], ['members', room], ['leave', room], ['archive', room], ['sync', room],
  ]);
});

test('in-process MCP maps metadata peeks, timeouts and diagnostics without hiding partial failures', async () => {
  const observed = [];
  const envelope = { id: 'fixture-row', from: 'writer', to: 'reader', body: 'fixture body', thread: 'thread',
    ts: '2026-01-01T00:00:00Z', marker: 'QUESTION', needs: 'answer' };
  const bus = {
    async receive(options) {
      observed.push(options);
      return { messages: [{ envelope, adapter: 'local', kind: 'person', held: false, handled: false }] };
    },
    async doctor(options) {
      assert.deepEqual(options, { offline: true, read: true });
      return { exit: 1, checks: [] };
    },
    router: {
      async timeouts(options) {
        assert.deepEqual(options, { post: true });
        return { timeouts: [{ error: 'fixture timeout' }] };
      },
      async updateRoom(options) {
        assert.deepEqual(options, { name: 'fixture', purpose: undefined, subject: undefined, refs: [] });
        return { refs: [] };
      },
    },
  };
  const server = createMcpServer({ executor: 'in-process', bus });
  const peek = await call(server, 'inbox', { peek: true, needs: 'answer', metadata_only: true, markers: ['question'] });
  assert.equal(peek.value[0].id, envelope.id);
  assert.equal(Object.hasOwn(peek.value[0], 'body'), false);
  const full = await call(server, 'inbox', { limit: 1 });
  assert.equal(full.value[0].body, envelope.body);
  assert.equal(full.value[0].kind, 'person');
  assert.deepEqual(observed.map(options => [options.dryRun, options.limit, options.markers, options.needs]), [
    [true, Infinity, ['QUESTION'], ['answer']], [false, 1, undefined, undefined],
  ]);
  assert.deepEqual(await call(server, 'timeouts', { post: true }), {
    value: [{ error: 'fixture timeout' }], isError: true,
  });
  assert.deepEqual(await call(server, 'doctor', { offline: true, read: true }), {
    value: { exit: 1, checks: [] }, isError: true,
  });
  assert.deepEqual((await call(server, 'room_update', { room: 'fixture', clear_refs: true })).value, { refs: [] });
});

test('extension tools distinguish no host, unknown extension and a selected extension', async () => {
  const detached = createMcpServer({ executor: 'in-process', bus: { router: {} } });
  assert.deepEqual((await call(detached, 'extension_list')).value, []);
  assert.deepEqual((await call(detached, 'extension_status')).value, { backbone: { type: 'local' }, extensions: {} });
  for (const name of ['extension_pause', 'extension_resume', 'extension_status']) {
    const rejected = await call(detached, name, { name: 'fixture' });
    assert.equal(rejected.isError, true);
    assert.equal(rejected.value.code, 'not_found');
  }
  assert.match((await read(detached, 'agent-bus://extensions/fixture')).error.message, /not found/);
  assert.match((await read(detached, 'agent-bus://protocol/active')).error.message, /not available/);

  const extensions = { fixture: { paused: false, mode: 'tap' } };
  const attached = createMcpServer({ executor: 'in-process', bus: { router: {}, extensionHost: {
    async status() { return { backbone: { type: 'local' }, extensions }; },
    async pause(name) {
      assert.equal(name, 'fixture');
      extensions.fixture.paused = true;
    },
    async resume(name) {
      assert.equal(name, 'fixture');
      extensions.fixture.paused = false;
    },
  } } });
  assert.deepEqual((await call(attached, 'extension_list')).value, [{ name: 'fixture', paused: false, mode: 'tap' }]);
  assert.deepEqual((await call(attached, 'extension_status', { name: 'fixture' })).value.extensions, extensions);
  assert.match((await read(attached, 'agent-bus://extensions/missing')).error.message, /not found/);
  assert.deepEqual((await call(attached, 'extension_pause', { name: 'fixture' })).value, {
    extension: 'fixture', paused: true,
  });
  assert.equal(JSON.parse((await read(attached, 'agent-bus://extensions/fixture')).result.contents[0].text)
    .extensions.fixture.paused, true);
  assert.deepEqual((await call(attached, 'extension_resume', { name: 'fixture' })).value, {
    extension: 'fixture', paused: false,
  });
  assert.equal((await call(attached, 'extension_list')).value[0].paused, false);
});

test('registries reject incomplete definitions and only advertise executable tool metadata', () => {
  const tools = new ToolRegistry();
  const resources = new ResourceRegistry();
  for (const [definition, diagnostic] of [
    [null, /definition must be an object/],
    [{}, /non-empty name/],
    [{ name: 'fixture' }, /requires a description/],
    [{ name: 'fixture', description: 'Fixture.' }, /object inputSchema/],
    [{ name: 'fixture', description: 'Fixture.', inputSchema: { type: 'object' } }, /command or handler/],
  ]) assert.throws(() => tools.registerTool(definition), diagnostic);
  tools.registerTool({ name: 'fixture', description: 'Fixture.', inputSchema: { type: 'object' }, handler() { return {}; } });
  assert.equal(tools.listTools()[0].handler, undefined);
  assert.equal(tools.unregisterTool('fixture'), true);
  assert.equal(tools.hasTool('fixture'), false);

  for (const [register, key] of [[resources.registerResource.bind(resources), 'uri'], [resources.registerTemplate.bind(resources), 'uriTemplate']]) {
    assert.throws(() => register([]), /definition must be an object/);
    assert.throws(() => register({ name: 'Fixture' }), /non-empty uri/);
    assert.throws(() => register({ [key]: 'fixture://example' }), /requires a name/);
  }
  assert.throws(() => createMcpServer({ executor: 'fixture' }), /Unknown MCP executor/);
  assert.throws(() => createMcpServer({ middleware: [null] }), /middleware must be a function/);
  assert.throws(() => createMcpServer().use(null), /middleware must be a function/);
});

test('resource dispatcher handles exact and templated failures, strings and injected readers', async () => {
  const server = createMcpServer({
    executor: 'in-process',
    resources: [
      { uri: 'fixture://exact/empty', name: 'No handler' },
      { uri: 'fixture://exact/text', name: 'Text', read: () => 'fixture text', mimeType: 'text/plain' },
      { uri: 'fixture://exact/error', name: 'Failed command', command: () => ['fixture'] },
    ],
    resourceTemplates: [
      { uriTemplate: 'fixture://item.with.dot/{item}', name: 'Literal punct', validateParams: ({ item }) => item === 'ok' },
      { uriTemplate: 'fixture://custom/{item}', name: 'Custom matcher', match: (uri) => uri === 'fixture://aliased' ? { item: 'alias' } : null,
        read: ({ item }) => item },
    ],
    inProcessInvoke: async (input) => {
      assert.equal(input.method, 'resources/read');
      if (input.uri === 'fixture://exact/error') throw new Error('fixture read failed');
      return input.templateParams;
    },
  });
  assert.equal((await read(server, 'fixture://exact/text')).result.contents[0].text, 'fixture text');
  assert.equal((await read(server, 'fixture://aliased')).result.contents[0].text, 'alias');
  assert.equal((await read(server, 'fixture://item.with.dot/ok')).result.contents[0].text, '{"item":"ok"}');
  assert.equal((await read(server, 'fixture://itemXwithXdot/ok')).error.code, -32002);
  assert.equal((await read(server, 'fixture://item.with.dot/no')).error.code, -32602);
  assert.equal((await read(server, 'fixture://item.with.dot/%ZZ')).error.code, -32002);
  assert.match((await read(server, 'fixture://exact/error')).error.message, /fixture read failed/);

  const registry = new ResourceRegistry();
  registry.registerResource({ uri: 'fixture://missing-handler', name: 'Invalid resource' });
  registry.registerTemplate({ uriTemplate: 'fixture://missing/{name}', name: 'Invalid template' });
  registry.registerTemplate({ uriTemplate: 'fixture://invalid/{name}', name: 'Invalid params', validateParams: () => false });
  registry.registerTemplate({ uriTemplate: 'fixture://error/{name}', name: 'Failed template', command: () => ['fixture'] });
  assert.equal(await registry.readResource('fixture://unknown', {}), null);
  await assert.rejects(registry.readResource('fixture://missing-handler', {}), /no read handler/);
  await assert.rejects(registry.readResource('fixture://missing/item', {}), /no read handler/);
  await assert.rejects(registry.readResource('fixture://invalid/item', {}), { mcpCode: -32602 });
  await assert.rejects(registry.readResource('fixture://error/item', { invoke: async () => ({ isError: true }) }), /Resource read failed/);
});

test('tool schemas reject invalid bounded values before dispatch', async () => {
  let invocations = 0;
  const server = createMcpServer().registerTool({
    name: 'fixture_schema',
    description: 'Validate a collection of local fixture values.',
    inputSchema: {
      type: 'object', required: ['count'], additionalProperties: false,
      properties: {
        count: { type: 'integer', minimum: 1, maximum: 3 },
        tags: { type: 'array', minItems: 1, maxItems: 2, items: { type: 'string', minLength: 2, maxLength: 4 } },
        fields: { type: 'object', maxProperties: 1, additionalProperties: { type: 'boolean' } },
        mode: { type: 'string', enum: ['local', 'fixture'] },
      },
    },
    handler(args) { invocations += 1; return args; },
  });
  for (const [args, name] of [
    [[], 'arguments'], [{}, 'count'], [{ count: 1.2 }, 'count'], [{ count: 0 }, 'count'], [{ count: 4 }, 'count'],
    [{ count: 1, tags: 'tag' }, 'tags'], [{ count: 1, tags: [] }, 'tags'], [{ count: 1, tags: ['aa', 'bb', 'cc'] }, 'tags'],
    [{ count: 1, tags: ['a'] }, 'tags'], [{ count: 1, tags: ['too-long'] }, 'tags'],
    [{ count: 1, fields: [] }, 'fields'], [{ count: 1, fields: { a: true, b: false } }, 'fields'],
    [{ count: 1, fields: { a: 'no' } }, 'fields'], [{ count: 1, mode: 'other' }, 'mode'],
    [{ count: 1, unknown: 'field' }, 'unknown'],
  ]) {
    const reply = await server.handleRequest(req('tools/call', { name: 'fixture_schema', arguments: args }));
    assert.equal(reply.error?.code, -32602);
    assert.ok(reply.error.message.includes(name), reply.error.message);
  }
  const valid = { count: 2, tags: ['one'], fields: { enabled: true }, mode: 'local' };
  assert.deepEqual(await call(server, 'fixture_schema', valid), { value: valid, isError: false });
  assert.equal(invocations, 1);
});

test('MCP publishes supported version negotiation and handles request and method errors', async () => {
  const server = createMcpServer();
  assert.equal(await server.handleRequest({ jsonrpc: '2.0', method: 'notifications/initialized' }), null);
  assert.equal((await server.handleRequest({ jsonrpc: '1.0', id: 0, method: 'ping' })).error.code, -32600);
  assert.equal((await server.handleRequest(req('fixture/unknown'))).error.code, -32601);
  const selected = await server.handleRequest(req('initialize', { protocolVersion: '2024-11-05' }));
  assert.equal(selected.result.protocolVersion, '2024-11-05');
  const fallback = await server.handleRequest(req('initialize', { protocolVersion: 'fixture-unsupported' }));
  assert.notEqual(fallback.result.protocolVersion, 'fixture-unsupported');
  assert.equal(fallback.result.serverInfo.name, 'agent-bus');
});

test('resource subscriptions reach the bound subscriber and unknown resources fail before dispatch', async () => {
  const observed = [];
  const errors = [];
  const active = 'agent-bus://protocol/active';
  const inbox = 'agent-bus://inbox/unread';
  const subscription = {
    async subscribe() { observed.push('subscribe'); },
    close() { observed.push('close'); },
  };
  const server = createMcpServer({
    subscriptions: new Map([[active, subscription], [inbox, {
      async subscribe() { throw new Error('Fixture subscription unavailable'); },
      close() {},
    }]]),
    onError(error, context) { errors.push([error.message, context]); },
  });
  assert.equal((await server.handleRequest(req('resources/subscribe', { uri: 'fixture://absent' }))).error.code, -32002);
  assert.deepEqual((await server.handleRequest(req('resources/subscribe', { uri: active }))).result, {});
  assert.deepEqual((await server.handleRequest(req('resources/unsubscribe', { uri: active }))).result, {});
  const failed = await server.handleRequest(req('resources/subscribe', { uri: inbox }));
  assert.equal(failed.error.code, -32603);
  assert.deepEqual(observed, ['subscribe', 'close']);
  assert.deepEqual(errors, [['Fixture subscription unavailable', { method: 'resources/subscribe', uri: inbox }]]);
  const disconnected = createMcpServer();
  assert.equal((await disconnected.handleRequest(req('resources/subscribe', { uri: active }))).error.code, -32603);
});

test('a protocol watcher exit after readiness emits a subscription error even when diagnostics throw', async (t) => {
  const uri = 'agent-bus://protocol/active';
  const input = new PassThrough();
  const watcher = new EventEmitter();
  const watcherOutput = new PassThrough();
  const spawn = t.mock.method(childProcess, 'spawn', () => Object.assign(watcher, {
    stdout: watcherOutput,
    kill() { watcherOutput.end(); },
  }));
  syncBuiltinESMExports();
  const seen = [];
  const frames = [];
  const output = new Writable({
    write(chunk, _encoding, done) {
      const frame = JSON.parse(chunk.toString('utf8'));
      frames.push(frame);
      if (frame.id === 1) {
        watcher.emit('close', 1);
        input.end();
      }
      done();
    },
  });
  const server = createMcpServer({ onError(error, details) {
    seen.push([error.message, details]);
    throw new Error('Fixture diagnostics unavailable');
  } });
  const running = server.serve(input, output);
  try {
    input.write(JSON.stringify(req('resources/subscribe', { uri })) + '\n');
    watcherOutput.write(JSON.stringify({ revision: 'a'.repeat(64), sequence: 1 }) + '\n');
    await running;
    assert.equal(spawn.mock.callCount(), 1);
    const message = 'Protocol subscription watcher exited unexpectedly';
    assert.deepEqual(seen, [[message, { uri, phase: 'subscription' }]]);
    assert.deepEqual(frames, [
      { jsonrpc: '2.0', id: 1, result: {} },
      { jsonrpc: '2.0', method: 'notifications/message', params: {
        level: 'error', logger: 'agent-bus', data: uri + ': ' + message,
      } },
    ]);
  } finally {
    input.end();
    watcherOutput.end();
    spawn.mock.restore();
    syncBuiltinESMExports();
  }
});

test('an inbox adapter subscription failure is reported while the initial inbox read remains available', async (t) => {
  const uri = 'agent-bus://inbox/unread';
  const directory = await mkdtemp(join(tmpdir(), 'mcp-inbox-'));
  t.after(() => rm(directory, { recursive: true, force: true }));
  const config = join(directory, 'config.json');
  await writeFile(config, JSON.stringify({ agent: 'reader' }));
  const message = 'Fixture inbox observer unavailable';
  t.mock.method(LocalAdapter.prototype, 'subscribe', async () => { throw new Error(message); });
  const frames = [];
  const output = new Writable({
    write(chunk, _encoding, done) {
      frames.push(JSON.parse(chunk.toString('utf8')));
      done();
    },
  });
  const diagnostics = [];
  const server = createMcpServer({
    cwd: directory,
    env: { HOME: directory, AGENT_BUS_CONFIG: config, AGENT_BUS_ROOT: join(directory, 'bus'), AGENT_BUS_HOST: 'cli' },
    onError(error, details) { diagnostics.push([error.message, details]); },
  });
  await server.serve(Readable.from([JSON.stringify(req('resources/subscribe', { uri })) + '\n']), output);
  assert.deepEqual(diagnostics, [[message, { uri, phase: 'subscription' }]]);
  assert.deepEqual(frames, [
    { jsonrpc: '2.0', method: 'notifications/message', params: {
      level: 'error', logger: 'agent-bus', data: uri + ': ' + message,
    } },
    { jsonrpc: '2.0', id: 1, result: {} },
  ]);
});

test('extension contributions from map registrations preserve read-only metadata', async () => {
  const extension = {
    name: 'fixture',
    capabilities: () => ({ ui_enhance: true }),
    mcpContributions: () => ({
      tools: [{ name: 'fixture_summary', description: 'Fixture summary.',
        inputSchema: { type: 'object', properties: {} }, handler: () => ({ fixture: true }) }],
      resources: [{ uri: 'fixture://summary', name: 'Fixture summary', read: () => 'summary' }],
    }),
  };
  const server = createMcpServer({ extensions: new Map([
    ['fixture', extension],
    ['ignored', { capabilities: () => ({ ui_enhance: false }), mcpContributions: () => assert.fail('Contribution used') }],
  ]) });
  const listed = (await server.handleRequest(req('tools/list'))).result.tools.find(tool => tool.name === 'fixture_summary');
  assert.deepEqual(listed.annotations, { readOnlyHint: true, destructiveHint: false });
  assert.deepEqual((await call(server, 'fixture_summary')).value, { fixture: true });
  assert.equal((await read(server, 'fixture://summary')).result.contents[0].text, 'summary');
  assert.throws(() => createMcpServer({ extensions: [{ ...extension, mcpContributions: () => ({
    tools: [{ name: 'fixture_change', annotations: { destructiveHint: true } }],
  }) }] }), /may only contribute read-only MCP tools/);
});

test('MCP reports transport-level handler errors and honors pre-aborted CLI requests', async () => {
  const diagnostics = [];
  const server = createMcpServer({ executor: 'in-process', onError(error, context) {
    diagnostics.push([error.message, context]);
  }, inProcessInvoke: async (name) => {
    if (name === 'status') return { status: 'fixture' };
    throw new Error('Fixture dispatcher stopped');
  } });
  assert.deepEqual((await call(server, 'status')).value, { status: 'fixture' });
  const failed = await server.handleRequest(req('tools/call', { name: 'doctor' }));
  assert.equal(failed.result.isError, true);
  assert.match(failed.result.content[0].text, /Fixture dispatcher stopped/);
  assert.deepEqual(diagnostics, [['Fixture dispatcher stopped', { method: 'tools/call', name: 'doctor' }]]);

  const controller = new AbortController();
  controller.abort();
  const cancelled = await createMcpServer().handleRequest(req('tools/call', { name: 'status' }), { signal: controller.signal });
  assert.equal(cancelled.result.isError, true);
  assert.match(cancelled.result.content[0].text, /Request cancelled/);
});

test('fluent resource registrations are advertised and status uses the CLI command mapping', async () => {
  const commands = [];
  const server = createMcpServer({ invoke: async (command) => {
    commands.push(command);
    return { content: [{ type: 'text', text: '{"ready":true}' }], isError: false };
  } });
  assert.equal(server.registerResource({
    uri: 'fixture://summary', name: 'Summary', mimeType: 'text/plain', read: () => 'ready',
  }).registerTemplate({
    uriTemplate: 'fixture://rows/{name}', name: 'Row', read: ({ name }) => ({ name }),
  }), server);

  assert.equal((await read(server, 'fixture://summary')).result.contents[0].text, 'ready');
  assert.deepEqual(JSON.parse((await read(server, 'fixture://rows/first')).result.contents[0].text), { name: 'first' });
  assert.deepEqual(JSON.parse((await read(server, 'agent-bus://status')).result.contents[0].text), { ready: true });
  await call(server, 'room_sync');
  await call(server, 'room_sync', { room: 'fixture' });
  await call(server, 'send', { to: 'reader', marker: 'PROGRESS', subject: 'Fixture', fields: { phase: 'review' } });
  assert.deepEqual(commands, [
    ['status'],
    ['room', 'sync'],
    ['room', 'sync', '--', 'fixture'],
    { args: ['send', '--fields', '{"phase":"review"}', '--', 'reader', 'PROGRESS', 'Fixture', '-'], stdin: '' },
  ]);
});

test('in-process requests retain adapter errors, and sends validate TTL before dispatch', async () => {
  const deliveries = [];
  const errors = [{ adapter: 'local', message: 'Fixture inbox unavailable' }];
  const bus = {
    router: {
      async receive(options) {
        assert.deepEqual(options, { includeHandled: true, dryRun: true });
        return { messages: [], errors };
      },
      _needSelf: () => 'writer',
      state: { outbox(principal) {
        assert.equal(principal, 'writer');
        return { async list() { return []; } };
      } },
    },
    async send(options) { deliveries.push(options); return { missing: ['reader'] }; },
  };
  const server = createMcpServer({ executor: 'in-process', bus });
  assert.deepEqual(await call(server, 'requests'), { value: { pending: [], errors }, isError: true });
  const args = { to: 'reader', marker: 'PROGRESS', subject: 'Fixture', body: 'Update' };
  assert.deepEqual(await call(server, 'send', { ...args, ttl: '2h' }), {
    value: { missing: ['reader'] }, isError: true,
  });
  const invalid = await server.handleRequest(req('tools/call', { name: 'send', arguments: { ...args, ttl: 'soon' } }));
  assert.deepEqual(invalid.error, { code: -32602, message: 'invalid argument ttl' });
  assert.equal(deliveries.length, 1);
  assert.equal(deliveries[0].ttl, 7200);
});

test('middleware rejects a repeated continuation without executing the handler twice', async () => {
  const server = createMcpServer();
  let dispatched = 0;
  server.registerTool({
    name: 'fixture_count', description: 'Count dispatches.', inputSchema: { type: 'object' },
    handler: () => ({ count: ++dispatched }),
  });
  assert.throws(() => server.use(null), /middleware must be a function/);
  server.use(async (_context, next) => {
    await next();
    return next();
  });
  const reply = await server.handleRequest(req('tools/call', { name: 'fixture_count' }));
  assert.equal(reply.result.isError, true);
  assert.match(reply.result.content[0].text, /called next\(\) multiple times/);
  assert.equal(dispatched, 1);
});

test('in-process acknowledgement normalizes filters and keeps partial failures visible', async () => {
  const requests = [];
  const server = createMcpServer({ executor: 'in-process', bus: {
    router: {},
    async ack(options) {
      requests.push(options);
      return options.all ? { acked: [], failed: ['fixture-row'] } : { acked: [options.id] };
    },
  } });
  assert.deepEqual(await call(server, 'ack', {
    all: true, info_only: true, markers: ['progress'], needs: 'ack', room: 'fixture', no_reply: true,
  }), { value: { acked: [], failed: ['fixture-row'] }, isError: true });
  assert.deepEqual(await call(server, 'ack', { id: 'fixture-row' }), {
    value: { acked: ['fixture-row'] }, isError: false,
  });
  assert.deepEqual(requests, [
    { id: undefined, all: true, infoOnly: true, markers: ['PROGRESS'], needs: ['ack'],
      thread: undefined, room: 'fixture', noReply: true },
    { id: 'fixture-row', all: false, infoOnly: false, markers: undefined, needs: undefined,
      thread: undefined, room: undefined, noReply: false },
  ]);
});

test('in-process status tolerates a detached catalog and threads omit paused adapters', async () => {
  const server = createMcpServer({ executor: 'in-process', bus: {
    adapters: new Map([['fixture', {
      name: 'fixture',
      capabilities: () => ({ push: false }),
      async history() { assert.fail('Paused adapter was read'); },
    }]]),
    router: {
      self: 'reader',
      state: { async isPaused() { return true; } },
      async routeState() { return { routes: ['fixture'], source: 'config' }; },
      async listRooms() { return []; },
    },
    async receive() { return { messages: [] }; },
  } });
  const { value } = await call(server, 'status');
  assert.equal(value.agent, 'reader');
  assert.equal(value.root, null);
  assert.deepEqual(value.registry.agents, []);
  assert.deepEqual(value.adapters.fixture, { paused: true, capabilities: { push: false } });
  assert.deepEqual(await call(server, 'threads'), { value: [], isError: false });
});

test('resource and tool dispatch preserve preformatted replies and report plain rejection reasons', async () => {
  const content = { content: [{ type: 'text', text: 'preformatted' }], isError: true };
  const result = createMcpServer({
    executor: 'in-process',
    tools: [{ name: 'fixture', description: 'Fixture command.', inputSchema: { type: 'object' },
      command: () => assert.fail('CLI fallback') },
    { name: 'handled', description: 'Fixture handler.', inputSchema: { type: 'object' },
      handler: () => content }],
    resources: [{ uri: 'fixture://text', name: 'Text', mimeType: 'text/plain' }],
    inProcessInvoke: async (request) => typeof request === 'string' ? content : 'plain fixture',
  });
  for (const name of ['fixture', 'handled']) {
    assert.deepEqual((await result.handleRequest(req('tools/call', { name }))).result, content);
  }
  assert.deepEqual((await read(result, 'fixture://text')).result.contents, [
    { uri: 'fixture://text', mimeType: 'text/plain', text: 'plain fixture' },
  ]);
  const server = createMcpServer().registerResource({
    uri: 'fixture://failure', name: 'Failure', read: () => Promise.reject('Fixture offline'),
  }).registerTool({
    name: 'fixture', description: 'Fixture handler.', inputSchema: { type: 'object' },
    handler: () => Promise.reject('Fixture dispatch offline'),
  });
  assert.deepEqual((await read(server, 'fixture://failure')).error, { code: -32603, message: 'Fixture offline' });
  assert.deepEqual((await server.handleRequest(req('tools/call', { name: 'fixture' }))).result, {
    isError: true, content: [{ type: 'text', text: 'Fixture dispatch offline' }],
  });
  assert.equal((await server.handleRequest(req('resources/read', { uri: 7 }))).error.code, -32002);
});

test('CLI dispatch reports malformed output and preserves stderr on partial failure', async (t) => {
  const replies = [
    { status: 4, stdout: '{"failed":["reader"]}', stderr: 'Fixture delivery incomplete\n' },
    { status: 2, stdout: '', stderr: 'Fixture CLI unavailable\n' },
    { status: 4, stdout: '', stderr: '' },
  ];
  const spawn = t.mock.method(childProcess, 'spawn', () => {
    const reply = replies.shift();
    assert.ok(reply);
    const stdout = new PassThrough();
    const stderr = new PassThrough();
    const child = Object.assign(new EventEmitter(), { stdout, stderr });
    queueMicrotask(() => {
      stdout.end(reply.stdout);
      stderr.end(reply.stderr);
      child.emit('close', reply.status);
    });
    return child;
  });
  syncBuiltinESMExports();
  try {
    const server = createMcpServer();
    const status = req('tools/call', { name: 'status' });
    assert.deepEqual((await server.handleRequest(status)).result, {
      isError: true,
      content: [
        { type: 'text', text: '{"failed":["reader"]}' },
        { type: 'text', text: 'Fixture delivery incomplete' },
      ],
    });
    assert.deepEqual(await call(server, 'status'), {
      isError: true, value: { error: 'Fixture CLI unavailable', exit_code: 2 },
    });
    assert.deepEqual(await call(server, 'status'), {
      isError: true, value: { error: 'CLI returned no result', exit_code: 4 },
    });
  } finally {
    spawn.mock.restore();
    syncBuiltinESMExports();
  }
});

test('resource command failures preserve provided text and use a fallback when it is missing', async () => {
  const registry = new ResourceRegistry();
  registry.registerResource({ uri: 'fixture://command', name: 'Command', command: () => ['fixture'] });
  registry.registerTemplate({
    uriTemplate: 'fixture://commands/{name}', name: 'Commands', command: ({ name }) => [name],
  });
  await assert.rejects(registry.readResource('fixture://command', {
    invoke: async () => ({ isError: true, content: [{ type: 'text', text: 'Fixture command unavailable' }] }),
  }), /Fixture command unavailable/);
  await assert.rejects(registry.readResource('fixture://commands/sample', {
    invoke: async () => ({ isError: true, content: [] }),
  }), /Resource read failed/);
});

test('extension registration accepts absent contributions and rejects anonymous write tools', () => {
  assert.ok(createMcpServer({ extensions: {} }));
  assert.ok(createMcpServer({ extensions: [
    { capabilities: () => ({ ui_enhance: true }), mcpContributions: () => undefined },
  ] }));
  assert.throws(() => createMcpServer({ extensions: [
    { capabilities: () => ({ ui_enhance: true }), mcpContributions: () => ({
      tools: [{ name: 'fixture_change', readOnly: false }],
    }) },
  ] }), /extension "unknown".*rejected "fixture_change"/);
});

test('a legacy subscriber is scoped to the active protocol and string rejections stay readable', async () => {
  const protocol = 'agent-bus://protocol/active';
  const inbox = 'agent-bus://inbox/unread';
  const server = createMcpServer();
  const subscription = { subscribe: () => Promise.reject('Observer unavailable') };
  assert.deepEqual((await server.handleRequest(req('resources/subscribe', { uri: inbox }), { subscription })).error, {
    code: -32603, message: 'Subscription requires a live MCP connection.',
  });
  assert.deepEqual((await server.handleRequest(req('resources/subscribe', { uri: protocol }), { subscription })).error, {
    code: -32603, message: 'Observer unavailable',
  });
});

test('transport read failure aborts in-flight dispatch and exits with the original error', async () => {
  const transportError = new Error('Fixture input closed unexpectedly');
  let started;
  const ready = new Promise((resolve) => { started = resolve; });
  let aborted = false;
  const server = createMcpServer({ subscriptions: new Map() }).registerTool({
    name: 'fixture_wait', description: 'Wait for cancellation.', inputSchema: { type: 'object' },
    async handler(_args, { signal }) {
      await new Promise((resolve) => {
        signal.addEventListener('abort', () => { aborted = true; resolve(); }, { once: true });
        started();
      });
      return { aborted };
    },
  });
  async function* input() {
    yield JSON.stringify(req('tools/call', { name: 'fixture_wait' })) + '\n';
    await ready;
    throw transportError;
  }
  const output = new Writable({ write() { assert.fail('Aborted request returned a reply'); } });
  await assert.rejects(server.serve(Readable.from(input()), output), { message: transportError.message });
  assert.equal(aborted, true);
});

test('in-process send defaults an omitted body and maps an ordinary adapter exception', async () => {
  const server = createMcpServer({ executor: 'in-process', bus: {
    router: {},
    async send({ body }) {
      assert.equal(body, '');
      throw new Error('Fixture adapter offline');
    },
  } });
  assert.deepEqual(await call(server, 'send', { to: 'reader', marker: 'PROGRESS', subject: 'Fixture' }), {
    value: { ok: false, code: 'internal', message: 'Fixture adapter offline' }, isError: true,
  });
});

test('CLI timeout terminates the worker and reports the execution limit', async (t) => {
  const worker = Object.assign(new EventEmitter(), {
    exitCode: null,
    killed: false,
    stdout: new PassThrough(),
    stderr: new PassThrough(),
    kill(signal) {
      assert.equal(signal, 'SIGTERM');
      this.killed = true;
      this.exitCode = 1;
      this.emit('close', this.exitCode);
    },
  });
  const schedule = globalThis.setTimeout;
  const timer = t.mock.method(globalThis, 'setTimeout', (callback, delay, ...args) => {
    return schedule(callback, delay === 120000 ? 0 : delay, ...args);
  });
  const spawn = t.mock.method(childProcess, 'spawn', () => worker);
  syncBuiltinESMExports();
  try {
    const response = await createMcpServer().handleRequest(req('tools/call', { name: 'status' }));
    assert.equal(worker.killed, true);
    assert.deepEqual(response.result, {
      isError: true,
      content: [{ type: 'text', text: 'Agent Bus CLI exceeded its execution or output limit' }],
    });
  } finally {
    timer.mock.restore();
    spawn.mock.restore();
    syncBuiltinESMExports();
  }
});

test('in-process status and protocol resources expose typed projections and delivery options', async () => {
  const server = createMcpServer({ executor: 'in-process', bus: {
    agent: 'reader',
    config: { root: 'fixture-root' },
    adapters: new Map(),
    extensionHost: { async status() { return { backbone: { type: 'local' } }; } },
    router: {
      async routeState() { return { routes: [], source: 'config' }; },
      async listRooms() { return []; },
      protocol: { async reload(options) {
        assert.deepEqual(options, { deliver: true });
        return { revision: 'fixture-revision' };
      } },
    },
  } });
  assert.equal(JSON.parse((await read(server, 'agent-bus://status')).result.contents[0].text).root, 'fixture-root');
  assert.deepEqual(JSON.parse((await read(server, 'agent-bus://protocol/active')).result.contents[0].text), {
    revision: 'fixture-revision',
  });
  assert.deepEqual((await call(server, 'extension_list')).value, []);
  assert.equal((await call(server, 'extension_status', { name: 'fixture' })).value.code, 'not_found');
  assert.equal((await read(server, 'agent-bus://extensions/fixture')).error.code, -32000);
});

test('in-process dispatch delegates an unmapped tool to the configured CLI invoker', async () => {
  const server = createMcpServer({
    executor: 'in-process',
    bus: { router: {} },
    tools: [{
      name: 'fixture', description: 'Delegated command.', inputSchema: { type: 'object' },
      command: () => ['fixture'],
    }],
    invoke: async (command) => {
      assert.deepEqual(command, ['fixture']);
      return { content: [{ type: 'text', text: '{"delegated":true}' }], isError: false };
    },
  });
  assert.deepEqual(await call(server, 'fixture'), { value: { delegated: true }, isError: false });
  assert.deepEqual(await server.handleRequest({ jsonrpc: '2.0', id: 2, method: 'ping' }), {
    jsonrpc: '2.0', id: 2, result: {},
  });
});
