import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { BusError } from './errors.mjs';
import { validateProtocolConfig } from './protocol-config.mjs';
import { validateIdentityConfig } from './identity-config.mjs';
import { validateExtensionsConfig } from './extension-config.mjs';
import { NEVER_RECORD_MARKERS, DEFAULT_GATE_MARKERS, DEFAULT_MARKERS, DEFAULT_RECEIPT_MARKERS, DEFAULT_RECORD_MARKERS, DEFAULT_URGENT_MARKERS } from './markers.mjs';
import { validateRules } from './enroll-auto.mjs';
import { validateNatsConfig } from './nats-client.mjs';
import { deepMerge, dropUnsafeKeys, expandHome, isPlainObject } from './util.mjs';

/**
 * Configuration comes from files the user owns. Every programme value (agent names, thread
 * keys, the allowlist, quiet hours, queue paths) lives here; none is in the code.
 *
 * Layers, later wins (objects merge, lists and values replace):
 *   1. built-in defaults
 *   2. the user file: $AGENT_BUS_CONFIG, else $XDG_CONFIG_HOME/agent-bus/config.json,
 *      else ~/.config/agent-bus/config.json
 *   3. `.agent-bus.json` in the working folder; ancestors only under explicit project_scope
 *      (skipped with global scope or AGENT_BUS_NO_PROJECT_CONFIG=1)
 *   4. environment: AGENT_BUS_AGENT, AGENT_BUS_ROOT
 *
 * A `registry_file` (default: registry.json beside the user file, if present) is merged under
 * the inline `registry`.
 */
export const PROJECT_FILE = '.agent-bus.json';
export const PROFILE_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;

export function validateProfileName(name) {
  if (typeof name !== 'string' || !PROFILE_RE.test(name)) {
    throw new BusError('bad_config', 'profile name must be a lowercase slug (1-64 characters: a-z, 0-9, -, _)');
  }
  return name;
}

export function profileConfigPath(userFile, name) {
  validateProfileName(name);
  return path.join(path.dirname(userFile), 'profiles', `${name}.json`);
}

export function defaultConfigPath(env = process.env) {
  if (env.AGENT_BUS_CONFIG) return expandHome(env.AGENT_BUS_CONFIG);
  const base = env.XDG_CONFIG_HOME ? expandHome(env.XDG_CONFIG_HOME) : path.join(os.homedir(), '.config');
  return path.join(base, 'agent-bus', 'config.json');
}

export function defaultRoot(env = process.env) {
  if (env.AGENT_BUS_ROOT) return expandHome(env.AGENT_BUS_ROOT);
  const base = env.XDG_STATE_HOME ? expandHome(env.XDG_STATE_HOME) : path.join(os.homedir(), '.local', 'state');
  return path.join(base, 'agent-bus');
}

export const DEFAULTS = Object.freeze({
  agent: null,
  root: null, // filled from defaultRoot
  project_scope: 'exact',
  retention: { days: null, replay_days: 30 },
  routes: ['local'],
  adapters: { local: { type: 'local' } },
  extensions: {},
  mailbox: { type: 'filesystem' },
  markers: [...DEFAULT_MARKERS],
  gate_markers: [...DEFAULT_GATE_MARKERS],
  urgent_markers: [...DEFAULT_URGENT_MARKERS],
  receipt_markers: [...DEFAULT_RECEIPT_MARKERS], // an agent's markers that `watch --auto-receipt` answers with an ACK (a person's messages always get one)
  limits: { max_body_bytes: 16384 },
  ttl_defaults: {}, // marker -> seconds: the answer deadline given to a needs=answer message sent with no --ttl (e.g. { "QUESTION": 600 }). User config only
  record: { markers: [...DEFAULT_RECORD_MARKERS], queue_dir: null, ticket_pattern: '^[A-Z][A-Z0-9]+-[0-9]+$' },
  registry: { agents: {}, roles: {} }, // `approvers` (a list of ids) is read from here too; no default here, so a registry file's list is not overwritten
  registry_file: null,
  enroll: { to: null, replace_after_s: null, max_blob_bytes: 3000, default_may_send: ['ACK', 'QUESTION', 'ANSWER', 'PROGRESS', 'EVIDENCE', 'BLOCKED'] },
  rooms: {
    adapters: null, // null: the same adapters as `routes`
    create_by: '*',
    admins: [],
    name_prefix: '',
    name_pattern: '^[a-z0-9][a-z0-9-]{0,79}$',
    max_open: 20,
    private_by_default: true,
    archive_on_markers: [],
    max_idle_hours: null,
  },
  digest: { markers: [], interval_minutes: 15 },
  poll_ms: 30000,
});

