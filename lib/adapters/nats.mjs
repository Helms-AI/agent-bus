import fs from 'node:fs';
import path from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { randomUUID } from 'node:crypto';
import { Adapter } from './base.mjs';
import { bodyBytes, validate } from '../envelope.mjs';
import { BusError } from '../errors.mjs';
import { canonical, hash } from '../protocol-keys.mjs';
import { DEFAULT_NAMESPACE, MAX_BODY, PAGE_SIZE, agentToken, subjects } from './nats-subjects.mjs';

const USER = 'AGENT_BUS_NATS_USER';
const PASS = 'AGENT_BUS_NATS_PASSWORD';

function enrollmentEndpoint(servers) {
  const list = Array.isArray(servers) ? servers : [servers ?? 'nats://127.0.0.1:4222'];
  if (!list.length || list.length > 32) throw new BusError('grant_malformed', 'invalid NATS server list');
  for (const s of list) {
    let url;
    try {
      url = new URL(s);
    } catch {
      throw new BusError('grant_malformed', 'invalid NATS server endpoint');
    }
    if (
      typeof s !== 'string' ||
      !['nats:', 'tls:'].includes(url.protocol) ||
      url.username ||
      url.password ||
      url.search ||
      url.hash ||
      (url.pathname && url.pathname !== '/')
    ) {
      throw new BusError('grant_malformed', 'invalid NATS server endpoint');
    }
  }
  return list;
}

/** @import { ProtocolHead } from 'agent-bus/protocol' */
/**
 * @typedef {{name: string, namespace: string, cluster: string}} FenceTarget
 * @typedef {ProtocolHead & {previous: string, actor: string, fences?: FenceTarget[]}} NextActivation
 * @typedef {{previous: ProtocolHead, next: NextActivation, staged: {activation: Omit<NextActivation, 'revision'>, signature: string}}} ProtocolBarrierStage
 * @typedef {{type?: string, namespace?: string, servers?: string | string[], poll_ms?: number, max_size?: number, rpc_timeout_ms?: number}} BarrierAdapterConfig
 * @typedef {{agent?: string, adapters?: Record<string, BarrierAdapterConfig>}} BarrierConfig
 * @typedef {Awaited<ReturnType<typeof import('../identity.mjs').ensureIdentity>>} BarrierIdentity
 * @typedef {Record<string, string | undefined>} BarrierEnv
 * @typedef {{env?: BarrierEnv, identity?: BarrierIdentity | null}} BarrierOptions
 * @typedef {{user_env?: string, password_env?: string, token_env?: string, creds_file_env?: string, enrollment_credentials_dir?: string, tls?: {ca_file?: string}}} NatsCredentials
 * @typedef {BarrierAdapterConfig & NatsCredentials} NatsConfig
 * @typedef {BarrierOptions & {name?: string, agent?: string, principal?: string, config?: NatsConfig}} NatsAdapterOptions
 * @typedef {[stage: ProtocolBarrierStage, options?: BarrierOptions]} DirectBarrier
 * @typedef {[env?: BarrierEnv, identity?: BarrierIdentity | null]} BoundBarrier
 * @typedef {{fenced: true, revision: string, sequence: number}} BarrierReceipt
 * @typedef {(stage: ProtocolBarrierStage) => Promise<BarrierReceipt | null>} BarrierInstaller
 */

/** @param {string} name @param {BarrierAdapterConfig} config @returns {FenceTarget} */
export function natsFenceTarget(name, config) {
  const servers = config.servers ?? ['nats://127.0.0.1:4222'];
  return {
    name,
    namespace: config.namespace ?? DEFAULT_NAMESPACE,
    cluster: hash(canonical(Array.isArray(servers) ? [...servers].sort() : [servers])),
  };
}

/** @param {DirectBarrier | BoundBarrier} args @returns {args is DirectBarrier} */
function hasBarrierStage(args) {
  const [value] = args;
  return Boolean(value && typeof value === 'object' && !Array.isArray(value)
    && ('staged' in value || 'previous' in value || 'next' in value));
}

/**
 * Send the staged bytes through authenticated client RPCs. Only the authority
 * verifies signatures and writes the journal. Both historical call forms work.
 * @overload
 * @param {BarrierConfig} config
 * @param {ProtocolBarrierStage} stage
 * @param {BarrierOptions} [options]
 * @returns {Promise<BarrierReceipt | null>}
 */
