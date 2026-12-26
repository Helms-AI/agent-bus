// @vitest-environment node
import { mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, writeFileSync } from 'node:fs';
import { request, type IncomingHttpHeaders } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ATTENTION_REF } from '../server/attention';
import { buildBusChildEnv, CliBusSource } from '../server/bus-source';
import { loadConfig, resolveRequestOperator, type UiServerConfig } from '../server/config';
import { createUiHttpServer } from '../server/http';
import { NamespaceBridges, type NamespaceDirectory } from '../server/namespaces';

const ts = '2026-10-04T13:00:00Z';
const actor = {
  AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_ACTOR_KIND: 'operator',
  AGENT_BUS_OPERATOR_HANDLE: 'reader', AGENT_BUS_SESSION_ID: 'linked-session',
};
let dir: string;

function writeProfile(id: string, root?: string): void {
  writeFileSync(join(dir, 'profiles', id + '.json'), JSON.stringify({ root }));
}

function settings(): NodeJS.ProcessEnv {
  return {
    ...actor, AGENT_BUS_UI_PROFILES: 'one, two', AGENT_BUS_PROFILE: 'two',
    AGENT_BUS_CONFIG: join(dir, 'config.json'), AGENT_BUS_UI_WIRETAP: join(dir, 'tap-{profile}.jsonl'),
    AGENT_BUS_AGENT: 'ambient', AGENT_BUS_ROOT: 'ambient', AGENT_BUS_CONNECTION_ID: 'ambient',
  };
}

beforeEach(() => {
  dir = realpathSync(mkdtempSync(join(tmpdir(), 'bus-profiles-')));
  mkdirSync(join(dir, 'profiles'));
  writeProfile('one', '../state/one');
  writeProfile('two', '../state/two');
});

afterEach(() => {
  vi.restoreAllMocks();
  rmSync(dir, { recursive: true, force: true });
});