const PATH_KEYS = [
  ['root'],
  ['registry_file'],
  ['record', 'queue_dir'],
  ['identity', 'directory'],
  ['protocol', 'public_key_file'],
  ['protocol', 'signing_key_file'],
  ['protocol', 'registry', 'directory'],
];

function resolvePaths(obj, baseDir) {
  const out = structuredClone(obj);
  const fix = (v) => (typeof v === 'string' ? path.resolve(baseDir, expandHome(v)) : v);
  for (const keys of PATH_KEYS) {
    let o = out;
    for (const k of keys.slice(0, -1)) o = isPlainObject(o) ? o[k] : undefined;
    if (isPlainObject(o) && keys.at(-1) in o) o[keys.at(-1)] = fix(o[keys.at(-1)]);
  }
  for (const a of Object.values(out.adapters ?? {})) if (isPlainObject(a) && typeof a.root === 'string') a.root = fix(a.root);
  for (const ext of Object.values(out.extensions ?? {})) if (isPlainObject(ext) && typeof ext.path === 'string') ext.path = fix(ext.path);
  for (const cfg of [...Object.values(out.adapters ?? {}), out.mailbox, out.identity?.directory, out.protocol?.registry]) {
    if (cfg?.type !== 'nats') continue;
    if (cfg.enrollment_credentials_dir) cfg.enrollment_credentials_dir = fix(cfg.enrollment_credentials_dir);
    if (isPlainObject(cfg.tls)) for (const k of ['ca_file', 'cert_file', 'key_file']) if (cfg.tls[k]) cfg.tls[k] = fix(cfg.tls[k]);
  }
  return out;
}

function readConfigFile(file) {
  let text;
  try {
    text = fs.readFileSync(file, 'utf8');
  } catch (err) {
    if (err.code === 'ENOENT') return null;
    throw new BusError('bad_config', `cannot read ${file}: ${err.message}`);
  }
  try {
    const parsed = JSON.parse(text);
    if (!isPlainObject(parsed)) throw new Error('top level must be an object');
    return resolvePaths(dropUnsafeKeys(parsed), path.dirname(file));
  } catch (err) {
    throw new BusError('bad_config', `${file} is not valid: ${err.message}`);
  }
}

/**
 * What a project .agent-bus.json MAY set: an allow-list, because a repository you cloned is untrusted
 * (like a .envrc). Everything else is dropped from the project layer: who anyone is (agent, registry,
 * adapters' users and human_to), what they may do, where state lives (root, queue_dir, adapter roots),
 * where tokens go (api_base) and anything else that changes behaviour (routes, markers, record settings).
 * Those come only from the user's own config file and the registry.json beside it.
 * Each entry is a path and the type its value must have; a value of another type is dropped.
 */
export const PROJECT_ALLOWED = Object.freeze([
  [['poll_ms'], 'number'],
  [['limits', 'max_body_bytes'], 'number'],
  [['rooms', 'max_open'], 'number'],
  [['rooms', 'name_prefix'], 'string'],
]);

const isAllowedPath = (p) => PROJECT_ALLOWED.some(([a]) => a.join('.') === p);
const isAllowedPrefix = (p) => PROJECT_ALLOWED.some(([a]) => a.join('.').startsWith(`${p}.`));

function validProjectValue(p, v) {
  if (p === 'poll_ms') return typeof v === 'number' && Number.isFinite(v) && v >= 1000 && v <= 3_600_000;
  if (p === 'limits.max_body_bytes') return Number.isInteger(v) && v >= 1 && v <= 1_048_576;
  if (p === 'rooms.max_open') return Number.isInteger(v) && v >= 1 && v <= 1000;
  if (p === 'rooms.name_prefix') return typeof v === 'string' && /^[a-z0-9-]{0,32}$/.test(v);
  return false;
}

/**
 * Reduce a parsed project layer to the allow-list. Returns { kept, ignored }: `ignored` lists the dotted
 * names of what was dropped (key names only, never values; adapters are listed as adapters.<name>.<key>).
 */