/**
 * @overload
 * @param {BarrierConfig} config
 * @param {BarrierEnv} [env]
 * @param {BarrierIdentity | null} [identity]
 * @returns {BarrierInstaller}
 */
/**
 * @param {BarrierConfig} config
 * @param {DirectBarrier | BoundBarrier} args
 * @returns {BarrierInstaller | Promise<BarrierReceipt | null>}
 */
export function protocolBarrier(config, ...args) {
  const direct = hasBarrierStage(args);
  const env = (direct ? args[1]?.env : args[0]) ?? process.env;
  const identity = (direct ? args[1]?.identity : args[1]) ?? null;

  /** @type {BarrierInstaller} */
  const install = async (stage) => {
    const { previous, next, staged } = stage ?? {};
    if (!staged || hash(canonical(staged)) !== next?.revision || next?.previous !== previous?.revision || next?.sequence !== (previous?.sequence ?? -1) + 1) {
      throw new BusError('protocol_invalid', 'Invalid staged NATS protocol barrier');
    }
    const principal = identity?.principal ?? config?.agent ?? staged.activation?.actor;
    const agent = identity ? (identity.legacy ? identity.principal : identity.mailbox) : principal;
    let lastResult = null;
    for (const [name, cfg] of Object.entries(config?.adapters ?? {})) {
      if (!cfg || (cfg.type ?? name) !== 'nats') continue;
      const adapter = new NatsAdapter({ agent, principal, identity, name, config: cfg, env });
      try {
        lastResult = await adapter.rpc('protocol_barrier', { previous, next, staged });
      } finally {
        await adapter.close();
      }
    }
    return lastResult;
  };

  return direct ? install(args[0]) : install;
}

export class NatsAdapter extends Adapter {
  #options;
  #env;
  #connection;
  #identity;
  #protocol;

  /** @param {NatsAdapterOptions} [options] */
  constructor({ agent, principal, identity, name = 'nats', config = {}, env = process.env } = {}) {
    super({ agent, pollMs: config.poll_ms ?? 30000 });
    this.name = name;
    // Keep the RPC destination and the signed fence tied to the same settings.
    this.#options = structuredClone(config);
    this.#env = env;
    this.#identity = identity;
    this.principal = principal ?? agent;
    this.paths = subjects(config.namespace);
    this.maxSize = config.max_size ?? MAX_BODY;
    this.timeout = config.rpc_timeout_ms ?? 10000;
    if (agent !== undefined) agentToken(agent);
  }

  toJSON() {
    return { adapter: this.name, agent: this.agent };
  }