describe('trusted console connections', () => {
  it('keeps single-connection settings and supports explicit allowlist ordering', () => {
    const legacy = loadConfig(actor);
    expect(legacy.connections).toHaveLength(1);
    expect(buildBusChildEnv(legacy, actor)['AGENT_BUS_SESSION_ID']).toBe('linked-session');
    expect(new NamespaceBridges(legacy).get()?.getSnapshot().status.connectionId).toBe('default');
    expect(loadConfig({ ...settings(), AGENT_BUS_PROFILE: 'unlisted' }).profile).toBe('one');
    expect(loadConfig({ AGENT_BUS_PROFILE: 'solo' }).connections[0]?.profile).toBe('solo');
    expect(loadConfig({ AGENT_BUS_UI_PROFILES: 'solo' }).profile).toBe('solo');
  });

  it('validates listener options, applies polling minimums, and normalizes the configured operator', () => {
    const config = loadConfig({
      AGENT_BUS_UI_MODE: ' OPERATOR ', PORT: '0', HOST: ' ', AGENT_BUS_BIN: ' ',
      AGENT_BUS_OPERATOR_HANDLE: ' Reviewer ', AGENT_BUS_OPERATOR_NAME: ' ',
      AGENT_BUS_OPERATOR_EMAIL: ' reviewer@example.test ',
      AGENT_BUS_UI_POLL_MS: '12', AGENT_BUS_UI_WIRETAP_POLL_MS: '1', AGENT_BUS_UI_DOCTOR_THROTTLE_MS: 'invalid',
      AGENT_BUS_UI_PUBLIC_DIR: join(dir, 'public'),
    }, join(dir, 'fallback'));
    expect(config).toMatchObject({
      port: 0, host: '127.0.0.1', busBin: 'agent-bus', mode: 'operator',
      configuredOperator: { handle: 'reviewer', name: 'reviewer', email: 'reviewer@example.test' },
      pollIntervalMs: 1500, wiretapPollMs: 300, doctorMinIntervalMs: 5000,
      publicDir: join(dir, 'public'),
    });
    expect(loadConfig({ AGENT_BUS_UI_DOCTOR_THROTTLE_MS: '250' }, join(dir, 'fallback')))
      .toMatchObject({ doctorMinIntervalMs: 2000, publicDir: join(dir, 'fallback') });

    for (const port of ['-1', '65536', '2.5', 'unavailable']) {
      expect(() => loadConfig({ PORT: port })).toThrow('Invalid PORT');
    }
    expect(() => loadConfig({ AGENT_BUS_UI_MODE: 'write' })).toThrow('Invalid AGENT_BUS_UI_MODE');
    expect(() => loadConfig({ AGENT_BUS_PROFILE: '../review' })).toThrow('Invalid AGENT_BUS_PROFILE');
    expect(() => loadConfig({ ...actor, AGENT_BUS_OPERATOR_NAME: 'Reviewer\nInjected' })).toThrow('Invalid AGENT_BUS_OPERATOR_NAME');
  });

  it('uses the trusted proxy identity only when both the handle and optional display name are valid', () => {
    const configured = loadConfig({
      ...actor, AGENT_BUS_UI_TRUST_PROXY: '1',
      AGENT_BUS_UI_OPERATOR_HEADER: 'X-Reader', AGENT_BUS_UI_OPERATOR_NAME_HEADER: 'X-Reader-Name',
    });
    expect(resolveRequestOperator(configured, { 'x-reader': [' Guest ', 'different'], 'x-reader-name': ['Guest Name', 'different'] }))
      .toEqual({ handle: 'guest', name: 'Guest Name' });
    expect(resolveRequestOperator(configured, { 'x-reader': 'guest' })).toEqual({ handle: 'guest', name: 'guest' });
    expect(resolveRequestOperator(configured, { 'x-reader': 'guest', 'x-reader-name': 'guest\rnot allowed' }))
      .toEqual(configured.configuredOperator);
    expect(resolveRequestOperator(configured, { 'x-reader': 'invalid handle' })).toEqual(configured.configuredOperator);

    const proxyOnly = loadConfig({
      AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_UI_TRUST_PROXY: '1',
      AGENT_BUS_UI_OPERATOR_HEADER: 'x-reader', AGENT_BUS_UI_OPERATOR_NAME_HEADER: 'invalid name',
    });
    expect(resolveRequestOperator(proxyOnly, {})).toBeNull();
    expect(resolveRequestOperator(proxyOnly, { 'x-reader': 'guest', 'invalid name': 'ignored' }))
      .toEqual({ handle: 'guest', name: 'guest' });
    expect(() => loadConfig({
      AGENT_BUS_UI_MODE: 'operator', AGENT_BUS_UI_TRUST_PROXY: '1', AGENT_BUS_UI_OPERATOR_HEADER: 'invalid header',
    })).toThrow('requires AGENT_BUS_OPERATOR_HANDLE');
  });

  it('binds each CLI and MCP environment to its own root, profile and operator session', () => {
    const env = settings();
    const config = loadConfig(env);
    expect(config.profile).toBe('two');
    expect(config.connections.map(c => c.wiretapPath)).toEqual(['one', 'two'].map(id => join(dir, 'tap-' + id + '.jsonl')));
    for (const connection of config.connections) {
      const child = buildBusChildEnv(connection, env);
      const session = connection.profile === 'one' ? 'ui-operator-one:reader' : 'linked-session';
      expect(child).toMatchObject({
        AGENT_BUS_PROFILE: connection.profile, AGENT_BUS_HOST: 'operator',
        AGENT_BUS_SESSION_ID: session, AGENT_BUS_ACTOR_KIND: 'operator',
        AGENT_BUS_NO_PROJECT_CONFIG: '1', AGENT_BUS_ROOT: join(dir, 'state', connection.profile!),
      });
      for (const key of ['AGENT_BUS_AGENT', 'AGENT_BUS_CONNECTION_ID', 'AGENT_BUS_UI_PROFILES', 'AGENT_BUS_UI_WIRETAP']) {
        expect(child[key]).toBeUndefined();
      }
      const proxy = buildBusChildEnv(connection, env, { AGENT_BUS_OPERATOR_HANDLE: 'someone' });
      expect(proxy['AGENT_BUS_SESSION_ID']).toBe(`ui-operator-${connection.profile}:someone`);
    }
    expect(env).toEqual(settings());
  });

  it('keeps proxy-only profile reads anonymous and isolates attributed child sessions', () => {
    const env = {
      ...settings(),
      AGENT_BUS_UI_TRUST_PROXY: '1',
      AGENT_BUS_UI_OPERATOR_HEADER: 'x-reader',
    };
    const config = loadConfig({ ...env, AGENT_BUS_OPERATOR_HANDLE: undefined });
    const child = buildBusChildEnv(config, env);
    expect(child).toMatchObject({ AGENT_BUS_NO_REGISTER: '1', AGENT_BUS_PROFILE: 'two' });
    for (const key of ['AGENT_BUS_ACTOR_KIND', 'AGENT_BUS_OPERATOR_HANDLE', 'AGENT_BUS_SESSION_ID']) {
      expect(child[key]).toBeUndefined();
    }

    const attributed = buildBusChildEnv(config, env, {
      AGENT_BUS_ACTOR_KIND: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'guest',
      AGENT_BUS_HOST: 'console-host',
    });
    expect(attributed).toMatchObject({
      AGENT_BUS_ACTOR_KIND: 'operator',
      AGENT_BUS_OPERATOR_HANDLE: 'guest',
      AGENT_BUS_HOST: 'console-host',
      AGENT_BUS_SESSION_ID: 'ui-operator-two:guest',
    });
    expect(attributed['AGENT_BUS_NO_REGISTER']).toBeUndefined();
  });

  it('passes the configured operator email only to that operator and replaces a blank session pin', () => {
    const env = { ...settings(), AGENT_BUS_OPERATOR_EMAIL: 'reader@example.test', AGENT_BUS_SESSION_ID: ' ' };
    const config = loadConfig(env);
    expect(buildBusChildEnv(config, env)).toMatchObject({
      AGENT_BUS_OPERATOR_EMAIL: 'reader@example.test',
      AGENT_BUS_SESSION_ID: 'ui-operator-two:reader',
    });
    const guest = buildBusChildEnv(config, env, { AGENT_BUS_OPERATOR_HANDLE: 'guest' });
    expect(guest['AGENT_BUS_OPERATOR_EMAIL']).toBeUndefined();
    expect(guest['AGENT_BUS_SESSION_ID']).toBe('ui-operator-two:guest');
  });

  it('prevents room names from overriding the CLI fallback profile', async () => {
    const cli = new CliBusSource(loadConfig(settings()));
    const run = vi.spyOn(cli, 'runCli').mockResolvedValue([]);
    await expect(cli.callTool('room_members', { room: '--profile=unlisted' })).rejects.toThrow(/room name/);
    expect(run).not.toHaveBeenCalled();
  });

  it('rejects unusable aliases, implicit and aliased roots, and shared wiretaps before connecting', () => {
    for (const list of ['', 'one,', 'one,one', 'Upper', '.', '../one', 'a/b', 'a'.repeat(65)]) {
      expect(() => loadConfig({ AGENT_BUS_UI_PROFILES: list })).toThrow(/AGENT_BUS_UI_PROFILES/);
    }
    expect(() => loadConfig({ ...settings(), AGENT_BUS_UI_WIRETAP: 'shared' })).toThrow(/wiretap/i);
    writeProfile('two');
    expect(() => loadConfig(settings())).toThrow(/explicit root/);
    writeProfile('two', '../state/one');
    expect(() => loadConfig(settings())).toThrow(/distinct profile roots/);
    mkdirSync(join(dir, 'state'));
    symlinkSync(join(dir, 'state'), join(dir, 'alias'), 'dir');
    writeProfile('two', '../alias/one');
    expect(() => loadConfig(settings())).toThrow(/distinct profile roots/);
  });
});