export function filterProjectLayer(layer) {
  const kept = {};
  const ignored = [];
  const walk = (obj, prefix, into) => {
    for (const [k, v] of Object.entries(obj)) {
      const p = prefix ? `${prefix}.${k}` : k;
      if (k.includes('.')) {
        ignored.push(p);
      } else if (isAllowedPath(p)) {
        if (validProjectValue(p, v)) into[k] = v; else ignored.push(p);
      } else if (isAllowedPrefix(p) && isPlainObject(v)) {
        const child = {};
        walk(v, p, child);
        if (Object.keys(child).length) into[k] = child;
      } else if (p === 'adapters' && isPlainObject(v)) {
        for (const [n, a] of Object.entries(v)) {
          if (isPlainObject(a) && Object.keys(a).length) for (const key of Object.keys(a)) ignored.push(`adapters.${n}.${key}`);
          else ignored.push(`adapters.${n}`);
        }
      } else if (p === 'extensions' && isPlainObject(v)) {
        for (const [n, ext] of Object.entries(v)) {
          if (isPlainObject(ext) && Object.keys(ext).length) for (const key of Object.keys(ext)) ignored.push(`extensions.${n}.${key}`);
          else ignored.push(`extensions.${n}`);
        }
      } else ignored.push(p);
    }
  };
  walk(layer, '', kept);
  return { kept, ignored };
}

export function findProjectFiles(cwd, scope = 'exact') {
  if (scope === 'global') return [];
  if (scope !== 'exact' && scope !== 'ancestors') throw new BusError('bad_config', 'project_scope must be global, exact or ancestors');
  const found = [];
  let dir = path.resolve(cwd);
  for (;;) {
    const f = path.join(dir, PROJECT_FILE);
    if (fs.existsSync(f)) found.unshift(f);
    if (scope === 'exact') break;
    const up = path.dirname(dir);
    if (up === dir) break;
    dir = up;
  }
  return found;
}

function readTrustedProfileFile(file, profilesDir) {
  let st;
  try {
    st = fs.lstatSync(file);
  } catch (err) {
    if (err.code === 'ENOENT') throw new BusError('bad_config', `profile file ${file} does not exist`);
    throw new BusError('bad_config', `cannot read ${file}: ${err.message}`);
  }
  if (st.isSymbolicLink()) {
    const resolvedDir = fs.realpathSync(profilesDir);
    const resolvedFile = fs.realpathSync(file);
    if (!resolvedFile.startsWith(resolvedDir + path.sep)) {
      throw new BusError('bad_config', `profile file ${file} may not link outside ${profilesDir}`);
    }
  } else if (!st.isFile()) {
    throw new BusError('bad_config', `profile file ${file} must be a regular file`);
  }
  return readConfigFile(file);
}

/**
 * Config-resolution Decorator (GoF Decorator / EIP Channel Adapter) layering a named
 * trusted user profile (`<userConfigDir>/profiles/<name>.json`) over the base config
 * and beneath explicit environment overrides.
 */
function applyProfileDecorator({ cfg, userFile, profile, env, note, sources, provenance }) {
  const selected = profile !== undefined
    ? validateProfileName(profile)
    : (env.AGENT_BUS_PROFILE !== undefined && env.AGENT_BUS_PROFILE !== ''
      ? validateProfileName(env.AGENT_BUS_PROFILE)
      : null);
  if (!selected) return { cfg, profile: null };
  const file = profileConfigPath(userFile, selected);
  const layer = readTrustedProfileFile(file, path.dirname(file));
  const isolated = layer.isolated === true;
  if (isolated) {
    // The Go CLI can use an explicit login. This client only supports a
    // username environment variable, which must never come from another profile.
    if (layer.adapters?.nats?.user && !layer.adapters.nats.user_env) {
      throw new BusError('bad_config', 'Use the agent-bus Go binary for invite profiles with an explicit NATS login.');
    }
    cfg = structuredClone(DEFAULTS);
    sources.length = 0;
    for (const key of Object.keys(provenance)) delete provenance[key];
    note(DEFAULTS, 'built-in');
  }
  const merged = deepMerge(cfg, layer);
  note(layer, file);
  sources.push(file);
  return { cfg: merged, profile: selected, isolated };
}

