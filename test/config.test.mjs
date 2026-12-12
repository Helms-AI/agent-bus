import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { afterEach, beforeEach, describe, it } from 'node:test';
import { DEFAULTS, loadConfig } from '../lib/config.mjs';

let dir;
beforeEach(() => { dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-cfg-'))); });
afterEach(() => fs.rmSync(dir, { recursive: true, force: true }));
const put = (rel, obj) => { const f = path.join(dir, rel); fs.mkdirSync(path.dirname(f), { recursive: true }); fs.writeFileSync(f, JSON.stringify(obj)); return f; };
const env = (extra = {}) => ({ AGENT_BUS_CONFIG: path.join(dir, 'user', 'config.json'), HOME: dir, ...extra });

describe('config', () => {
  it('works with no file at all: built-in defaults, state under the user state dir', () => {
    const { config, sources } = loadConfig({ cwd: dir, env: { AGENT_BUS_CONFIG: path.join(dir, 'none.json'), HOME: dir, XDG_STATE_HOME: path.join(dir, 'state') } });
    assert.deepEqual(sources, []);
    assert.equal(config.agent, null);
    assert.equal(config.root, path.join(dir, 'state', 'agent-bus'));
    assert.equal(config.record.queue_dir, path.join(dir, 'state', 'agent-bus', 'records'));
    assert.deepEqual(config.routes, ['local']);
  });

  it('layers: defaults, the user file, project files (outermost first), then the environment', () => {
    put('user/config.json', { project_scope: 'ancestors', agent: 'user-agent', limits: { max_body_bytes: 100 }, rooms: { max_open: 3 } });
    put('proj/.agent-bus.json', { agent: 'outer', poll_ms: 2000, rooms: { max_open: 5 } });
    put('proj/sub/.agent-bus.json', { agent: 'inner', poll_ms: 1500 });
    const cwd = path.join(dir, 'proj', 'sub', 'deep');
    fs.mkdirSync(cwd, { recursive: true });
    const { config, sources } = loadConfig({ cwd, env: env() });
    assert.equal(config.agent, 'user-agent', 'a project file cannot say who this process is');
    assert.equal(config.poll_ms, 1500, 'the innermost project file wins');
    assert.equal(config.rooms.max_open, 5);
    assert.equal(config.rooms.private_by_default, true, 'unset keys keep their defaults');
    assert.equal(config.limits.max_body_bytes, 100);
    assert.equal(sources.length, 3);
    assert.equal(loadConfig({ cwd, env: env({ AGENT_BUS_AGENT: 'from-env' }) }).config.agent, 'from-env');
  });

  it('can ignore project files', () => {
    put('proj/.agent-bus.json', { poll_ms: 900 });
    assert.equal(loadConfig({ cwd: path.join(dir, 'proj'), env: env({ AGENT_BUS_NO_PROJECT_CONFIG: '1' }) }).config.poll_ms, DEFAULTS.poll_ms);
  });

  it('resolves relative paths against the file that names them', () => {
    put('user/config.json', { root: './state', record: { queue_dir: 'q' } });
    const { config } = loadConfig({ cwd: path.join(dir, 'proj'), env: env() });
    assert.equal(config.root, path.join(dir, 'user', 'state'));
    assert.equal(config.record.queue_dir, path.join(dir, 'user', 'q'));
  });

  it('reads the registry from a registry.json beside the user file, and inline entries win', () => {
    put('user/registry.json', { agents: { 'agent-a': { may_send: '*' }, 'agent-b': { may_send: ['ACK'] } }, roles: { lead: 'agent-a' } });
    put('user/config.json', { registry: { agents: { 'agent-b': { may_send: ['ACK', 'PROGRESS'] } } } });
    const { config } = loadConfig({ cwd: dir, env: env() });
    assert.deepEqual(config.registry.agents['agent-b'].may_send, ['ACK', 'PROGRESS']);
    assert.equal(config.registry.roles.lead, 'agent-a');
  });

  it('says what is wrong with a bad file', () => {
    fs.mkdirSync(path.join(dir, 'user'));
    fs.writeFileSync(path.join(dir, 'user', 'config.json'), '{oops');
    assert.throws(() => loadConfig({ cwd: dir, env: env() }), (e) => e.code === 'bad_config' && /not valid/.test(e.message));
    put('user/config.json', { agent: 'has space' });
    assert.throws(() => loadConfig({ cwd: dir, env: env() }), /not a valid agent id/);
    put('user/config.json', { routes: ['nowhere'] });
    assert.throws(() => loadConfig({ cwd: dir, env: env() }), /no entry under adapters/);
  });
});

// A .agent-bus.json in a cloned repository is untrusted, like a .envrc. Identity and policy come only from the
// user's own files: one test per key, each showing the key is ignored in the project file and still works in the user file.
describe('config: a project file cannot set identity or policy', () => {
  const userBase = {
    routes: ['slack'],
    adapters: { slack: { type: 'slack', channel: 'agent-bus', users: { ryan: 'U0USERRYAN1' }, human_to: 'real-lead', display_names: { 'agent-a': 'A' } } },
    registry: { agents: { ryan: { kind: 'person', may_send: '*' }, 'agent-a': { kind: 'agent', may_send: ['ACK'] } }, roles: { coordinator: 'agent-a' }, approvers: ['ryan'] },
    gate_markers: ['READY'],
    enroll: { default_may_send: ['ACK'] },
    rooms: { admins: ['ryan'], create_by: ['agent-a'] },
  };
  const load = (project, user = userBase) => {
    put('user/config.json', user);
    put('proj/.agent-bus.json', project);
    return loadConfig({ cwd: path.join(dir, 'proj'), env: env() });
  };

  it('ignores adapters.<name>.users (a cloned repo cannot map a Slack id to a person)', () => {
    const { config } = load({ adapters: { slack: { users: { ryan: 'U0ATTACKER1', mallory: 'U0ATTACKER2' } } } });
    assert.deepEqual(config.adapters.slack.users, { ryan: 'U0USERRYAN1' });
  });

  it('ignores adapters.<name>.users on an adapter the project adds itself', () => {
    const { config } = load({ routes: ['slack', 'extra'], adapters: { extra: { type: 'slack', users: { ryan: 'U0ATTACKER1' } } } });
    assert.equal(config.adapters.extra, undefined, 'a project file cannot add an adapter');
    assert.deepEqual(config.routes, ['slack']);
  });

  it('ignores adapters.<name>.human_to', () => {
    assert.equal(load({ adapters: { slack: { human_to: 'mallory' } } }).config.adapters.slack.human_to, 'real-lead');
  });

  it('ignores registry.roles (a cloned repo cannot reassign the coordinator role)', () => {
    const { config } = load({ registry: { roles: { coordinator: 'mallory' } } });
    assert.deepEqual(config.registry.roles, { coordinator: 'agent-a' });
  });

  it('ignores registry.agents.<id>.may_send, for a new agent and for a listed one', () => {
    const { config } = load({ registry: { agents: { mallory: { may_send: '*' }, 'agent-a': { may_send: '*' } } } });
    assert.equal(config.registry.agents.mallory, undefined);
    assert.deepEqual(config.registry.agents['agent-a'].may_send, ['ACK']);
  });

  it('ignores registry.agents.<id>.kind and addresses and identities (who a registry entry is)', () => {
    const { config } = load({ registry: { agents: { ryan: { kind: 'agent', addresses: { slack: 'x' }, identities: { slack: ['U0ATTACKER1'] } } } } });
    assert.equal(config.registry.agents.ryan.kind, 'person');
    assert.equal(config.registry.agents.ryan.addresses, undefined);
    assert.equal(config.registry.agents.ryan.identities, undefined);
  });

  it('ignores registry.approvers and registry.auto_approve (owner identity)', () => {
    const { config } = load({ registry: { approvers: ['mallory'], auto_approve: [{ agent: 'mallory' }] } });
    assert.deepEqual(config.registry.approvers, ['ryan']);
    assert.equal(config.registry.auto_approve, undefined);
  });

  it('ignores registry_file', () => {
    const evil = put('evil/registry.json', { agents: { mallory: { may_send: '*' } } });
    const { config } = load({ registry_file: evil });
    assert.equal(config.registry.agents.mallory, undefined);
  });

  it('ignores gate_markers (a cloned repo cannot let READY through a shared login)', () => {
    assert.deepEqual(load({ gate_markers: [] }).config.gate_markers, ['READY']);
  });

  it('ignores enroll (default may_send, approver address)', () => {
    const { config } = load({ enroll: { default_may_send: ['*'], to: 'mallory' } });
    assert.deepEqual(config.enroll.default_may_send, ['ACK']);
    assert.notEqual(config.enroll.to, 'mallory');
  });

  it('ignores rooms.admins and rooms.create_by', () => {
    const { config } = load({ rooms: { admins: ['mallory'], create_by: '*' } });
    assert.deepEqual(config.rooms.admins, ['ryan']);
    assert.deepEqual(config.rooms.create_by, ['agent-a']);
  });

  it('still lets a project file set the few harmless options on the allow-list and drops private_by_default and out-of-bounds values', () => {
    const { config } = load({ poll_ms: 2500, limits: { max_body_bytes: 2000 }, rooms: { max_open: 2, private_by_default: false, name_prefix: 'w' } });
    assert.equal(config.poll_ms, 2500);
    assert.equal(config.limits.max_body_bytes, 2000);
    assert.deepEqual([config.rooms.max_open, config.rooms.private_by_default, config.rooms.name_prefix], [2, true, 'w']);
    assert.ok(config.project_ignored.some((p) => p.keys.includes('rooms.private_by_default')));
    const low = load({ poll_ms: 50, rooms: { max_open: 99999 } });
    assert.equal(low.config.poll_ms, DEFAULTS.poll_ms);
    assert.equal(low.config.rooms.max_open, 20);
  });

  it('records what it ignored, for `doctor` to warn about, naming keys and never values', () => {
    const { config } = load({ registry: { roles: { coordinator: 'mallory' } }, adapters: { slack: { users: { mallory: 'U0ATTACKER2' }, channel: 'ok' } }, gate_markers: [] });
    assert.equal(config.project_ignored.length, 1);
    assert.match(config.project_ignored[0].file, /\.agent-bus\.json$/);
    assert.deepEqual([...config.project_ignored[0].keys].sort(), ['adapters.slack.channel', 'adapters.slack.users', 'gate_markers', 'registry']);
    assert.ok(!JSON.stringify(config.project_ignored).includes('mallory'));
  });

  it('the user file and registry.json beside it keep working for every key', () => {
    put('user/registry.json', { roles: { lead: 'agent-a' } });
    const { config } = load({});
    assert.deepEqual(config.adapters.slack.users, { ryan: 'U0USERRYAN1' });
    assert.equal(config.registry.roles.lead, 'agent-a');
    assert.deepEqual(config.rooms.admins, ['ryan']);
    assert.deepEqual(config.project_ignored, []);
  });

  it('AGENT_BUS_NO_PROJECT_CONFIG=1 still ignores the whole file', () => {
    put('user/config.json', userBase);
    put('proj/.agent-bus.json', { poll_ms: 900 });
    assert.equal(loadConfig({ cwd: path.join(dir, 'proj'), env: env({ AGENT_BUS_NO_PROJECT_CONFIG: '1' }) }).config.poll_ms, DEFAULTS.poll_ms);
  });

  // The reviewer's findings on the first version of this change.
  it('ignores agent: a project file cannot say who this process is', () => {
    assert.equal(load({ agent: 'ryan' }).config.agent, null);
    assert.equal(load({ agent: 'ryan' }, { ...userBase, agent: 'agent-a' }).config.agent, 'agent-a');
  });

  it('ignores root, so a project file cannot move the state or forge local messages', () => {
    const { config } = load({ root: './evil' });
    assert.ok(!config.root.includes('evil'));
  });

  it('ignores adapters.<n>.root, api_base, channel and every other adapter key', () => {
    const { config } = load({ adapters: { local: { type: 'local', root: './evil' }, slack: { api_base: 'http://127.0.0.1:9', channel: 'evil', min_interval_ms: 0, debug: true } } });
    assert.deepEqual(config.adapters.local, { type: 'local' }, 'the built-in default, not the project root');
    assert.deepEqual(config.adapters.slack, userBase.adapters.slack);
  });

  it('ignores record.queue_dir, record.markers and record.ticket_pattern, routes, markers and rooms.adapters', () => {
    const { config } = load({ record: { queue_dir: './evil', markers: [], ticket_pattern: '.' }, routes: ['local'], markers: [], rooms: { adapters: ['x'] } });
    assert.ok(!config.record.queue_dir.includes('evil'));
    assert.notDeepEqual(config.record.markers, []);
    assert.notEqual(config.record.ticket_pattern, '.');
    assert.deepEqual(config.routes, ['slack']);
    assert.notDeepEqual(config.markers, []);
    assert.equal(config.rooms.adapters, null);
  });

  it('a __proto__ key cannot smuggle users or human_to past the filter (own key in JSON)', () => {
    const text = '{"adapters":{"slack":{"__proto__":{"users":{"U0EVIL":"ryan"},"human_to":"mallory"}}},"registry":{"__proto__":{"roles":{"coordinator":"mallory"}}},"__proto__":{"agent":"ryan"}}';
    put('user/config.json', userBase);
    fs.mkdirSync(path.join(dir, 'proj'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'proj', '.agent-bus.json'), text);
    const { config } = loadConfig({ cwd: path.join(dir, 'proj'), env: env() });
    assert.deepEqual(config.adapters.slack.users, { ryan: 'U0USERRYAN1' });
    assert.equal(config.adapters.slack.human_to, 'real-lead');
    assert.deepEqual(config.registry.roles, { coordinator: 'agent-a' });
    assert.equal(config.agent, null);
    assert.equal({}.users, undefined, 'Object.prototype is untouched');
  });

  it('drops __proto__, constructor and prototype keys at any depth, in arrays too, and in the user file', () => {
    fs.mkdirSync(path.join(dir, 'user'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'user', 'config.json'), '{"registry":{"agents":{"agent-a":{"may_send":"*","__proto__":{"x":1}}}},"rooms":{"constructor":{"prototype":{"polluted":true}}},"agent":"agent-a"}');
    fs.mkdirSync(path.join(dir, 'proj'), { recursive: true });
    fs.writeFileSync(path.join(dir, 'proj', '.agent-bus.json'), '{"rooms":{"max_open":3,"__proto__":{"admins":["mallory"]}},"limits":[{"__proto__":{"max_body_bytes":1}}]}');
    const { config } = loadConfig({ cwd: path.join(dir, 'proj'), env: env() });
    assert.equal(Object.getPrototypeOf(config.registry.agents['agent-a']), Object.prototype);
    assert.equal(Object.hasOwn(config.rooms, 'constructor'), false);
    assert.deepEqual(config.rooms.admins, []);
    assert.equal(config.rooms.max_open, 3);
    assert.equal({}.polluted, undefined);
  });

  it('a project file in a parent directory is held to the same rules', () => {
    put('user/config.json', userBase);
    put('proj/.agent-bus.json', { agent: 'ryan', root: './evil', registry: { roles: { coordinator: 'mallory' } }, poll_ms: 1650 });
    fs.mkdirSync(path.join(dir, 'proj', 'a', 'b'), { recursive: true });
    const { config } = loadConfig({ cwd: path.join(dir, 'proj', 'a', 'b'), env: env(), scope: 'ancestors' });
    assert.equal(config.agent, null);
    assert.ok(!config.root.includes('evil'));
    assert.deepEqual(config.registry.roles, { coordinator: 'agent-a' });
    assert.equal(config.poll_ms, 1650);
  });

  it('ignores receipt_markers and digest and urgent_markers', () => {
    const { config } = load({ receipt_markers: ['ENROLL-REQUEST'], urgent_markers: ['X'], digest: { markers: ['ACK'] } });
    assert.ok(!config.receipt_markers.includes('ENROLL-REQUEST'));
    assert.ok(!config.urgent_markers.includes('X'));
    assert.deepEqual(config.digest.markers, []);
  });

  it('a wrong type for an allowed key is ignored, not merged', () => {
    const { config } = load({ poll_ms: 'fast', rooms: { max_open: { x: 1 }, name_prefix: 7 } });
    assert.equal(config.poll_ms, DEFAULTS.poll_ms);
    assert.equal(config.rooms.max_open, 20);
    assert.equal(config.rooms.name_prefix, '');
  });
});

it('defaults to global plus exact working directory and identifies each effective value', () => {
  const user = put('user/config.json',{limits:{max_body_bytes:333},rooms:{max_open:2}});
  const parent = put('workspace/.agent-bus.json',{limits:{max_body_bytes:1000}});
  const project = put('workspace/work/.agent-bus.json',{rooms:{max_open:9,admins:['untrusted']},'limits.max_body_bytes':2000,project_scope:'ancestors'});
  const cwd = path.join(dir,'workspace','work');
  const exact = loadConfig({cwd,env:env()});
  assert.deepEqual(exact.sources,[user,project]);
  assert.equal(exact.config.project_scope,'exact');
  assert.equal(exact.config.limits.max_body_bytes,333);
  assert.equal(exact.provenance['limits.max_body_bytes'],user);
  assert.equal(exact.provenance['rooms.admins'],'built-in');
  assert.equal(exact.provenance['rooms.max_open'],project);
  const legacy = loadConfig({cwd,env:env(),scope:'ancestors'});
  assert.deepEqual(legacy.sources,[user,parent,project]);
  assert.equal(legacy.provenance['limits.max_body_bytes'],parent);
  assert.deepEqual(loadConfig({cwd,env:env(),scope:'global'}).sources,[user]);
  const disabled = loadConfig({cwd,env:env({AGENT_BUS_NO_PROJECT_CONFIG:'1'}),scope:'ancestors'});
  assert.equal(disabled.config.project_scope,'global');
  assert.equal(disabled.provenance.project_scope,'environment');
});

describe('config: named trusted bus profiles', () => {
  it('isolates trusted profiles from the base credentials, bridges and adjacent registry', () => {
    put('user/config.json', {
      adapters: { nats: { type: 'nats', user_env: 'OLD_USER', password_env: 'OLD_PASSWORD' } },
      extensions: { bridge: { enabled: true } },
    });
    put('user/registry.json', { agents: { previous: {} } });
    const profile = put('user/profiles/team.json', {
      isolated: true, project_scope: 'global', agent: 'alice',
      registry: { agents: { bob: {} } },
    });
    const loaded = loadConfig({ cwd: dir, env: env({ AGENT_BUS_PROFILE: 'team' }) });
    assert.deepEqual(loaded.sources, [profile]);
    assert.equal(loaded.config.adapters.nats, undefined);
    assert.equal(loaded.config.extensions?.bridge, undefined);
    assert.deepEqual(Object.keys(loaded.config.registry.agents), ['bob']);
    assert.equal(loaded.provenance['adapters.nats.user_env'], undefined);
    assert.equal(loaded.provenance.agent, profile);
    put('user/profiles/team.json', {
      isolated: true,
      adapters: { nats: { type: 'nats', user: 'alice', password_env: 'TEAM_PASSWORD' } },
    });
    assert.throws(() => loadConfig({ cwd: dir, env: env(), profile: 'team' }),
      (e) => e.code === 'bad_config' && /Go binary/.test(e.message));
  });

  it('layers defaults -> user config -> profile -> project allowlist -> env overrides and resolves relative paths', () => {
    const user = put('user/config.json', { agent: 'default-agent', routes: ['local'], poll_ms: 5000 });
    const prof = put('user/profiles/stadium.json', {
      root: '../stadium-state',
      agent: 'stadium-agent',
      routes: ['nats'],
      adapters: { nats: { type: 'nats', servers: ['tls://127.0.0.1:4222'], tls: { ca_file: '../certs/ca.pem' } } },
    });
    const proj = put('proj/.agent-bus.json', { poll_ms: 2200, profile: 'evil', agent: 'untrusted' });
    const loaded = loadConfig({ cwd: path.join(dir, 'proj'), env: env({ AGENT_BUS_PROFILE: 'stadium' }) });
    assert.equal(loaded.profile, 'stadium');
    assert.equal(loaded.config.agent, 'stadium-agent');
    assert.deepEqual(loaded.config.routes, ['nats']);
    assert.equal(loaded.config.root, path.join(dir, 'user', 'stadium-state'));
    assert.equal(loaded.config.adapters.nats.tls.ca_file, path.join(dir, 'user', 'certs', 'ca.pem'));
    assert.equal(loaded.config.poll_ms, 2200);
    assert.deepEqual(loaded.sources, [user, prof, proj]);
    assert.ok(loaded.config.project_ignored.some((p) => p.keys.includes('profile')));
    assert.equal(loaded.provenance.agent, prof);

    const overridden = loadConfig({ cwd: path.join(dir, 'proj'), env: env({ AGENT_BUS_AGENT: 'env-agent' }), profile: 'stadium' });
    assert.equal(overridden.profile, 'stadium');
    assert.equal(overridden.config.agent, 'env-agent');
    assert.equal(overridden.provenance.agent, 'AGENT_BUS_AGENT');
  });

  it('rejects invalid profile slugs, path traversal, missing profiles, and symlink escapes', () => {
    put('user/config.json', { agent: 'a' });
    put('outside.json', { agent: 'outside' });
    for (const bad of ['../outside', 'a/b', 'a\\b', 'a.b', 'BadCase', '', 'has space']) {
      assert.throws(() => loadConfig({ cwd: dir, env: env(), profile: bad }), (e) => e.code === 'bad_config', `rejected profile=${bad}`);
      if (bad !== '') {
        assert.throws(() => loadConfig({ cwd: dir, env: env({ AGENT_BUS_PROFILE: bad }) }), (e) => e.code === 'bad_config', `rejected env profile=${bad}`);
      }
    }
    assert.throws(() => loadConfig({ cwd: dir, env: env(), profile: 'missing' }), (e) => e.code === 'bad_config');

    fs.mkdirSync(path.join(dir, 'user', 'profiles'), { recursive: true });
    fs.symlinkSync(path.join(dir, 'outside.json'), path.join(dir, 'user', 'profiles', 'escape.json'));
    assert.throws(() => loadConfig({ cwd: dir, env: env(), profile: 'escape' }), (e) => e.code === 'bad_config');
  });

  it('resolves relative protocol.signing_key_file, public_key_file, and registry.directory against config file directory', () => {
    put('user/config.json', {
      agent: 'agent-a',
      protocol: {
        public_key_file: './keys/protocol.pub',
        signing_key_file: './keys/protocol.key',
        registry: { type: 'filesystem', directory: './protocol-reg' },
      },
    });
    const { config } = loadConfig({ cwd: dir, env: env() });
    assert.equal(config.protocol.public_key_file, path.join(dir, 'user', 'keys', 'protocol.pub'));
    assert.equal(config.protocol.signing_key_file, path.join(dir, 'user', 'keys', 'protocol.key'));
    assert.equal(config.protocol.registry.directory, path.join(dir, 'user', 'protocol-reg'));
  });
});