interface Reply {
  readonly status: number;
  readonly body: string;
  readonly headers: IncomingHttpHeaders;
}

interface Fixture {
  readonly read: (path: string, actor?: string) => Promise<Reply>;
  readonly post: (path: string, payload: object) => Promise<Reply>;
  readonly raw: (method: string, path: string, payload?: string) => Promise<Reply>;
  readonly commands: string[];
  readonly close: () => Promise<void>;
}

async function launch(config: UiServerConfig): Promise<Fixture> {
  const commands: string[] = [];
  const bridges = new NamespaceBridges(config, connection => {
    const source = new CliBusSource(connection);
    const id = connection.profile ?? 'default';
    const backbone = id === 'one' ? { type: 'nats', namespace: 'deploy' } : { type: 'local' };
    const question = {
      id: 'q', room: 'ops', to: 'room:ops', from: id, ts, body: 'sensitive-' + id, subject: 'private',
      needs: 'answer', signature_verified: true, mentioned: true,
      refs: [ATTENTION_REF + 'mention=reader&responder=reader'],
    };
    vi.spyOn(source, 'callTool').mockImplementation(async name => {
      if (name === 'status') return { identity: { mailbox: 'reader' }, backbone };
      if (name === 'inbox') return [
        question, question,
        { ...question, id: 'info', needs: 'none', refs: [ATTENTION_REF + 'mention=reader'] },
        { ...question, id: 'other', refs: [ATTENTION_REF + 'mention=other&responder=other'] },
        { ...question, id: 'held', held: true }, { ...question, id: 'done', handled: true },
        { ...question, id: 'dm', to: 'reader' }, { ...question, id: 'sender', from: 'reader' },
        { ...question, id: 'unverified', signature_verified: false },
        { ...question, id: 'room-only', mentioned: false },
      ];
      return [];
    });
    vi.spyOn(source, 'runCli').mockImplementation(async args => {
      commands.push(id + '/' + args[0]);
      return {};
    });
    return source;
  });
  await bridges.start();
  const server = createUiHttpServer(config, bridges);
  await new Promise<void>(done => server.listen(0, '127.0.0.1', done));
  const address = server.address();
  if (!address || typeof address === 'string') throw new Error('Missing test port');
  const call = (method: string, path: string, actor?: string, payload?: string): Promise<Reply> => new Promise((resolve, reject) => {
    const req = request({
      hostname: '127.0.0.1', port: address.port, method,
      path, headers: actor ? { 'x-reader': actor } : {}, agent: false,
    }, res => {
      let body = '';
      const complete = (): void => resolve({ status: res.statusCode ?? 0, body, headers: res.headers });
      res.setEncoding('utf8');
      res.on('data', (chunk: string) => {
        body += chunk;
        if (res.headers['content-type']?.startsWith('text/event-stream') && body.includes('event: snapshot')) {
          complete();
          res.destroy();
        }
      });
      res.on('end', complete);
      res.on('error', reject);
    });
    req.on('error', reject);
    req.end(payload);
  });
  return {
    commands,
    read: (path, actor) => call('GET', path, actor),
    post: (path, payload) => call('POST', path, undefined, JSON.stringify(payload)),
    raw: (method, path, payload) => call(method, path, undefined, payload),
    close: async () => {
      await bridges.stop();
      await new Promise<void>(done => server.close(() => done()));
    },
  };
}