/** Load and merge every layer. Returns { config, sources, provenance, profile }. */
export function loadConfig({ cwd = process.cwd(), env = process.env, scope, profile } = {}) {
  const sources = [];
  const projectFiles = [];
  const projectIgnored = [];
  let cfg = structuredClone(DEFAULTS);
  const provenance = {};
  function note(value, source, prefix = '', overwrite = true) {
    if (isPlainObject(value) && Object.keys(value).length) {
      for (const [k,v] of Object.entries(value)) note(v, source, prefix ? prefix+'.'+k : k, overwrite);
    } else if (overwrite || !(prefix in provenance)) provenance[prefix] = source;
  }
  note(DEFAULTS, 'built-in');
  const userFile = defaultConfigPath(env);
  const user = readConfigFile(userFile);
  if (user) { cfg = deepMerge(cfg, user); note(user,userFile); sources.push(userFile); }
  const decorated = applyProfileDecorator({ cfg, userFile, profile, env, note, sources, provenance });
  cfg = decorated.cfg;
  const activeProfile = decorated.profile;
  const projectScope = env.AGENT_BUS_NO_PROJECT_CONFIG === '1' ? 'global' : scope ?? env.AGENT_BUS_PROJECT_SCOPE ?? cfg.project_scope;
  if (!['global','exact','ancestors'].includes(projectScope)) throw new BusError('bad_config','project_scope must be global, exact or ancestors');
  if (projectScope !== 'global') {
    for (const f of findProjectFiles(cwd, projectScope)) {
      if (path.resolve(f) === path.resolve(userFile)) continue;
      const layer = readConfigFile(f);
      if (layer) {
        // A project file is like a repository's .envrc: it never says who anyone is or what they may do. Identity and policy
        // come only from the user's own files (see PROJECT_ALLOWED). What was ignored is recorded, by key, for `doctor`.
        const { kept, ignored: keys } = filterProjectLayer(layer);
        cfg = deepMerge(cfg, kept);
        if (Object.keys(kept).length) note(kept, f);
        sources.push(f);
        projectFiles.push(f);
        if (keys.length) projectIgnored.push({ file: f, keys });
      }
    }
  }
  cfg.project_scope = projectScope;
  if (env.AGENT_BUS_NO_PROJECT_CONFIG === '1') provenance.project_scope = 'environment';
  else if (scope) provenance.project_scope = 'command line';
  else if (env.AGENT_BUS_PROJECT_SCOPE) provenance.project_scope = 'environment';
  if (env.AGENT_BUS_AGENT) { cfg.agent = env.AGENT_BUS_AGENT; provenance.agent = 'AGENT_BUS_AGENT'; }
  if (env.AGENT_BUS_ROOT) { cfg.root = defaultRoot(env); provenance.root = 'AGENT_BUS_ROOT'; }
  cfg.root = cfg.root ?? defaultRoot(env);
  cfg.record.queue_dir = cfg.record.queue_dir ?? path.join(cfg.root, 'records');

  const regFile = cfg.registry_file ?? path.join(path.dirname(userFile), 'registry.json');
  const reg = decorated.isolated && !cfg.registry_file ? null : readConfigFile(regFile);
  if (reg) {
    cfg.registry = deepMerge(reg, cfg.registry);
    note({registry:reg},regFile,'',false);
    sources.push(regFile);
  } else if (cfg.registry_file) {
    throw new BusError('bad_config', `registry_file ${cfg.registry_file} does not exist`);
  }
  cfg.registry = { agents: {}, roles: {}, approvers: [], ...cfg.registry };
  cfg.project_ignored = projectIgnored; // [{ file, keys }]: identity and policy keys a project file set and the loader dropped (key names only)
  cfg.project_files = projectFiles; // automatic approval refuses to run while any project file shaped this config (see enroll.mjs)
  validateConfig(cfg);
  return { config: cfg, sources, provenance, profile: activeProfile };
}