  reopen() {
    const adapter = new NatsAdapter({
      agent: this.agent,
      principal: this.principal,
      identity: this.#identity,
      name: this.name,
      config: this.#options,
      env: this.#env,
    });
    adapter.setProtocol(this.#protocol);
    return adapter;
  }

  setProtocol(runtime) {
    this.#protocol = runtime;
  }

  verifiedLegacy(raw) {
    return raw?.before_protocol === true;
  }

  capabilities() {
    return {
      rooms: true,
      private_rooms: true,
      invite: true,
      archive: true,
      threads: true,
      edit: false,
      push: true,
      network: true,
      max_size: this.maxSize,
      rate_limit: null,
      retention: null,
      formatting: 'plain',
      shared_identity: false,
      agent_id_addresses: true,
      private_room_visibility: 'members',
      protocol_fence: true,
    };
  }

  /** @returns {FenceTarget} */
  protocolBarrierTarget() {
    if (Object.hasOwn(this.#options, 'adapters')) {
      throw new BusError('bad_config', 'A NATS barrier provider requires one concrete adapter configuration');
    }
    return natsFenceTarget(this.name, this.#options);
  }

  /**
   * ProtocolBarrier capability SPI (`capabilities().protocol_fence === true`).
   * Delegates to `protocolBarrier` so `ProtocolRegistry` can fence without hardcoding NATS.
   * @param {ProtocolBarrierStage} stage
   * @returns {Promise<BarrierReceipt | null>}
   */
  async installProtocolBarrier(stage) {
    const { name } = this.protocolBarrierTarget();
    const barrierConfig = {
      agent: this.principal ?? this.agent ?? stage?.staged?.activation?.actor,
      adapters: { [name]: { ...this.#options, type: 'nats' } },
    };
    return protocolBarrier(barrierConfig, stage, { env: this.#env, identity: this.#identity });
  }

  credentialSpec() {
    return [
      {
        name: USER,
        kind: 'key',
        env: this.#options.user_env ?? USER,
        scope: 'per-agent',
        required: false,
        description: 'the NATS login restricted to this agent’s subjects',
      },
      {
        name: PASS,
        kind: 'secret',
        env: this.#options.password_env ?? PASS,
        scope: 'per-agent',
        required: false,
        description: 'the password for this agent’s scoped NATS login',
      },
    ];
  }

  async issue() {
    return { credentials: {}, config: { servers: [...enrollmentEndpoint(this.#options.servers)], namespace: this.paths.namespace } };
  }

  async mint({ agent }) {
    const addressToken = agentToken(agent);
    const dir = this.#options.enrollment_credentials_dir;
    if (!dir) {
      // An empty grant is only meaningful for the opt-in anonymous loopback development server.
      const servers = enrollmentEndpoint(this.#options.servers);
      const local = servers.every((s) => ['localhost', '127.0.0.1', '[::1]'].includes(new URL(s).hostname));
      if (
        local &&
        ![this.#options.token_env, this.#options.user_env, this.#options.password_env, this.#options.creds_file_env, this.#options.tls].some(Boolean) &&
        !this.#env[USER] &&
        !this.#env[PASS]
      ) {
        return { credentials: {} };
      }
      throw new BusError('credential_missing', 'configure a directory of operator-provisioned per-agent NATS credentials before enrolling this agent');
    }
    let entry;
    try {
      const stat = fs.lstatSync(dir);
      if (!stat.isDirectory() || (stat.mode & 0o077) || (process.getuid && stat.uid !== process.getuid())) throw Error();
      const file = path.join(dir, addressToken + '.json');
      const fd = fs.openSync(file, fs.constants.O_RDONLY | fs.constants.O_NOFOLLOW);
      try {
        const info = fs.fstatSync(fd);
        if (!info.isFile() || info.size > 20000 || (info.mode & 0o077) || (process.getuid && info.uid !== process.getuid())) throw Error();
        entry = JSON.parse(fs.readFileSync(fd, 'utf8'));
      } finally {
        fs.closeSync(fd);
      }
    } catch {
      throw new BusError('credential_missing', 'no private, operator-provisioned NATS login is available for this agent');
    }
    if (entry.user !== agent || typeof entry.password !== 'string' || !entry.password || entry.password.length > 8192) {
      throw new BusError('credential_missing', 'the NATS login does not match the requested agent');
    }
    return { credentials: { [USER]: entry.user, [PASS]: entry.password } };
  }

  async onEnroll({ config = {}, credentials = [], localConfig } = {}) {
    const servers = enrollmentEndpoint(config.servers);
    const trusted = enrollmentEndpoint(localConfig?.servers ?? this.#options.servers);
    const local = servers.every((s) => ['localhost', '127.0.0.1', '[::1]'].includes(new URL(s).hostname));
    if (!local && servers.some((s) => !trusted.includes(s))) {
      throw new BusError('untrusted_endpoint', 'configure the NATS broker endpoint in your own Agent Bus profile before accepting this grant');
    }
    const active = credentials.includes(USER) || credentials.includes(PASS);
    if (active && !(credentials.includes(USER) && credentials.includes(PASS))) {
      throw new BusError('grant_malformed', 'incomplete per-agent NATS login');
    }
    if (!active && servers.some((s) => !['localhost', '127.0.0.1', '[::1]'].includes(new URL(s).hostname))) {
      throw new BusError('grant_malformed', 'a remote NATS enrollment requires a scoped credential');
    }
    const out = { servers, namespace: subjects(config.namespace).namespace, provision: false };
    if (active) Object.assign(out, { user_env: USER, password_env: PASS });
    return { config: out, steps: ['Use the configured Agent Bus NATS authority and its broker-enforced per-agent subject permissions.'] };
  }

  async onRevoke({ agent, credentials = [] }) {
    return {
      rotate: credentials.filter((k) => k === USER || k === PASS),
      notes: [`Revoke the broker login and disconnect active connections for ${agent}. Remove its staged enrollment file before re-enrollment.`],
    };
  }

  async connect() {
    if (this.#connection) {
      const existing = await this.#connection.catch(() => null);
      if (existing && !existing.nc.isClosed()) return existing;
      this.#connection = undefined;
    }
    this.#connection = import('../nats-client.mjs')
      .then(({ openNats }) => openNats(this.#options, { env: this.#env, name: 'Agent Bus ' + this.name }))
      .catch((err) => {
        this.#connection = undefined;
        throw err;
      });
    return this.#connection;
  }

  async close() {
    const pending = this.#connection;
    this.#connection = undefined;
    if (pending) await (await pending).close();
  }

  async rpc(op, input = {}) {
    if (!this.agent) throw new BusError('no_agent', 'a NATS agent identity is required');
    const { nc } = await this.connect();
    const addressToken = agentToken(this.principal);
    const reply = this.paths.reply + addressToken + '.' + randomUUID().replaceAll('-', '');
    const deadline = Date.now() + this.timeout;
    let sub;
    let timer;
    let curve;
    let expired = false;
    try {
      const exchange = async () => {
        // Core NATS can discard a request queued during reconnect. Reestablish a live
        // round trip before sending, so a mutating request never needs a blind replay.
        while (!expired) {
          try {
            await nc.rtt();
            break;
          } catch {
            if (nc.isClosed() || Date.now() >= deadline) {
              if (nc.isClosed()) this.#connection = undefined;
              throw new BusError('nats_unavailable', 'NATS connection is unavailable');
            }
            await delay(25);
          }
        }
        if (expired) return;
        if (this.#protocol && ['create', 'update', 'invite', 'join', 'leave', 'archive'].includes(op)) {
          const { bundle, sequence, revision, digest } = await this.#protocol.readyForWork();
          input = { ...input, protocol: { id: bundle.id, sequence, revision, digest } };
        }
        const wire = { v: 1, op, input: JSON.parse(JSON.stringify(input)) };
        if (this.#identity || this.agent !== this.principal) {
          if (!this.#identity) throw new BusError('identity', 'A signed session binding is required for this endpoint');
          await this.#identity.refresh({ write: true });
          const { createCurve } = await import('../vendor/nats-sdk.mjs');
          if (expired) return;
          curve = createCurve();
          wire.endpoint = this.agent;
          wire.response_key = curve.getPublicKey();
          wire.proof = this.#identity.signBusOperation(this.principal, op, {
            input: wire.input,
            reply,
            response_key: wire.response_key,
          });
        }
        if (expired) return;
        sub = nc.subscribe(reply, { max: 1 });
        nc.publish(this.paths.rpc + addressToken, Buffer.from(JSON.stringify(wire)), { reply });
        const msg = await sub[Symbol.asyncIterator]().next();
        if (msg.done || !msg.value.data.length) throw new BusError('nats_unavailable', 'NATS authority is unavailable');
        let response;
        try {
          response = JSON.parse(Buffer.from(msg.value.data).toString());
        } catch {
          throw new BusError('bad_response', 'NATS authority returned malformed JSON');
        }
        if (curve && response.sealed) {
          let clear;
          try {
            clear = curve.open(Buffer.from(response.sealed, 'base64'), response.response_key);
          } catch {
            throw new BusError('bad_response', 'NATS session response failed authentication');
          }
          if (!clear) throw new BusError('bad_response', 'NATS session response failed authentication');
          try {
            response = JSON.parse(Buffer.from(clear).toString());
          } catch {
            throw new BusError('bad_response', 'NATS authority returned malformed sealed JSON');
          }
        } else if (curve && !response.error) {
          throw new BusError('bad_response', 'Expected a sealed NATS session reply');
        }
        if (response.v !== 1) throw new BusError('bad_response', 'unsupported NATS authority response');
        if (response.error) throw new BusError(response.error.code, response.error.message);
        return response.result;
      };
      return await Promise.race([
        exchange(),
        new Promise((_, reject) => {
          timer = setTimeout(() => reject(new BusError('nats_unavailable', 'NATS authority did not answer this agent')), this.timeout);
        }),
      ]);
    } finally {
      expired = true;
      clearTimeout(timer);
      sub?.unsubscribe();
      curve?.clear();
    }
  }

  async health() {
    const started = Date.now();
    try {
      await this.rpc('health');
      return { ok: true, ms: Date.now() - started };
    } catch (e) {
      return {
        ok: false,
        ms: Date.now() - started,
        code: e.code ?? 'nats_unavailable',
        detail: 'unable to reach the NATS authority with this agent identity',
      };
    }
  }

  async send(envelope, { recipients, system = false, origin } = {}) {
    validate(envelope);
    if (envelope.from !== this.agent) throw new BusError('identity', 'NATS adapter is bound to another sender');
    if (bodyBytes(envelope) > this.maxSize) throw new BusError('too_large', 'NATS message is too large');
    const result = await this.rpc('send', {
      envelope,
      recipients: recipients ?? [envelope.to],
      system,
      ...(origin !== undefined ? { origin } : {}),
    });
    return { adapter: this.name, ...result };
  }

  async history({ address = this.agent, box = 'inbox', thread, room, limit = Infinity } = {}, since) {
    if (address !== this.agent) throw new BusError('forbidden', 'a connection can read only its own mailbox');
    const rows = [];
    let cursor = since;
    while (rows.length < limit) {
      const page = await this.rpc('history', { address, box, thread, room, limit: Math.min(limit - rows.length, PAGE_SIZE), since: cursor });
      rows.push(...page.messages);
      if (!page.more) break;
      const next = page.messages.at(-1)?.cursor;
      if (!next || next === cursor) throw new BusError('bad_response', 'NATS history cursor did not advance');
      cursor = next;
    }
    return rows;
  }

  identity(raw) {
    return raw?.sender ?? null;
  }

  /** Return 'person' when the authority recorded an authenticated bridged human origin. */
  senderKind(raw) {
    return raw?.sender_kind === 'person' ? 'person' : 'agent';
  }

  async subscribe(filter, onInbound) {
    const { nc } = await this.connect();
    let cursor = filter.since ?? (await this.rpc('tail'));
    let closed = false;
    let reading = false;
    let pending = false;
    const read = async () => {
      pending = true;
      if (closed || reading) return;
      reading = true;
      try {
        while (!closed && pending) {
          pending = false;
          for (const item of await this.history({ ...filter, limit: PAGE_SIZE }, cursor)) {
            if (closed) return;
            await onInbound(item);
            cursor = item.cursor;
            pending = true;
          }
        }
      } catch {
        /* Reconcile on reconnect or the next tick. */
      } finally {
        reading = false;
      }
    };
    const sub = nc.subscribe(this.paths.wake + agentToken(this.principal), {
      callback: (err) => {
        if (!err) void read();
      },
    });
    try {
      await nc.flush();
    } catch (e) {
      sub.unsubscribe();
      throw e;
    }
    const timer = setInterval(read, this.pollMs);
    timer.unref?.();
    void read();
    return {
      close() {
        closed = true;
        clearInterval(timer);
        sub.unsubscribe();
      },
    };
  }

  createRoom({ name, purpose = '', subject = null, private: priv = false, refs = [], replay_on_join }) {
    return this.rpc('create', {
      name,
      purpose,
      subject,
      private: priv,
      refs,
      ...(replay_on_join !== undefined ? { replay_on_join } : {}),
    });
  }
  updateRoom({ name, purpose, subject, refs, replay_on_join }) {
    return this.rpc('update', {
      name,
      ...(purpose !== undefined ? { purpose } : {}),
      ...(subject !== undefined ? { subject } : {}),
      ...(refs !== undefined ? { refs } : {}),
      ...(replay_on_join !== undefined ? { replay_on_join } : {}),
    });
  }
  invite(name, addresses) {
    return this.rpc('invite', { name, addresses });
  }
  join(name, { replayLast } = {}) {
    return this.rpc('join', {
      name,
      ...(Number.isInteger(replayLast) && replayLast > 0 ? { replay_last: replayLast } : {}),
    });
  }
  roomHistory({ room, beforeSeq, afterSeq, limit } = {}) {
    return this.rpc('history', {
      box: 'room',
      room,
      ...(beforeSeq ? { before_seq: beforeSeq } : {}),
      ...(afterSeq ? { after_seq: afterSeq } : {}),
      ...(limit ? { limit } : {}),
    });
  }
  leave(name) {
    return this.rpc('leave', { name });
  }
  archive(name) {
    return this.rpc('archive', { name });
  }
  members(name) {
    return this.rpc('members', { name });
  }
  visibleRoom(name) {
    return this.rpc('lookup', { name });
  }
  listRooms({ state } = {}) {
    return this.rpc('list', { state });
  }
}