describe('console namespace HTTP API', () => {
  it('rejects malformed action bodies before dispatch and accepts an empty protocol reload body', async () => {
    const fixture = await launch(loadConfig(settings()));
    try {
      const action = '/api/namespaces/one/actions/protocol_reload';
      for (const [body, error] of [
        ['{', 'Invalid JSON body'],
        ['null', 'JSON object body expected'],
        ['[]', 'JSON object body expected'],
        ['"text"', 'JSON object body expected'],
      ]) {
        const response = await fixture.raw('POST', action, body);
        expect(response.status).toBe(400);
        expect(JSON.parse(response.body)).toEqual({ ok: false, code: 'invalid_json', error });
        expect(response.headers['cache-control']).toBe('no-store');
      }
      expect(fixture.commands).toEqual([]);
      const empty = await fixture.raw('POST', action, ' ');
      expect(empty.status).toBe(200);
      expect(JSON.parse(empty.body)).toMatchObject({ ok: true });
      expect(fixture.commands).toEqual(['one/protocol']);
    } finally {
      await fixture.close();
    }
  });

  it('keeps API failures out of static responses and caches only assets', async () => {
    const publicDir = join(dir, 'public');
    mkdirSync(join(publicDir, 'assets'), { recursive: true });
    writeFileSync(join(publicDir, 'index.html'), '<title>Fixture Console</title>');
    writeFileSync(join(publicDir, 'assets', 'console.mjs'), 'export const fixture = true;');
    writeFileSync(join(publicDir, 'metadata.bin'), Buffer.from([0, 1, 2]));
    const fixture = await launch({ ...loadConfig(settings()), publicDir });
    try {
      const index = await fixture.read('/');
      expect(index.status).toBe(200);
      expect(index.body).toBe('<title>Fixture Console</title>');
      expect(index.headers).toMatchObject({
        'content-type': 'text/html; charset=utf-8',
        'cache-control': 'no-store', 'x-content-type-options': 'nosniff',
      });
      const asset = await fixture.read('/assets/console.mjs');
      expect(asset.status).toBe(200);
      expect(asset.headers).toMatchObject({
        'content-type': 'application/javascript; charset=utf-8',
        'cache-control': 'public, max-age=31536000, immutable',
      });
      expect((await fixture.read('/metadata.bin')).headers['content-type']).toBe('application/octet-stream');
      expect((await fixture.read('/assets')).status).toBe(404);
      expect((await fixture.raw('HEAD', '/')).body).toBe('');

      for (const [method, path, status, code] of [
        ['GET', '/api/missing', 404, 'unknown_endpoint'],
        ['GET', '/api/namespaces/one/extensions/%ZZ/detail', 400, 'invalid_path'],
        ['POST', '/api/namespaces/one/actions/%ZZ', 400, 'invalid_path'],
        ['DELETE', '/api/state', 405, 'method_not_allowed'],
      ] as const) {
        const reply = await fixture.raw(method, path);
        expect(reply.status).toBe(status);
        expect(JSON.parse(reply.body)).toMatchObject({ ok: false, code });
        expect(reply.headers['content-type']).toMatch(/^application\/json/);
      }
      expect(fixture.commands).toEqual([]);
    } finally {
      await fixture.close();
    }
  });

  it('projects only verified, unhandled personal room metadata for the bound operator', async () => {
    const f = await launch(loadConfig({ ...settings(), AGENT_BUS_UI_TRUST_PROXY: '1', AGENT_BUS_UI_OPERATOR_HEADER: 'x-reader' }));
    try {
      const expected: NamespaceDirectory = {
        defaultId: 'two',
        namespaces: ['one', 'two'].map(id => ({
          id, namespace: id === 'one' ? 'deploy' : null, busMode: id === 'one' ? 'nats' : 'local',
          identity: 'reader', connected: true, mentions: [
            { id: 'q', room: 'ops', from: id, ts, requested: true, waiting: true },
            { id: 'info', room: 'ops', from: id, ts, requested: false, waiting: false },
          ],
        })),
      };
      const data = await f.read('/api/namespaces', 'reader');
      expect(data.status).toBe(200);
      expect(JSON.parse(data.body)).toEqual(expected);
      const other = await f.read('/api/namespaces', 'different');
      expect(JSON.parse(other.body)).toEqual({
        defaultId: 'two', namespaces: expected.namespaces.map(row => ({ ...row, identity: null, mentions: [] })),
      });
    } finally {
      await f.close();
    }
  });

  it('counts only replies still owed by this mailbox in each connection', async () => {
    const config = loadConfig(settings());
    const question = {
      room: 'ops', to: 'room:ops', thread: 'review', ts, from: 'lead', marker: 'QUESTION',
      needs: 'answer', signature_verified: true, mentioned: true, body: 'private question',
      refs: [ATTENTION_REF + 'mention=peer&mention=reader&responder=peer&responder=reader'],
    };
    const answer = {
      room: 'ops', to: 'ops', thread: 'review', ts, from: 'reader', marker: 'ANSWER',
      signature_verified: true, reply_to: 'q', body: 'private reply',
    };
    const bridges = new NamespaceBridges(config, connection => {
      const source = new CliBusSource(connection);
      vi.spyOn(source, 'callTool').mockImplementation(async name => {
        if (name === 'status') return { identity: { mailbox: 'reader' } };
        if (name === 'requests') return { pending: [{ id: 'partial', awaiting: ['peer'] }] };
        if (name === 'timeouts') return [{ id: 'late' }];
        if (name === 'inbox') return [
          // Both requests still have one responder outstanding. Only the
          // second profile is waiting for the current operator.
          { ...answer, id: 'valid', from: connection.profile === 'one' ? 'reader' : 'peer' },
          { ...answer, id: 'wrong', from: 'bystander' },
          { ...answer, id: 'progress', marker: 'PROGRESS' },
          { ...answer, id: 'wrong-thread', thread: 'other' },
          { ...answer, id: 'elsewhere', room: 'other', to: 'other' },
          { ...answer, id: 'direct', to: 'reader' },
          { ...answer, id: 'unsigned', signature_verified: false },
          { ...answer, id: 'wrong-question', reply_to: 'unrelated' },
          { ...question, id: 'q' }, { ...question, id: 'partial' }, { ...question, id: 'late' },
        ];
        return [];
      });
      return source;
    });
    try {
      await bridges.start();
      const { namespaces } = bridges.directory(config.configuredOperator);
      expect(namespaces.map(row => row.id)).toEqual(['one', 'two']);
      const metadata = { room: 'ops', ts, from: 'lead', requested: true };
      for (const row of namespaces) {
        expect(row.mentions).toEqual([
          { ...metadata, id: 'q', waiting: row.id === 'two' },
          { ...metadata, id: 'partial', waiting: false },
          { ...metadata, id: 'late', waiting: false },
        ]);
      }
    } finally {
      await bridges.stop();
    }
  });

  it('keeps overview, state, event streams and writes on the selected connection', async () => {
    for (const id of ['one', 'two']) {
      writeFileSync(join(dir, 'tap-' + id + '.jsonl'), JSON.stringify({
        seq: 1, kind: 'post', signature_verified: true,
        envelope: { id: 'tap', room: 'ops', to: 'ops', from: 'sender', body: 'tap-' + id },
      }) + '\n');
    }
    const f = await launch(loadConfig(settings()));
    try {
      for (const [prefix, id] of [['/api', 'two'], ['/api/namespaces/one', 'one']] as const) {
        for (const endpoint of ['snapshot', 'state', 'events?lastEventId=900']) {
          const data = await f.read(prefix + '/' + endpoint);
          expect(data.status).toBe(200);
          expect(data.body).toContain('"connectionId":"' + id + '"');
          expect(data.body).toContain('sensitive-' + id);
          expect(data.body).toContain('tap-' + id);
          expect(data.body).not.toContain('sensitive-' + (id === 'one' ? 'two' : 'one'));
          expect(data.body).not.toContain('tap-' + (id === 'one' ? 'two' : 'one'));
        }
        const result = await f.post(prefix + '/actions/ack?profile=unlisted', { id: 'q', profile: 'unlisted' });
        expect(result.status).toBe(200);
      }
      expect(f.commands).toEqual(['two/ack', 'one/ack']);
    } finally {
      await f.close();
    }
  });

  it('fails closed on invalid paths and positional flag injection', async () => {
    const f = await launch(loadConfig(settings()));
    try {
      for (const id of ['unknown', 'constructor', '', '%6fne', 'one%2F', '..', '%2e%2e', 'one/../..', 'one\\..\\..']) {
        const result = await f.post('/api/namespaces/' + id + '/actions/ack', { id: 'q' });
        expect(result.status).toBeGreaterThanOrEqual(400);
        expect(result.status).toBeLessThan(500);
      }
      expect((await f.read('/api/namespaces/missing/events')).status).toBe(404);
      expect((await f.post('/api/namespaces/one/actions/%', { id: 'q' })).status).toBe(400);
      expect((await f.post('/api/actions/ack', { id: '--profile=elsewhere' })).status).toBe(400);
      expect((await f.post('/api/namespaces/one/actions/room_invite', { room: 'ops', member: '--config=other' })).status).toBe(400);
      expect(f.commands).toEqual([]);
    } finally {
      await f.close();
    }
  });

  it('offers no personal inbox to a legacy read-only connection', async () => {
    const f = await launch(loadConfig({}));
    try {
      expect(JSON.parse((await f.read('/api/namespaces')).body)).toEqual({
        defaultId: 'default',
        namespaces: [{ id: 'default', namespace: null, busMode: 'local', connected: true, identity: null, mentions: [] }],
      });
      expect((await f.post('/api/namespaces/default/actions/ack', { id: 'q' })).status).toBe(403);
    } finally {
      await f.close();
    }
  });
});