export function validateConfig(cfg) {
  const bad = (m) => { throw new BusError('bad_config', m); };
  if (!isPlainObject(cfg.mailbox) || !['filesystem', 'nats'].includes(cfg.mailbox.type)) bad('mailbox.type must be filesystem or nats');
  if (cfg.mailbox.type === 'nats') validateNatsConfig(cfg.mailbox);
  for (const [name, adapter] of Object.entries(cfg.adapters ?? {})) {
    if ((adapter?.type ?? name) === 'nats') validateNatsConfig(adapter);
  }
  if (cfg.agent !== null && !/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(cfg.agent)) bad(`agent "${cfg.agent}" is not a valid agent id`);
  if (!Array.isArray(cfg.routes) || cfg.routes.length === 0) bad('routes must be a non-empty list of adapter names');
  for (const r of cfg.routes) if (!cfg.adapters[r]) bad(`route "${r}" has no entry under adapters`);
  if (!Array.isArray(cfg.markers)) bad('markers must be a list');
  if (!isPlainObject(cfg.ttl_defaults) || !Object.values(cfg.ttl_defaults).every((v) => Number.isInteger(v) && v > 0)) bad('ttl_defaults must be an object of marker -> a positive whole number of seconds');
  if (!Array.isArray(cfg.receipt_markers) || !cfg.receipt_markers.every((m) => typeof m === 'string')) bad('receipt_markers must be a list of markers');
  if (!isPlainObject(cfg.registry.agents)) bad('registry.agents must be an object');
  for (const [id, a] of Object.entries(cfg.registry.agents)) {
    if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(id)) bad(`registry agent id "${id}" is not valid`);
    const ms = a.may_send;
    if (ms !== undefined && ms !== '*' && !Array.isArray(ms)) bad(`registry.agents.${id}.may_send must be "*" or a list`);
  }
  if (!Array.isArray(cfg.registry.approvers) || !cfg.registry.approvers.every((a) => typeof a === 'string' && /^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(a))) bad('registry.approvers must be a list of agent ids');
  for (const m of NEVER_RECORD_MARKERS) if (cfg.record.markers.includes(m)) bad(`record.markers may not include ${m}: it carries a sealed credential and is never mirrored to a ticket`);
  const hold = cfg.enroll?.replace_after_s;
  if (hold !== undefined && hold !== null && !(Number.isInteger(hold) && hold >= 0 && hold <= 86_400)) bad('enroll.replace_after_s must be null or a whole number of seconds from 0 to 86400');
  const approverKeys = cfg.enroll?.approver_keys;
  if (approverKeys !== undefined) {
    if (!isPlainObject(approverKeys)) bad('enroll.approver_keys must be an object mapping approver ids to 64-hex public keys');
    for (const [id, keys] of Object.entries(approverKeys)) {
      if (!/^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$/.test(id)) bad(`enroll.approver_keys.${id} is not a valid agent id`);
      const list = Array.isArray(keys) ? keys : [keys];
      if (!list.length || !list.every((k) => typeof k === 'string' && /^[0-9a-f]{64}$/.test(k))) {
        bad(`enroll.approver_keys.${id} must be a 64-hex Ed25519 public key or a non-empty list of them`);
      }
    }
  }
  validateRules(cfg.registry.auto_approve);
  validateIdentityConfig(cfg);
  validateProtocolConfig(cfg);
  validateExtensionsConfig(cfg);
  if (!(cfg.retention?.days === null || Number.isInteger(cfg.retention?.days) && cfg.retention.days >= 0) ||
      !Number.isInteger(cfg.retention?.replay_days) || cfg.retention.replay_days < 1) bad('retention needs nonnegative days (or null) and positive replay_days');
  if (!Array.isArray(cfg.digest?.markers) || !Number.isFinite(cfg.digest.interval_minutes) || cfg.digest.interval_minutes <= 0) bad('digest needs markers and a positive interval_minutes');
  if (!Number.isFinite(cfg.poll_ms) || cfg.poll_ms <= 0 || cfg.poll_ms > 3_600_000) bad('poll_ms must be positive and at most 3600000');
  if (!Number.isInteger(cfg.limits?.max_body_bytes) || cfg.limits.max_body_bytes < 1 || cfg.limits.max_body_bytes > 1_048_576) {
    bad('limits.max_body_bytes must be a whole number from 1 to 1048576');
  }
  if (!Number.isInteger(cfg.rooms?.max_open) || cfg.rooms.max_open < 1 || cfg.rooms.max_open > 1000) {
    bad('rooms.max_open must be a whole number from 1 to 1000');
  }
  if (typeof cfg.rooms?.name_prefix !== 'string' || !/^[a-z0-9-]{0,32}$/.test(cfg.rooms.name_prefix)) {
    bad('rooms.name_prefix must be up to 32 lowercase letters, digits or hyphens');
  }
  try { new RegExp(cfg.rooms.name_pattern); new RegExp(cfg.record.ticket_pattern); } catch (err) { bad(`bad pattern: ${err.message}`); }
  return cfg;
}

export const SAMPLE_CONFIG = {
  agent: 'agent-a',
  routes: ['local'],
  record: { markers: [...DEFAULT_RECORD_MARKERS], ticket_pattern: '^[A-Z][A-Z0-9]+-[0-9]+$' },
  rooms: { create_by: '*', name_prefix: 'work', max_open: 20, private_by_default: true, archive_on_markers: ['MERGED'] },
  registry: {
    roles: { coordinator: 'agent-a' },
    agents: {
      'agent-a': { may_send: '*' },
      'agent-b': {
        may_send: ['ACK', 'PROGRESS', 'QUESTION', 'ANSWER', 'EVIDENCE', 'HANDBACK', 'BLOCKED', 'READY'],
        hours: { tz: 'UTC', days: [1, 2, 3, 4, 5], start: '09:00', end: '17:00' },
      },
    },
  },
};