describe('atomic profile hot-reload', () => {
  it('reloads added/removed profiles atomically without dropping unchanged bridges', async () => {
    writeProfile('three', '../state/three');
    const profilesFile = join(dir, 'profiles.json');
    writeFileSync(profilesFile, JSON.stringify({ profiles: ['one', 'two'], default: 'two' }));

    const env: NodeJS.ProcessEnv = {
      ...actor,
      AGENT_BUS_UI_PROFILES_FILE: profilesFile,
      AGENT_BUS_CONFIG: join(dir, 'config.json'),
      AGENT_BUS_UI_WIRETAP: join(dir, 'tap-{profile}.jsonl'),
    };
    const config = loadConfig(env);
    expect(config.profilesFile).toBe(profilesFile);
    expect(config.profile).toBe('two');

    const started: string[] = [];
    const stopped: string[] = [];
    const bridges = new NamespaceBridges(config, (connection) => {
      const source = new CliBusSource(connection);
      const id = connection.profile ?? 'default';
      vi.spyOn(source, 'start').mockImplementation(async () => {
        started.push(id);
      });
      vi.spyOn(source, 'stop').mockImplementation(async () => {
        stopped.push(id);
      });
      vi.spyOn(source, 'callTool').mockImplementation(async (name) => {
        if (name === 'status') return { identity: { mailbox: 'reader' }, backbone: { type: 'local' } };
        return [];
      });
      vi.spyOn(source, 'runCli').mockResolvedValue({});
      return source;
    });

    await bridges.start();
    try {
      const bridgeTwoBefore = bridges.get('two');
      expect(bridgeTwoBefore).toBeDefined();
      expect(bridges.get('one')).toBeDefined();
      expect(bridges.get('three')).toBeUndefined();
      expect(started).toEqual(['one', 'two']);

      // Swap: remove "one", keep "two" unchanged, add "three".
      writeFileSync(profilesFile, JSON.stringify({ profiles: ['two', 'three'], default: 'three' }));
      const result = await bridges.reloadFromFile(profilesFile);
      expect(result).toEqual({ ok: true, added: ['three'], removed: ['one'] });

      // Unchanged bridge "two" is the exact same instance and was never stopped or restarted.
      expect(bridges.get('two')).toBe(bridgeTwoBefore);
      expect(bridges.get('three')).toBeDefined();
      expect(bridges.get('one')).toBeUndefined();
      expect(bridges.get()).toBe(bridges.get('three'));
      expect(started).toEqual(['one', 'two', 'three']);
      expect(stopped).toEqual(['one']);
      expect(bridges.directory(config.configuredOperator).namespaces.map((n) => n.id)).toEqual(['two', 'three']);
    } finally {
      await bridges.stop();
    }
  });

  it('keeps existing bridges when profiles file is malformed', async () => {
    const profilesFile = join(dir, 'profiles.json');
    writeFileSync(profilesFile, JSON.stringify(['one', 'two']));

    const env: NodeJS.ProcessEnv = {
      ...actor,
      AGENT_BUS_UI_PROFILES_FILE: profilesFile,
      AGENT_BUS_CONFIG: join(dir, 'config.json'),
      AGENT_BUS_UI_WIRETAP: join(dir, 'tap-{profile}.jsonl'),
    };
    const config = loadConfig(env);
    const stopped: string[] = [];
    const bridges = new NamespaceBridges(config, (connection) => {
      const source = new CliBusSource(connection);
      const id = connection.profile ?? 'default';
      vi.spyOn(source, 'start').mockResolvedValue();
      vi.spyOn(source, 'stop').mockImplementation(async () => {
        stopped.push(id);
      });
      vi.spyOn(source, 'callTool').mockImplementation(async (name) => {
        if (name === 'status') return { identity: { mailbox: 'reader' }, backbone: { type: 'local' } };
        return [];
      });
      vi.spyOn(source, 'runCli').mockResolvedValue({});
      return source;
    });

    await bridges.start();
    try {
      const bridgeOne = bridges.get('one');
      const bridgeTwo = bridges.get('two');

      // 1. Malformed JSON.
      writeFileSync(profilesFile, '{not valid json');
      const badJson = await bridges.reloadFromFile(profilesFile);
      expect(badJson.ok).toBe(false);
      expect(badJson.added).toEqual([]);
      expect(badJson.removed).toEqual([]);
      expect(badJson.error).toBeTruthy();

      // 2. Profile missing explicit root.
      writeProfile('broken');
      writeFileSync(profilesFile, JSON.stringify(['one', 'broken']));
      const badRoot = await bridges.reloadFromFile(profilesFile);
      expect(badRoot.ok).toBe(false);
      expect(badRoot.error).toMatch(/explicit root/);

      // 3. Unreadable / missing file.
      const missing = await bridges.reloadFromFile(join(dir, 'does-not-exist.json'));
      expect(missing.ok).toBe(false);
      expect(missing.error).toBeTruthy();

      // Existing bridges are completely untouched and never stopped.
      expect(bridges.get('one')).toBe(bridgeOne);
      expect(bridges.get('two')).toBe(bridgeTwo);
      expect(stopped).toEqual([]);
    } finally {
      await bridges.stop();
    }
  });
});
