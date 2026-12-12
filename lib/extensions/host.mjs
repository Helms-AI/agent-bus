import fs from 'node:fs';
import path from 'node:path';
import { NatsAdapter } from '../adapters/nats.mjs';
import { cursorFor, subjects } from '../adapters/nats-subjects.mjs';
import { ADAPTER_NAME_RE, AGENT_RE, problems } from '../envelope.mjs';
import { BusError, classifyError, isRetryableError } from '../errors.mjs';
import { EVENT_TIERS, matchesEventPattern } from '../events.mjs';
import { withFileLock } from '../file-lock.mjs';
import {
  EXTENSION_INBOUND_SLOTS,
  EXTENSION_OUTBOUND_SLOTS,
  InterceptorPipeline,
} from '../interceptors.mjs';
import { openJetStream } from '../nats-client.mjs';
import { redactDeep, scrubText } from '../secrets.mjs';
import {
  ensureDir,
  globMatch,
  isPlainObject,
  readJson,
  writeFileAtomic,
  writeJsonAtomic,
} from '../util.mjs';
import {
  ExtensionStore,
  checkExtension,
  checkExtensionStore,
  hasCustomBatch,
  hasVia,
  matchesDeadLetterKey,
  normalizeDeadLetter,
  scrubEnvelope,
  scrubEvent,
  stampVia,
} from './base.mjs';
import { createExtension } from './index.mjs';

export { ExtensionStore, checkExtensionStore };

const MAX_INBOUND_SEEN = 4096;
const MAX_DEAD_LETTERS = 1024;
const DEFAULT_BATCH_SIZE = 64;
const DEFAULT_POLL_MS = 250;
const DEFAULT_RETRY_BASE_MS = 250;
const DEFAULT_RETRY_MAX_MS = 30_000;
const DEFAULT_MAX_RETRIES = 3;
const DEFAULT_CIRCUIT_THRESHOLD = 5;
const DEFAULT_CIRCUIT_COOLDOWN_MS = 30_000;
const DEFAULT_MAX_ADAPTERS = 64;
const MAX_READ_AHEAD_SPANS = 16;

function checkExtName(name) {
  if (name === 'ALL') return name;
  if (typeof name !== 'string' || !ADAPTER_NAME_RE.test(name)) {
    throw new BusError('bad_extension', `bad extension name "${String(name)}"`);
  }
  return name;
}

function checkNonAllExtName(name) {
  if (typeof name !== 'string' || !ADAPTER_NAME_RE.test(name)) {
    throw new BusError('bad_extension', `bad extension name "${String(name)}"`);
  }
  return name;
}

/**
 * Memento state store keeping durable per-extension checkpoints, pause flags,
 * inbound dedupe sets, and Dead Letter Queue (DLQ) records in memory.
 */
export class MemoryExtensionStore extends ExtensionStore {
  #checkpoints = new Map();
  #paused = new Set();
  #inboundSeen = new Map();
  #deadLetters = new Map();

  async getCheckpoint(name) {
    checkExtName(name);
    const cur = this.#checkpoints.get(name);
    return cur
      ? { seq: cur.seq ?? 0, cursors: { ...(cur.cursors ?? {}) }, updated_at: cur.updated_at ?? null }
      : { seq: 0, cursors: {}, updated_at: null };
  }

  async setCheckpoint(name, patch = {}) {
    checkExtName(name);
    const prev = await this.getCheckpoint(name);
    const next = {
      seq: patch.seq ?? prev.seq,
      cursors: { ...prev.cursors, ...(patch.cursors ?? {}) },
      updated_at: new Date().toISOString(),
    };
    this.#checkpoints.set(name, next);
    return next;
  }

  async isPaused(name) {
    return this.#paused.has('ALL') || this.#paused.has(checkExtName(name));
  }

  async setPaused(name, on) {
    const key = checkExtName(name);
    if (on) this.#paused.add(key);
    else this.#paused.delete(key);
  }

  async hasInboundSeen(name, id) {
    return this.#inboundSeen.get(checkExtName(name))?.has(id) ?? false;
  }

  async markInboundSeen(name, id) {
    const key = checkExtName(name);
    let set = this.#inboundSeen.get(key);
    if (!set) {
      set = new Set();
      this.#inboundSeen.set(key, set);
    }
    set.add(id);
    if (set.size > MAX_INBOUND_SEEN) set.delete(set.values().next().value);
  }

  async addDeadLetter(name, entry) {
    const key = checkNonAllExtName(name);
    const record = normalizeDeadLetter(key, entry);
    let list = this.#deadLetters.get(key);
    if (!list) {
      list = [];
      this.#deadLetters.set(key, list);
    }
    const idx = list.findIndex((item) => item.id === record.id);
    if (idx >= 0) list.splice(idx, 1, record);
    else list.push(record);
    if (list.length > MAX_DEAD_LETTERS) {
      list.splice(0, list.length - MAX_DEAD_LETTERS);
    }
    return structuredClone(record);
  }

  async listDeadLetters(name, { limit } = {}) {
    const key = checkNonAllExtName(name);
    const list = this.#deadLetters.get(key) ?? [];
    const sliced = limit !== undefined
      ? (limit <= 0 ? [] : list.slice(0, limit))
      : list;
    return sliced.map((item) => structuredClone(item));
  }

  async removeDeadLetter(name, idOrSeq) {
    const key = checkNonAllExtName(name);
    const list = this.#deadLetters.get(key);
    if (!list || !list.length) return false;
    const idx = list.findIndex((item) => matchesDeadLetterKey(item, idOrSeq));
    if (idx === -1) return false;
    list.splice(idx, 1);
    return true;
  }

  async clearDeadLetters(name) {
    const key = checkNonAllExtName(name);
    const list = this.#deadLetters.get(key);
    if (!list) return 0;
    const count = list.length;
    this.#deadLetters.delete(key);
    return count;
  }
}

/**
 * Durable filesystem Memento store under `<stateDir>/extensions/`.
 * Honors both per-extension pause files and the global `<stateDir>/paused/ALL` kill switch,
 * protecting all read-modify-write mutations with `withFileLock`.
 */
export class FileExtensionStore extends ExtensionStore {
  constructor(stateDir, { readOnly = false } = {}) {
    super();
    this.stateDir = stateDir;
    this.dir = path.join(stateDir, 'extensions');
    this.readOnly = Boolean(readOnly);
  }

  #writable() {
    if (this.readOnly) throw new BusError('read_only', 'extension state storage is open for reading only');
  }

  #lockDir(name) {
    const key = checkExtName(name);
    return key === 'ALL'
      ? path.join(this.dir, 'paused', '.lock')
      : path.join(this.dir, key, '.lock');
  }

  #checkpointFile(name) {
    return path.join(this.dir, checkExtName(name), 'checkpoint.json');
  }

  #seenFile(name) {
    return path.join(this.dir, checkExtName(name), 'inbound-seen.json');
  }

  #dlqFile(name) {
    return path.join(this.dir, checkNonAllExtName(name), 'dlq.json');
  }

  #pauseFile(name) {
    return path.join(this.dir, 'paused', checkExtName(name));
  }

  #readCheckpointSync(name) {
    const data = readJson(this.#checkpointFile(name), null);
    if (!data || typeof data !== 'object') return { seq: 0, cursors: {}, updated_at: null };
    return {
      seq: Number.isInteger(data.seq) && data.seq >= 0 ? data.seq : 0,
      cursors: isPlainObject(data.cursors) ? { ...data.cursors } : {},
      updated_at: typeof data.updated_at === 'string' ? data.updated_at : null,
    };
  }

  async getCheckpoint(name) {
    return this.#readCheckpointSync(name);
  }

  async setCheckpoint(name, patch = {}) {
    this.#writable();
    const key = checkExtName(name);
    return withFileLock(this.#lockDir(key), () => {
      const prev = this.#readCheckpointSync(key);
      const next = {
        seq: patch.seq ?? prev.seq,
        cursors: { ...prev.cursors, ...(patch.cursors ?? {}) },
        updated_at: new Date().toISOString(),
      };
      writeJsonAtomic(this.#checkpointFile(key), next);
      return next;
    });
  }

  async isPaused(name) {
    const key = checkExtName(name);
    return (
      fs.existsSync(path.join(this.stateDir, 'paused', 'ALL'))
      || fs.existsSync(this.#pauseFile('ALL'))
      || fs.existsSync(this.#pauseFile(key))
    );
  }

  async setPaused(name, on) {
    this.#writable();
    const key = checkExtName(name);
    withFileLock(this.#lockDir(key), () => {
      const file = this.#pauseFile(key);
      if (on) writeFileAtomic(file, new Date().toISOString() + '\n');
      else fs.rmSync(file, { force: true });
    });
  }

  async hasInboundSeen(name, id) {
    const list = readJson(this.#seenFile(name), []);
    return Array.isArray(list) && list.includes(id);
  }

  async markInboundSeen(name, id) {
    this.#writable();
    const key = checkExtName(name);
    withFileLock(this.#lockDir(key), () => {
      const file = this.#seenFile(key);
      const existing = readJson(file, []);
      const list = Array.isArray(existing) ? existing.filter((x) => x !== id) : [];
      list.push(id);
      if (list.length > MAX_INBOUND_SEEN) list.splice(0, list.length - MAX_INBOUND_SEEN);
      ensureDir(path.dirname(file));
      writeJsonAtomic(file, list);
    });
  }

  async addDeadLetter(name, entry) {
    this.#writable();
    const key = checkNonAllExtName(name);
    const record = normalizeDeadLetter(key, entry);
    return withFileLock(this.#lockDir(key), () => {
      const file = this.#dlqFile(key);
      const existing = readJson(file, []);
      const list = Array.isArray(existing) ? [...existing] : [];
      const idx = list.findIndex((item) => item?.id === record.id);
      if (idx >= 0) list.splice(idx, 1, record);
      else list.push(record);
      if (list.length > MAX_DEAD_LETTERS) {
        list.splice(0, list.length - MAX_DEAD_LETTERS);
      }
      ensureDir(path.dirname(file));
      writeJsonAtomic(file, list);
      return structuredClone(record);
    });
  }

  async listDeadLetters(name, { limit } = {}) {
    const key = checkNonAllExtName(name);
    const existing = readJson(this.#dlqFile(key), []);
    const list = Array.isArray(existing) ? existing : [];
    const sliced = limit !== undefined
      ? (limit <= 0 ? [] : list.slice(0, limit))
      : list;
    return sliced.map((item) => structuredClone(item));
  }

  async removeDeadLetter(name, idOrSeq) {
    this.#writable();
    const key = checkNonAllExtName(name);
    return withFileLock(this.#lockDir(key), () => {
      const file = this.#dlqFile(key);
      const existing = readJson(file, []);
      if (!Array.isArray(existing) || !existing.length) return false;
      const idx = existing.findIndex((item) => matchesDeadLetterKey(item, idOrSeq));
      if (idx === -1) return false;
      existing.splice(idx, 1);
      writeJsonAtomic(file, existing);
      return true;
    });
  }

  async clearDeadLetters(name) {
    this.#writable();
    const key = checkNonAllExtName(name);
    return withFileLock(this.#lockDir(key), () => {
      const file = this.#dlqFile(key);
      const existing = readJson(file, []);
      const count = Array.isArray(existing) ? existing.length : 0;
      if (count > 0 || fs.existsSync(file)) {
        writeJsonAtomic(file, []);
      }
      return count;
    });
  }
}

function normalizeNatsEvent(seq, raw, fallbackTs, source = 'nats') {
  const base = {
    seq,
    cursor: cursorFor(seq),
    kind: raw?.kind ?? 'unknown',
    source,
  };
  if (raw?.kind === 'post') {
    return {
      ...base,
      ts: raw.envelope?.ts ?? fallbackTs ?? new Date().toISOString(),
      envelope: raw.envelope,
      targets: Array.isArray(raw.targets) ? [...raw.targets] : [],
      ...(raw.origin ? { origin: raw.origin } : {}),
      ...(raw.sender_kind ? { sender_kind: raw.sender_kind } : {}),
    };
  }
  if (raw?.kind === 'create') {
    return {
      ...base,
      ts: raw.room?.created_at ?? fallbackTs ?? new Date().toISOString(),
      room: raw.room,
    };
  }
  if (raw?.kind === 'update') {
    return {
      ...base,
      ts: fallbackTs ?? new Date().toISOString(),
      name: raw.name,
      changes: raw.changes ?? {},
    };
  }
  if (raw?.kind === 'members') {
    return {
      ...base,
      ts: fallbackTs ?? new Date().toISOString(),
      name: raw.name,
      changes: Array.isArray(raw.changes) ? raw.changes : [],
    };
  }
  if (raw?.kind === 'archive') {
    return {
      ...base,
      ts: raw.at ?? fallbackTs ?? new Date().toISOString(),
      name: raw.name,
      at: raw.at ?? fallbackTs,
    };
  }
  if (raw?.kind === 'protocol') {
    return {
      ...base,
      ts: fallbackTs ?? new Date().toISOString(),
      previous: raw.previous,
      ref: raw.ref,
    };
  }
  if (raw?.kind === 'binding') {
    return {
      ...base,
      ts: fallbackTs ?? new Date().toISOString(),
      endpoint: raw.endpoint,
      principal: raw.principal,
    };
  }
  return { ...base, ts: fallbackTs ?? new Date().toISOString(), data: raw };
}

function isStreamMissing(err) {
  return err?.code === 404 || err?.api_error?.code === 404 || err?.name === 'StreamNotFoundError';
}

/** Find the primary NATS adapter config (`{ name, config }`) in a bus config, or null. */
export function selectNatsBackboneConfig(config, preferredName = null) {
  const adapters = config?.adapters ?? {};
  if (preferredName) {
    const cfg = adapters[preferredName];
    if (!cfg || (cfg.type ?? preferredName) !== 'nats') {
      throw new BusError('bad_config', `backbone "${preferredName}" is not a configured NATS adapter`);
    }
    return { name: preferredName, config: cfg };
  }
  for (const [name, cfg] of Object.entries(adapters)) {
    if ((cfg?.type ?? name) === 'nats') return { name, config: cfg };
  }
  return null;
}

/**
 * Create a canonical NATS JetStream EventSource reading from `ABUS_<namespace>`
 * and optionally publishing bridged inbound envelopes back through bounded LRU NatsAdapters.
 */
export function createNatsEventSource({
  config,
  name = 'nats',
  env = process.env,
  agent = null,
  principal = null,
  identity = null,
  adapter = null,
  publish = null,
  maxAdapters = DEFAULT_MAX_ADAPTERS,
} = {}) {
  const paths = subjects(config?.namespace);
  const adapterLimit = Number.isInteger(maxAdapters) && maxAdapters >= 1 ? maxAdapters : DEFAULT_MAX_ADAPTERS;
  let connectionPromise = null;
  const adapters = new Map();

  const connect = async () => {
    if (connectionPromise) {
      const existing = await connectionPromise.catch(() => null);
      if (existing && !existing.nc.isClosed()) return existing;
      connectionPromise = null;
    }
    connectionPromise = openJetStream(config, { env, name: 'agent-bus-extension-host' }).catch((err) => {
      connectionPromise = null;
      throw err;
    });
    return connectionPromise;
  };

  const adapterFor = (from) => {
    if (adapter && adapter.agent === from) return adapter;
    if (adapters.has(from)) {
      const existing = adapters.get(from);
      adapters.delete(from);
      adapters.set(from, existing);
      return existing;
    }
    const matchIdentity = identity && (identity.principal === from || identity.mailbox === from) ? identity : null;
    const created = new NatsAdapter({
      agent: from,
      principal: matchIdentity?.principal ?? (principal === from ? principal : from),
      identity: matchIdentity,
      name,
      config,
      env,
    });
    adapters.set(from, created);
    if (adapters.size > adapterLimit) {
      const oldestKey = adapters.keys().next().value;
      const evicted = adapters.get(oldestKey);
      adapters.delete(oldestKey);
      if (evicted && evicted !== adapter) {
        Promise.resolve(evicted.close?.()).catch(() => {});
      }
    }
    return created;
  };

  return {
    name,
    stream: paths.stream,
    namespace: paths.namespace,
    get cachedAdapterCount() {
      return adapters.size;
    },
    async readAfter(seq = 0, limit = DEFAULT_BATCH_SIZE) {
      const { jsm } = await connect();
      let info;
      try {
        info = await jsm.streams.info(paths.stream);
      } catch (err) {
        if (isStreamMissing(err)) return [];
        throw err;
      }
      const lastSeq = info.state?.last_seq ?? 0;
      const start = Math.max(0, Number(seq) || 0);
      if (lastSeq <= start) return [];
      const end = Math.min(lastSeq, start + limit);
      const events = [];
      for (let cursor = start + 1; cursor <= end; cursor += 32) {
        const chunkEnd = Math.min(end, cursor + 31);
        const batch = await Promise.all(
          Array.from({ length: chunkEnd - cursor + 1 }, (_, i) => jsm.streams.getMessage(paths.stream, { seq: cursor + i })),
        );
        for (const msg of batch) {
          const parsed = JSON.parse(Buffer.from(msg.data).toString('utf8'));
          events.push(normalizeNatsEvent(msg.seq, parsed, msg.timestamp, name));
        }
      }
      return events;
    },
    async subscribe(onWake) {
      const { nc } = await connect();
      const sub = nc.subscribe(paths.events, {
        callback: (err) => {
          if (err) {
            // Restricted logins without subscribe on `<ns>.events` fall back cleanly to stream polling.
            sub.unsubscribe();
            return;
          }
          onWake();
        },
      });
      await nc.flush().catch(() => {});
      return {
        close: () => sub.unsubscribe(),
      };
    },
    async publish(envelope, meta = {}) {
      if (publish) return publish(envelope, meta);
      const from = envelope.from ?? agent;
      if (!from || !AGENT_RE.test(from)) {
        throw new BusError('no_agent', 'cannot bridge inbound envelope without a valid sender');
      }
      const ad = adapterFor(from);
      return ad.send(envelope, {
        recipients: meta.recipients,
        system: Boolean(meta.system),
        ...(meta.origin ? { origin: meta.origin } : {}),
      });
    },
    async health() {
      const started = Date.now();
      try {
        const { jsm } = await connect();
        const info = await jsm.streams.info(paths.stream);
        return { ok: true, ms: Date.now() - started, stream: paths.stream, last_seq: info.state?.last_seq ?? 0 };
      } catch (err) {
        if (isStreamMissing(err)) {
          return { ok: true, ms: Date.now() - started, stream: paths.stream, last_seq: 0, detail: 'stream not yet created' };
        }
        return {
          ok: false,
          ms: Date.now() - started,
          code: err?.code ?? 'nats_unavailable',
          detail: scrubText(err?.message ?? 'NATS backbone unreachable'),
        };
      }
    },
    async close() {
      await Promise.allSettled([
        ...[...adapters.values()].map((a) => a.close()),
        connectionPromise?.then((c) => c.close()).catch(() => {}),
      ]);
      adapters.clear();
      connectionPromise = null;
    },
  };
}

/**
 * Wrap any Adapter instance (such as FakeAdapter or LocalAdapter) as an EventSource for tests/offline bridges.
 */
export function createAdapterEventSource({ adapter, address = adapter?.agent, box = 'inbox', name = adapter?.name ?? 'adapter', publish = null } = {}) {
  const seen = [];
  const seenIds = new Set();
  let lastCursor;

  const refresh = async () => {
    const items = await adapter.history({ address, box }, lastCursor);
    for (const item of items) {
      lastCursor = item.cursor;
      if (seenIds.has(item.envelope.id)) continue;
      seenIds.add(item.envelope.id);
      seen.push({
        seq: seen.length + 1,
        cursor: item.cursor,
        kind: 'post',
        ts: item.envelope.ts,
        envelope: item.envelope,
        targets: [address],
        source: name,
      });
    }
  };

  return {
    name,
    async readAfter(seq = 0, limit = DEFAULT_BATCH_SIZE) {
      await refresh();
      return seen.filter((e) => e.seq > seq).slice(0, limit);
    },
    async subscribe(onWake) {
      return adapter.subscribe({ address, box }, () => onWake());
    },
    async publish(envelope, meta = {}) {
      if (publish) return publish(envelope, meta);
      return adapter.send(envelope, {
        recipients: meta.recipients,
        system: Boolean(meta.system),
        ...(meta.origin ? { origin: meta.origin } : {}),
      });
    },
    async health() {
      if (typeof adapter.health === 'function') return adapter.health();
      return { ok: true };
    },
    async close() {
      await adapter.close?.();
    },
  };
}

const matchesPatternList = (patterns, value) => {
  if (!patterns || !patterns.length) return true;
  if (value === null || value === undefined) return patterns.includes('*') || patterns.includes('direct');
  return patterns.some((p) => globMatch(p, String(value)));
};

const roomNameOf = (event) => {
  if (event.kind === 'post') return event.envelope?.room ?? null;
  if (event.kind === 'create') return event.room?.name ?? null;
  if (event.kind === 'members' || event.kind === 'archive' || event.kind === 'update') return event.name ?? null;
  return undefined;
};

/**
 * ExtensionHost v2 (GoF Facade + Observer + Chain of Responsibility + Memento).
 *
 * Attaches BackboneExtensions to the canonical NATS JetStream backbone (or a test EventSource),
 * executes named-slot InterceptorPipelines with immutable core security stages, pumps each
 * extension on independent cursors backed by a shared bounded read-ahead window (preventing
 * head-of-line rescan storms), enforces transient retry backoff, circuit breaking, per-extension
 * Dead Letter Queues (DLQ), batch delivery (`onBatch`), two-phase transactional inbound commits,
 * push ingress (`ctx.emitInbound`), and BusEventBus observability.
 */
export class ExtensionHost {
  #entries = new Map();
  #store;
  #subscription = null;
  #runtimeSub = null;
  #timer = null;
  #running = false;
  #pumping = null;
  #again = false;
  #onError;
  #identity;
  #protocol;
  #events;
  #scrubber;
  #attachRuntimeOnStart;
  #stopController = new AbortController();
  #clock;
  #outboundPipeline;
  #inboundPipeline;
  #inRuntimeDispatch = new Set();

  constructor({
    config = {},
    extensions = null,
    eventSource = null,
    store = null,
    stateDir = null,
    state = null,
    pollMs = DEFAULT_POLL_MS,
    batchSize = DEFAULT_BATCH_SIZE,
    maxEventsPerTick = null,
    backboneName = null,
    identity = null,
    protocol = null,
    events = null,
    scrubber = null,
    attachRuntimeEvents = false,
    retryBaseMs = undefined,
    retryMaxMs = DEFAULT_RETRY_MAX_MS,
    maxRetries = DEFAULT_MAX_RETRIES,
    deadLetterOnExhaust = true,
    circuitThreshold = DEFAULT_CIRCUIT_THRESHOLD,
    circuitCooldownMs = DEFAULT_CIRCUIT_COOLDOWN_MS,
    startRetryBaseMs = undefined,
    clock = Date.now,
    onError = () => {},
    env = process.env,
    extensionContexts = {},
  } = {}) {
    if (!Number.isInteger(batchSize) || batchSize < 1) {
      throw new BusError('bad_config', 'ExtensionHost batchSize must be a positive integer');
    }
    if (!Number.isInteger(maxRetries) || maxRetries < 0) {
      throw new BusError('bad_config', 'ExtensionHost maxRetries must be a non-negative integer');
    }
    if (retryBaseMs !== undefined && (!Number.isFinite(retryBaseMs) || retryBaseMs < 0)) {
      throw new BusError('bad_config', 'ExtensionHost retryBaseMs must be a non-negative number');
    }
    if (!Number.isFinite(retryMaxMs) || retryMaxMs < 0) {
      throw new BusError('bad_config', 'ExtensionHost retryMaxMs must be a non-negative number');
    }
    if (!Number.isInteger(circuitThreshold) || circuitThreshold < 1) {
      throw new BusError('bad_config', 'ExtensionHost circuitThreshold must be a positive integer');
    }
    if (!Number.isFinite(circuitCooldownMs) || circuitCooldownMs < 0) {
      throw new BusError('bad_config', 'ExtensionHost circuitCooldownMs must be a non-negative number');
    }
    if (typeof clock !== 'function') {
      throw new BusError('bad_config', 'ExtensionHost clock must be a function');
    }

    this.config = config;
    this.pollMs = pollMs;
    this.batchSize = batchSize;
    this.maxEventsPerTick = Number.isInteger(maxEventsPerTick) && maxEventsPerTick >= 1
      ? maxEventsPerTick
      : Math.max(batchSize * 4, 256);
    this.retryBaseMs = retryBaseMs !== undefined ? retryBaseMs : (pollMs > 0 ? DEFAULT_RETRY_BASE_MS : 0);
    this.retryMaxMs = retryMaxMs;
    this.maxRetries = maxRetries;
    this.deadLetterOnExhaust = deadLetterOnExhaust !== false;
    this.circuitThreshold = circuitThreshold;
    this.circuitCooldownMs = circuitCooldownMs;
    this.startRetryBaseMs = startRetryBaseMs !== undefined ? startRetryBaseMs : this.retryBaseMs;
    this.#clock = clock;
    this.#identity = identity;
    this.#protocol = protocol ?? null;
    this.#events = events ?? null;
    this.#scrubber = scrubber ?? null;
    this.#attachRuntimeOnStart = Boolean(attachRuntimeEvents);
    this.#onError = onError;
    this.env = env;

    if (eventSource) {
      this.eventSource = eventSource;
    } else {
      const selected = selectNatsBackboneConfig(config);
      this.eventSource = selected
        ? createNatsEventSource({ config: selected.config, name: selected.name, env, agent: config.agent, identity })
        : null;
    }
    this.backboneName = backboneName ?? this.eventSource?.name ?? 'nats';

    const dir = stateDir ?? state?.dir ?? (config.root ? path.join(config.root, 'state') : null);
    this.#store = store ?? (dir ? new FileExtensionStore(dir) : new MemoryExtensionStore());

    this.#outboundPipeline = this.#buildOutboundPipeline();
    this.#inboundPipeline = this.#buildInboundPipeline();

    const list = extensions
      ? (extensions instanceof Map ? [...extensions.values()] : extensions)
      : Object.entries(config.extensions ?? {}).map(([name, cfg]) =>
          createExtension(name, cfg, {
            env,
            agent: cfg.agent ?? config.agent,
            admins: config.rooms?.admins ?? [],
            ...(extensionContexts[name] ?? {}),
          }),
        );

    for (const ext of list) {
      checkExtension(ext);
      if (this.#entries.has(ext.name)) {
        throw new BusError('bad_config', `duplicate extension name "${ext.name}"`);
      }
      this.#entries.set(ext.name, {
        name: ext.name,
        extension: ext,
        rooms: ext.rooms ? [...ext.rooms] : null,
        markers: ext.markers ? ext.markers.map((m) => String(m).toUpperCase()) : null,
        started: false,
        startAttempts: 0,
        startRetryAt: 0,
        healthy: true,
        lastError: null,
        retryState: {
          seq: null,
          attempts: 0,
          nextRetryAt: 0,
        },
        circuit: {
          state: 'closed',
          consecutiveFailures: 0,
          openedAt: null,
          nextProbeAt: 0,
        },
        stats: {
          delivered: 0,
          batches: 0,
          skipped_paused: 0,
          skipped_loop: 0,
          skipped_filter: 0,
          skipped_backoff: 0,
          skipped_circuit: 0,
          dead_lettered: 0,
          retried: 0,
          errors: 0,
          bridged_inbound: 0,
          inbound_skipped_loop: 0,
          inbound_errors: 0,
          runtime_events: 0,
        },
      });
    }
  }

  get store() {
    return this.#store;
  }

  get events() {
    return this.#events;
  }

  get protocol() {
    return this.#protocol;
  }

  get scrubber() {
    return this.#scrubber;
  }

  get extensions() {
    return new Map([...this.#entries.entries()].map(([k, v]) => [k, v.extension]));
  }

  /** Register a custom outbound interceptor into a mutable slot of EXTENSION_OUTBOUND_SLOTS. */
  useOutbound(slot, handler, opts) {
    return this.#outboundPipeline.use(slot, handler, opts);
  }

  /** Register a custom inbound interceptor into a mutable slot of EXTENSION_INBOUND_SLOTS. */
  useInbound(slot, handler, opts) {
    return this.#inboundPipeline.use(slot, handler, opts);
  }

  /** Inspect outbound and inbound InterceptorPipeline slot registrations. */
  inspectPipelines() {
    return {
      outbound: this.#outboundPipeline.inspect(),
      inbound: this.#inboundPipeline.inspect(),
    };
  }

  #now() {
    return Number(this.#clock());
  }

  #scrubText(text) {
    return this.#scrubber && typeof this.#scrubber.scrubText === 'function'
      ? this.#scrubber.scrubText(text)
      : scrubText(text);
  }

  #redactDeep(value) {
    return this.#scrubber && typeof this.#scrubber.redactDeep === 'function'
      ? this.#scrubber.redactDeep(value)
      : redactDeep(value);
  }

  #emit(type, data, { actor = null } = {}) {
    if (!this.#events || typeof this.#events.emit !== 'function') return;
    try {
      this.#events.emit({
        type,
        tier: EVENT_TIERS.RUNTIME,
        source: 'extension-host',
        actor,
        data: this.#redactDeep(data),
      });
    } catch {
      /* never allow telemetry listeners to break host execution */
    }
  }

  #isPermanentError(err) {
    if (!err || typeof err !== 'object') return false;
    if (err instanceof BusError) return !isRetryableError(err);
    const info = classifyError(err);
    if (info.retryable) return false;
    // Generic untyped Error('boom') classifies as internal/default: treat as retryable
    // so transient unknown faults retry up to maxRetries before dead-lettering.
    return info.category !== 'internal';
  }

  #backoffDelay(attempt, baseMs = this.retryBaseMs) {
    if (!Number.isFinite(baseMs) || baseMs <= 0) return 0;
    const raw = baseMs * (2 ** Math.max(0, attempt - 1));
    return Math.min(this.retryMaxMs, raw);
  }

  #formatError(err) {
    const info = classifyError(err);
    return {
      code: typeof err?.code === 'string' && err.code ? err.code : info.code,
      category: info.category,
      retryable: !this.#isPermanentError(err),
      message: this.#scrubText(err?.message ?? String(err ?? 'extension error')),
    };
  }

  #recordFault(entry, phase, err) {
    const message = this.#scrubText(err?.message ?? 'extension error');
    const code = err?.code ?? 'extension_error';
    entry.healthy = false;
    entry.lastError = { phase, code, message, at: new Date(this.#now()).toISOString() };
    if (phase === 'inbound') entry.stats.inbound_errors++;
    else entry.stats.errors++;
    this.#onError({ extension: entry.name, phase, code, message });
    this.#emit('extension.fault', { extension: entry.name, phase, code, message });
  }

  #resetRecoveryState(entry) {
    entry.healthy = true;
    entry.retryState.seq = null;
    entry.retryState.attempts = 0;
    entry.retryState.nextRetryAt = 0;
    entry.circuit.state = 'closed';
    entry.circuit.consecutiveFailures = 0;
    entry.circuit.openedAt = null;
    entry.circuit.nextProbeAt = 0;
  }

  #contextFor(entry) {
    return {
      extension: entry.name,
      backbone: this.backboneName,
      transactional: true,
      signal: this.#stopController.signal,
      events: this.#events,
      getCursor: (key) => this.#store.getCheckpoint(entry.name).then((cp) => cp.cursors?.[key]),
      setCursor: (key, cursor) => this.#store.setCheckpoint(entry.name, { cursors: { [key]: cursor } }),
      emitInbound: (item) => this.#handlePushInbound(entry, item),
    };
  }

  #hasAfterDeliverInterceptors() {
    const slot = this.#outboundPipeline.inspect().slots.find((s) => s.name === 'after_deliver');
    return Boolean(slot && slot.interceptors.length > 0);
  }

  #buildOutboundPipeline() {
    return new InterceptorPipeline(EXTENSION_OUTBOUND_SLOTS, {
      name: 'extension-outbound',
      coreHandlers: {
        core_pause: async (ctx, next) => {
          if (await this.#store.isPaused(ctx.entry.name)) {
            ctx.entry.stats.skipped_paused++;
            return { delivered: false, reason: 'paused', advance: false };
          }
          return next();
        },
        core_gate: async (ctx, next) => {
          const caps = ctx.entry.extension.capabilities();
          const mode = ctx.entry.extension.mode;
          const ev = ctx.event;
          if (ev.kind === 'protocol' || ev.kind === 'binding') {
            if (mode !== 'tap' && !caps.tap) {
              ctx.entry.stats.skipped_filter++;
              return { delivered: false, reason: 'tap_only_event', advance: true };
            }
          } else if (['create', 'update', 'members', 'archive'].includes(ev.kind)) {
            if (!caps.rooms || (mode === 'tap' ? !caps.tap : !caps.replicate)) {
              ctx.entry.stats.skipped_filter++;
              return { delivered: false, reason: 'rooms_unsupported', advance: true };
            }
          } else if (ev.kind === 'post') {
            if (mode === 'tap' ? !caps.tap : !caps.replicate) {
              ctx.entry.stats.skipped_filter++;
              return { delivered: false, reason: 'direction_mode_gate', advance: true };
            }
          } else if (mode !== 'tap' && !caps.tap) {
            ctx.entry.stats.skipped_filter++;
            return { delivered: false, reason: 'tap_only_event', advance: true };
          }
          return next();
        },
        core_loop: async (ctx, next) => {
          if (ctx.event.kind === 'post' && ctx.event.envelope && hasVia(ctx.event.envelope, ctx.entry.name)) {
            ctx.entry.stats.skipped_loop++;
            return { delivered: false, reason: 'loop', advance: true };
          }
          return next();
        },
        core_filter: async (ctx, next) => {
          const roomName = roomNameOf(ctx.event);
          if (ctx.entry.rooms && roomName !== undefined && !matchesPatternList(ctx.entry.rooms, roomName)) {
            ctx.entry.stats.skipped_filter++;
            return { delivered: false, reason: 'room_filtered', advance: true };
          }
          if (ctx.entry.markers && ctx.event.kind === 'post') {
            const marker = String(ctx.event.envelope?.marker ?? '').toUpperCase();
            if (!ctx.entry.markers.includes(marker)) {
              ctx.entry.stats.skipped_filter++;
              return { delivered: false, reason: 'marker_filtered', advance: true };
            }
          }
          return next();
        },
        core_scrub: async (ctx, next) => {
          ctx.prepared = scrubEvent(ctx.event, this.#scrubber);
          return next();
        },
        core_deliver: async (ctx, next) => {
          if (ctx.deferDeliver) {
            ctx.result = { deferred: true, prepared: ctx.prepared, event: ctx.rawEvent };
            return next();
          }
          ctx.result = await this.#deliverSinglePrepared(ctx.entry, ctx.rawEvent, ctx.prepared);
          return next();
        },
      },
    });
  }

  #buildInboundPipeline() {
    return new InterceptorPipeline(EXTENSION_INBOUND_SLOTS, {
      name: 'extension-inbound',
      coreHandlers: {
        core_pause: async (ctx, next) => {
          if (await this.#store.isPaused(ctx.entry.name)) {
            return { bridged: false, reason: 'paused' };
          }
          return next();
        },
        core_gate: async (ctx, next) => {
          const caps = ctx.entry.extension.capabilities();
          if (ctx.entry.extension.mode !== 'bridge' || !caps.ingest) {
            return { bridged: false, reason: 'direction_mode_gate' };
          }
          return next();
        },
        core_validate: async (ctx, next) => {
          if (!ctx.envelope || problems(ctx.envelope).length > 0) {
            return { bridged: false, reason: 'invalid_envelope' };
          }
          return next();
        },
        core_loop: async (ctx, next) => {
          if (hasVia(ctx.envelope, ctx.entry.name) || (this.backboneName && hasVia(ctx.envelope, this.backboneName))) {
            ctx.entry.stats.inbound_skipped_loop++;
            return { bridged: false, reason: 'loop' };
          }
          return next();
        },
        core_filter: async (ctx, next) => {
          if (ctx.entry.rooms && !matchesPatternList(ctx.entry.rooms, ctx.envelope.room)) {
            return { bridged: false, reason: 'room_filtered' };
          }
          if (ctx.entry.markers && !ctx.entry.markers.includes(String(ctx.envelope.marker).toUpperCase())) {
            return { bridged: false, reason: 'marker_filtered' };
          }
          if (await this.#store.hasInboundSeen(ctx.entry.name, ctx.envelope.id)) {
            return { bridged: false, reason: 'duplicate' };
          }
          return next();
        },
        core_scrub: async (ctx, next) => {
          const scrubbed = scrubEnvelope(ctx.envelope, this.#scrubber);
          let bridged = stampVia(scrubbed, ctx.entry.name);
          if (this.#protocol?.prepare) {
            bridged = await this.#protocol.prepare(bridged);
          }
          if (
            this.#identity?.signEnvelope
            && (bridged.from === this.#identity.principal || bridged.from === this.#identity.mailbox)
          ) {
            bridged = this.#identity.signEnvelope(bridged);
          }
          const rawKind = ctx.item?.sender_kind
            ?? ctx.item?.kind
            ?? (ctx.item?.raw?.person === true ? 'person' : 'agent');
          const senderKind = rawKind === 'person' ? 'person' : 'agent';
          ctx.bridged = bridged;
          ctx.origin = { extension: ctx.entry.name, sender_kind: senderKind };
          return next();
        },
        core_publish: async (ctx, next) => {
          if (typeof this.eventSource?.publish !== 'function') {
            throw new BusError('bad_extension', 'backbone event source does not support inbound publishing');
          }
          await this.eventSource.publish(ctx.bridged, {
            extension: ctx.entry.name,
            raw: ctx.item?.raw,
            origin: ctx.origin,
          });
          await this.#store.markInboundSeen(ctx.entry.name, ctx.bridged.id);
          ctx.entry.stats.bridged_inbound++;
          ctx.result = { bridged: true, id: ctx.bridged.id, origin: ctx.origin };
          return next();
        },
      },
    });
  }

  async #deadLetterEvent(entry, event, err, { reason, attempts }) {
    const cleanEvent = scrubEvent(event, this.#scrubber);
    const formattedErr = this.#formatError(err);
    let record = null;
    if (typeof this.#store.addDeadLetter === 'function') {
      record = await this.#store.addDeadLetter(entry.name, {
        event: cleanEvent,
        error: formattedErr,
        at: new Date(this.#now()).toISOString(),
        attempts,
      });
    }
    entry.stats.dead_lettered++;
    this.#emit('extension.dead_lettered', {
      extension: entry.name,
      seq: event.seq ?? null,
      id: record?.id ?? null,
      code: formattedErr.code,
      reason,
      attempts,
    });
    entry.retryState.seq = null;
    entry.retryState.attempts = 0;
    entry.retryState.nextRetryAt = 0;
    if (event.seq !== undefined && event.seq !== null) {
      await this.#store.setCheckpoint(entry.name, { seq: event.seq });
    }
    return { delivered: false, reason: 'dead_lettered', deadLetter: record, advance: true };
  }

  async #handleOutboundError(entry, event, err) {
    this.#recordFault(entry, 'outbound', err);

    if (this.#isPermanentError(err)) {
      return this.#deadLetterEvent(entry, event, err, { reason: 'permanent', attempts: 1 });
    }

    if (entry.retryState.seq === event.seq) {
      entry.retryState.attempts += 1;
      entry.stats.retried++;
    } else {
      entry.retryState.seq = event.seq;
      entry.retryState.attempts = 1;
    }
    const attempts = entry.retryState.attempts;

    entry.circuit.consecutiveFailures += 1;
    const shouldOpenCircuit = entry.circuit.state === 'half-open'
      || entry.circuit.consecutiveFailures >= this.circuitThreshold;
    if (shouldOpenCircuit) {
      entry.circuit.state = 'open';
      entry.circuit.openedAt = new Date(this.#now()).toISOString();
      entry.circuit.nextProbeAt = this.#now() + this.circuitCooldownMs;
      this.#emit('extension.circuit_open', {
        extension: entry.name,
        seq: event.seq ?? null,
        failures: entry.circuit.consecutiveFailures,
        cooldown_ms: this.circuitCooldownMs,
        code: err?.code ?? classifyError(err).code,
      });
    }

    if (attempts > this.maxRetries && this.deadLetterOnExhaust) {
      const dlqRes = await this.#deadLetterEvent(entry, event, err, { reason: 'retries_exhausted', attempts });
      return { ...dlqRes, circuitOpen: entry.circuit.state === 'open' };
    }

    const delayMs = this.#backoffDelay(attempts, this.retryBaseMs);
    entry.retryState.nextRetryAt = this.#now() + delayMs;
    return {
      delivered: false,
      reason: entry.circuit.state === 'open' ? 'circuit_open' : 'error',
      advance: false,
      circuitOpen: entry.circuit.state === 'open',
    };
  }

  async #deliverSinglePrepared(entry, rawEvent, prepared) {
    try {
      await entry.extension.onEvent(prepared, this.#contextFor(entry));
      this.#resetRecoveryState(entry);
      entry.stats.delivered++;
      if (rawEvent.seq !== undefined && rawEvent.seq !== null) {
        await this.#store.setCheckpoint(entry.name, { seq: rawEvent.seq });
      }
      return { delivered: true, advance: true };
    } catch (err) {
      return this.#handleOutboundError(entry, rawEvent, err);
    }
  }

  async #deliverPreparedBatch(entry, batch) {
    if (!batch.length) return { delivered: 0, halted: false, lastSeq: null };
    if (batch.length === 1) {
      const item = batch[0];
      const res = await this.#deliverSinglePrepared(entry, item.event, item.prepared);
      return {
        delivered: res.delivered ? 1 : 0,
        halted: !res.advance || Boolean(res.circuitOpen),
        lastSeq: res.advance ? item.event.seq : null,
      };
    }

    try {
      await entry.extension.onBatch(batch.map((b) => b.prepared), this.#contextFor(entry));
      this.#resetRecoveryState(entry);
      entry.stats.delivered += batch.length;
      entry.stats.batches += 1;
      const lastSeq = batch.at(-1).event.seq;
      if (lastSeq !== undefined && lastSeq !== null) {
        await this.#store.setCheckpoint(entry.name, { seq: lastSeq });
      }
      return { delivered: batch.length, halted: false, lastSeq };
    } catch (err) {
      if (this.#isPermanentError(err)) {
        // Isolate the poison-pill event inside the batch so healthy items still deliver.
        let delivered = 0;
        let lastSeq = null;
        for (const item of batch) {
          const res = await this.#deliverSinglePrepared(entry, item.event, item.prepared);
          if (res.delivered) delivered++;
          if (res.advance) {
            lastSeq = item.event.seq;
          } else {
            return { delivered, halted: true, lastSeq };
          }
          if (res.circuitOpen) return { delivered, halted: true, lastSeq };
        }
        return { delivered, halted: false, lastSeq };
      }

      const first = batch[0];
      const res = await this.#handleOutboundError(entry, first.event, err);
      return {
        delivered: 0,
        halted: !res.advance || Boolean(res.circuitOpen),
        lastSeq: res.advance ? first.event.seq : null,
      };
    }
  }

  /**
   * Ordered outbound Chain of Responsibility via `EXTENSION_OUTBOUND_SLOTS`.
   */
  async #runOutboundChain(entry, rawEvent, { deferDeliver = false } = {}) {
    const ctx = {
      host: this,
      entry,
      extension: entry.name,
      rawEvent,
      event: rawEvent,
      prepared: null,
      deferDeliver,
      result: null,
    };
    const out = await this.#outboundPipeline.execute(ctx, (c) => c.result);
    if (out?.veto === true) {
      entry.stats.skipped_filter++;
      return { delivered: false, reason: out.reason ?? 'vetoed', vetoed: true, advance: true };
    }
    return out ?? { delivered: false, reason: 'skipped', advance: true };
  }

  /**
   * Ordered inbound Chain of Responsibility via `EXTENSION_INBOUND_SLOTS`.
   */
  async #runInboundChain(entry, item) {
    const ctx = {
      host: this,
      entry,
      extension: entry.name,
      item,
      envelope: item?.envelope ?? null,
      bridged: null,
      origin: null,
      result: null,
    };
    const out = await this.#inboundPipeline.execute(ctx, (c) => c.result);
    if (out?.veto === true) {
      return { bridged: false, reason: out.reason ?? 'vetoed', vetoed: true };
    }
    return out ?? { bridged: false, reason: 'skipped' };
  }

  async #handlePushInbound(entry, item) {
    if (!this.#running || !entry.extension.enabled || !entry.started) {
      return { bridged: false, reason: 'stopped' };
    }
    const extCtx = this.#contextFor(entry);
    try {
      const res = await this.#runInboundChain(entry, item);
      if (res?.bridged) {
        if (item?.cursorKey && item?.cursor !== undefined) {
          await this.#store.setCheckpoint(entry.name, { cursors: { [item.cursorKey]: item.cursor } });
        }
        try {
          await entry.extension.ackInbound?.([item], extCtx);
        } catch {
          /* ack hooks must not undo committed publishes */
        }
        if (entry.lastError?.phase === 'inbound') entry.healthy = true;
      } else if (res?.reason === 'invalid_envelope' || res?.vetoed) {
        try {
          await entry.extension.nackInbound?.(item, new BusError('invalid_envelope', res.reason ?? 'rejected'), extCtx);
        } catch {
          /* isolate nack errors */
        }
      }
      return res;
    } catch (err) {
      this.#recordFault(entry, 'inbound', err);
      try {
        await entry.extension.nackInbound?.(item, err, extCtx);
      } catch {
        /* isolate nack errors */
      }
      return { bridged: false, reason: 'error', code: err?.code ?? 'extension_error' };
    }
  }

  /**
   * Subscribe `tap` extensions to runtime `BusEventBus` events (`tier === 'runtime'` by default).
   * Returns `{ close() }` to detach cleanly (also closed automatically by `host.stop()`).
   */
  attachRuntimeEvents(pattern = '*', { tier = EVENT_TIERS.RUNTIME } = {}) {
    if (!this.#events || typeof this.#events.on !== 'function') {
      return { close() {} };
    }
    this.#runtimeSub?.close?.();
    const sub = this.#events.on(pattern, async (busEvent) => {
      if (tier && busEvent.tier !== tier) return;
      const rawRuntimeEvt = {
        id: busEvent.id,
        seq: null,
        cursor: null,
        kind: 'runtime',
        event_type: busEvent.type,
        tier: busEvent.tier,
        ts: busEvent.ts,
        source: busEvent.source,
        actor: busEvent.actor,
        data: busEvent.data,
      };
      const prepared = scrubEvent(rawRuntimeEvt, this.#scrubber);
      for (const entry of this.#entries.values()) {
        if (!entry.extension.enabled || !entry.started) continue;
        const caps = entry.extension.capabilities();
        if (entry.extension.mode !== 'tap' || !caps.tap) continue;
        if (entry.extension.runtimeEvents === false) continue;
        if (
          Array.isArray(entry.extension.runtimeEvents)
          && !entry.extension.runtimeEvents.some((p) => matchesEventPattern(p, busEvent))
        ) {
          continue;
        }
        if (this.#inRuntimeDispatch.has(entry.name)) continue;
        if (entry.circuit.state === 'open') continue;
        if (await this.#store.isPaused(entry.name)) continue;

        this.#inRuntimeDispatch.add(entry.name);
        try {
          await entry.extension.onEvent(prepared, this.#contextFor(entry));
          entry.stats.runtime_events++;
        } catch (err) {
          this.#recordFault(entry, 'runtime_tap', err);
        } finally {
          this.#inRuntimeDispatch.delete(entry.name);
        }
      }
    });
    this.#runtimeSub = sub;
    return {
      close: () => {
        if (this.#runtimeSub === sub) this.#runtimeSub = null;
        sub.close();
      },
    };
  }

  async #attemptStart(entry, { recovered = false } = {}) {
    try {
      await entry.extension.start(this.#contextFor(entry));
      entry.started = true;
      entry.healthy = true;
      entry.startAttempts = 0;
      entry.startRetryAt = 0;
      if (recovered && entry.lastError?.phase === 'start') entry.lastError = null;
      this.#emit('extension.started', {
        extension: entry.name,
        type: entry.extension.type,
        mode: entry.extension.mode,
        ...(recovered ? { recovered: true } : {}),
      });
      return true;
    } catch (err) {
      entry.started = false;
      this.#recordFault(entry, 'start', err);
      if (isRetryableError(err)) {
        entry.startAttempts += 1;
        entry.startRetryAt = this.#now() + this.#backoffDelay(entry.startAttempts, this.startRetryBaseMs);
      } else {
        entry.startRetryAt = 0;
      }
      return false;
    }
  }

  async #retryPendingStarts() {
    if (!this.#running) return;
    const now = this.#now();
    for (const entry of this.#entries.values()) {
      if (!entry.extension.enabled || entry.started || entry.startRetryAt <= 0) continue;
      if (now < entry.startRetryAt) continue;
      if (await this.#store.isPaused(entry.name)) continue;
      await this.#attemptStart(entry, { recovered: true });
    }
  }

  async start() {
    if (this.#running) return;
    if (this.#stopController.signal.aborted) {
      this.#stopController = new AbortController();
    }
    this.#running = true;
    for (const entry of this.#entries.values()) {
      if (!entry.extension.enabled) continue;
      await this.#attemptStart(entry);
    }
    if (this.#attachRuntimeOnStart && this.#events && !this.#runtimeSub) {
      this.attachRuntimeEvents();
    }
    if (typeof this.eventSource?.subscribe === 'function') {
      try {
        this.#subscription = await this.eventSource.subscribe(() => {
          void this.syncOnce();
        });
      } catch (err) {
        this.#onError({ extension: null, phase: 'subscribe', code: err?.code ?? 'error', message: this.#scrubText(err?.message ?? '') });
      }
    }
    await this.syncOnce();
    if (this.#running && this.pollMs > 0 && Number.isFinite(this.pollMs)) {
      this.#timer = setInterval(() => {
        void this.syncOnce();
      }, this.pollMs);
      this.#timer.unref?.();
    }
  }

  /**
   * Perform one coalesced outbound + inbound synchronization pass across all enabled extensions.
   */
  async syncOnce() {
    this.#again = true;
    if (this.#pumping) return this.#pumping;
    this.#pumping = (async () => {
      while (this.#again) {
        this.#again = false;
        await this.#retryPendingStarts();
        await this.#pumpOutbound();
        const bridged = await this.#pumpInbound();
        if (bridged > 0) await this.#pumpOutbound();
      }
    })();
    try {
      await this.#pumping;
    } finally {
      this.#pumping = null;
    }
  }

  async #pumpOutbound() {
    if (!this.eventSource) return;
    const active = [...this.#entries.values()].filter((e) => e.extension.enabled && e.started);
    if (!active.length) return;

    const now = this.#now();
    const eligible = [];
    for (const entry of active) {
      if (await this.#store.isPaused(entry.name)) continue;
      if (entry.circuit.state === 'open') {
        if (now >= entry.circuit.nextProbeAt) {
          entry.circuit.state = 'half-open';
        } else {
          entry.stats.skipped_circuit++;
          continue;
        }
      }
      if (entry.retryState.nextRetryAt > 0 && now < entry.retryState.nextRetryAt) {
        entry.stats.skipped_backoff++;
        continue;
      }
      const cp = await this.#store.getCheckpoint(entry.name);
      eligible.push({ entry, seq: cp.seq });
    }

    // All extensions are paused, backing off, or circuit-open: read 0 events from JetStream!
    if (!eligible.length) return;

    // Sort ascending so extensions sharing near-identical cursors reuse the bounded read-ahead window.
    eligible.sort((a, b) => a.seq - b.seq);

    const fetchedSpans = [];
    const readRange = async (afterSeq, limit) => {
      for (const span of fetchedSpans) {
        if (span.afterSeq <= afterSeq && (afterSeq < span.lastSeq || (afterSeq === span.lastSeq && span.eof))) {
          const slice = span.events.filter((e) => e.seq > afterSeq).slice(0, limit);
          if (slice.length === limit || span.eof) {
            return { events: slice, eof: span.eof && (afterSeq + slice.length >= span.lastSeq || slice.length < limit) };
          }
        }
      }
      const events = await this.eventSource.readAfter(afterSeq, limit);
      const lastSeq = events.length ? events.at(-1).seq : afterSeq;
      const eof = events.length < limit;
      fetchedSpans.push({ afterSeq, lastSeq, eof, events });
      if (fetchedSpans.length > MAX_READ_AHEAD_SPANS) fetchedSpans.shift();
      return { events, eof };
    };

    const hasAfterDeliver = this.#hasAfterDeliverInterceptors();

    for (const item of eligible) {
      const { entry } = item;
      let cursor = item.seq;
      let processed = 0;
      const useBatching = hasCustomBatch(entry.extension) && !hasAfterDeliver;
      const maxBatch = Math.max(
        1,
        Math.min(
          Number.isInteger(entry.extension.batchSize) && entry.extension.batchSize >= 1
            ? entry.extension.batchSize
            : this.batchSize,
          this.batchSize,
        ),
      );

      while (processed < this.maxEventsPerTick) {
        const remainingBudget = this.maxEventsPerTick - processed;
        const limit = Math.min(this.batchSize, remainingBudget);
        let page;
        try {
          page = await readRange(cursor, limit);
        } catch (err) {
          this.#onError({
            extension: null,
            phase: 'backbone_read',
            code: err?.code ?? 'error',
            message: this.#scrubText(err?.message ?? ''),
          });
          break;
        }
        if (!page.events.length) break;

        let halted = false;
        const canBatchPage = useBatching && page.events.length > 1 && maxBatch > 1 && entry.circuit.state !== 'half-open';

        if (canBatchPage) {
          let pendingBatch = [];
          const flushBatch = async () => {
            if (!pendingBatch.length) return true;
            const res = await this.#deliverPreparedBatch(entry, pendingBatch);
            pendingBatch = [];
            if (res.lastSeq !== null) cursor = res.lastSeq;
            if (res.halted) {
              halted = true;
              return false;
            }
            return true;
          };

          for (const event of page.events) {
            if (event.seq <= cursor) continue;
            processed++;
            const prep = await this.#runOutboundChain(entry, event, { deferDeliver: true });
            if (prep.deferred) {
              pendingBatch.push({ event, prepared: prep.prepared });
              if (pendingBatch.length >= maxBatch) {
                if (!(await flushBatch())) break;
              }
            } else {
              if (!(await flushBatch())) break;
              if (prep.advance) {
                await this.#store.setCheckpoint(entry.name, { seq: event.seq });
                cursor = event.seq;
              } else {
                halted = true;
                break;
              }
            }
          }
          if (!halted) await flushBatch();
        } else {
          for (const event of page.events) {
            if (event.seq <= cursor) continue;
            processed++;
            const wasHalfOpen = entry.circuit.state === 'half-open';
            const res = await this.#runOutboundChain(entry, event);
            if (res.advance) {
              if (!res.delivered && res.reason !== 'dead_lettered') {
                await this.#store.setCheckpoint(entry.name, { seq: event.seq });
              }
              cursor = event.seq;
              if (res.circuitOpen) {
                halted = true;
                break;
              }
              // Half-open probe succeeded on a delivered event -> circuit is now closed; continue normally.
              if (wasHalfOpen && !res.delivered && entry.circuit.state === 'half-open') {
                // Skipped event did not probe the endpoint; continue to find a real deliverable event.
                continue;
              }
            } else {
              halted = true;
              break;
            }
          }
        }

        if (halted || page.eof || page.events.length < limit) break;
      }
    }
  }

  async #pumpInbound() {
    let bridged = 0;
    const now = this.#now();
    for (const entry of this.#entries.values()) {
      if (!entry.extension.enabled || !entry.started) continue;
      if (entry.extension.mode !== 'bridge' || !entry.extension.capabilities().ingest) continue;
      if (await this.#store.isPaused(entry.name)) continue;
      if (entry.circuit.state === 'open' && now < entry.circuit.nextProbeAt) continue;

      const extCtx = this.#contextFor(entry);
      try {
        const polled = await entry.extension.pollInbound(extCtx);
        let items;
        let pendingCursor;
        let pendingCursorKey = null;
        let pendingCursors = null;
        if (Array.isArray(polled)) {
          items = polled;
        } else if (isPlainObject(polled)) {
          items = Array.isArray(polled.items) ? polled.items : [];
          pendingCursor = polled.cursor;
          pendingCursorKey = polled.cursorKey ?? polled.cursor_key ?? null;
          pendingCursors = isPlainObject(polled.cursors) ? polled.cursors : null;
        } else {
          items = [];
        }

        let itemFailed = false;
        const committed = [];
        for (const item of items) {
          try {
            const res = await this.#runInboundChain(entry, item);
            if (res?.bridged) {
              bridged++;
              committed.push(item);
            } else if (res?.reason === 'paused') {
              itemFailed = true;
            } else if (res?.reason === 'invalid_envelope' || res?.vetoed) {
              committed.push(item);
              try {
                await entry.extension.nackInbound?.(item, new BusError('invalid_envelope', res.reason ?? 'rejected'), extCtx);
              } catch {
                /* isolate nack errors */
              }
            } else {
              // Terminal skip (loop, duplicate, room_filtered, marker_filtered)
              committed.push(item);
            }
          } catch (err) {
            itemFailed = true;
            this.#recordFault(entry, 'inbound', err);
            try {
              await entry.extension.nackInbound?.(item, err, extCtx);
            } catch {
              /* isolate nack errors */
            }
          }
        }

        if (!itemFailed) {
          const cursorPatch = {};
          if (pendingCursors) Object.assign(cursorPatch, pendingCursors);
          if (pendingCursorKey && pendingCursor !== undefined) {
            cursorPatch[pendingCursorKey] = pendingCursor;
          }
          if (Object.keys(cursorPatch).length > 0) {
            await this.#store.setCheckpoint(entry.name, { cursors: cursorPatch });
          }
          if (committed.length > 0 || Object.keys(cursorPatch).length > 0) {
            try {
              await entry.extension.ackInbound?.(committed, extCtx);
            } catch (ackErr) {
              this.#recordFault(entry, 'inbound', ackErr);
            }
          }
          if (entry.lastError?.phase === 'inbound') entry.healthy = true;
        }
      } catch (err) {
        this.#recordFault(entry, 'inbound', err);
      }
    }
    return bridged;
  }

  /**
   * Replay dead-lettered events for `name` (optionally filtered by `seq` or `id`).
   * Successful replays are removed from the extension's DLQ.
   */
  async replayDeadLetters(name, { seq = null, id = null, limit = Infinity } = {}) {
    const entry = this.#entries.get(name);
    if (!entry) throw new BusError('not_found', `unknown extension "${name}"`);
    if (typeof this.#store.listDeadLetters !== 'function') {
      throw new BusError('bad_store', 'extension store does not support dead-letter queues');
    }
    const all = await this.#store.listDeadLetters(name);
    let targets = all;
    if (seq !== null && seq !== undefined) {
      targets = all.filter((r) => r.seq !== null && r.seq !== undefined && String(r.seq) === String(seq));
      if (!targets.length) throw new BusError('not_found', `no dead-letter entry for "${name}" at seq ${seq}`);
    } else if (id !== null && id !== undefined) {
      targets = all.filter((r) => matchesDeadLetterKey(r, id));
      if (!targets.length) throw new BusError('not_found', `no dead-letter entry for "${name}" matching "${id}"`);
    }
    if (Number.isFinite(limit) && limit >= 0) {
      targets = targets.slice(0, limit);
    }

    const items = [];
    let replayed = 0;
    let failed = 0;
    for (const record of targets) {
      const prepared = scrubEvent(record.event, this.#scrubber);
      try {
        await entry.extension.onEvent(prepared, this.#contextFor(entry));
        await this.#store.removeDeadLetter(name, record.id);
        this.#resetRecoveryState(entry);
        entry.stats.delivered++;
        replayed++;
        items.push({ id: record.id, seq: record.seq, ok: true });
      } catch (err) {
        this.#recordFault(entry, 'dlq_replay', err);
        const formatted = this.#formatError(err);
        await this.#store.addDeadLetter(name, {
          ...record,
          error: formatted,
          at: new Date(this.#now()).toISOString(),
          attempts: (record.attempts ?? 1) + 1,
        });
        failed++;
        items.push({ id: record.id, seq: record.seq, ok: false, code: formatted.code, message: formatted.message });
      }
    }
    return { extension: name, replayed, failed, items };
  }

  async pause(name) {
    if (name !== 'ALL' && !this.#entries.has(name)) {
      throw new BusError('not_found', `unknown extension "${name}"`);
    }
    await this.#store.setPaused(name, true);
    const affected = name === 'ALL' ? [...this.#entries.values()] : [this.#entries.get(name)];
    for (const entry of affected) {
      try {
        await entry.extension.onPause?.(this.#contextFor(entry));
      } catch (err) {
        this.#recordFault(entry, 'pause', err);
      }
    }
    this.#emit('control.paused', { target: name, scope: 'extension' });
    return { name, paused: true };
  }

  async resume(name) {
    if (name !== 'ALL' && !this.#entries.has(name)) {
      throw new BusError('not_found', `unknown extension "${name}"`);
    }
    await this.#store.setPaused(name, false);
    const affected = name === 'ALL' ? [...this.#entries.values()] : [this.#entries.get(name)];
    for (const entry of affected) {
      entry.retryState.nextRetryAt = 0;
      try {
        await entry.extension.onResume?.(this.#contextFor(entry));
      } catch (err) {
        this.#recordFault(entry, 'resume', err);
      }
    }
    this.#emit('control.resumed', { target: name, scope: 'extension' });
    return { name, paused: false };
  }

  async status() {
    const out = {};
    for (const entry of this.#entries.values()) {
      const cp = await this.#store.getCheckpoint(entry.name);
      const paused = await this.#store.isPaused(entry.name);
      const dlqCount = typeof this.#store.listDeadLetters === 'function'
        ? (await this.#store.listDeadLetters(entry.name)).length
        : 0;
      out[entry.name] = this.#redactDeep({
        type: entry.extension.type,
        mode: entry.extension.mode,
        ...(entry.extension.projection === 'metrics' ? { projection: 'metrics' } : {}),
        enabled: entry.extension.enabled,
        paused,
        healthy: entry.healthy,
        capabilities: entry.extension.capabilities(),
        rooms: entry.rooms,
        markers: entry.markers,
        checkpoint: cp,
        circuit: {
          state: entry.circuit.state,
          consecutive_failures: entry.circuit.consecutiveFailures,
          opened_at: entry.circuit.openedAt,
        },
        dlq_count: dlqCount,
        stats: { ...entry.stats },
        last_error: entry.lastError,
      });
    }
    return {
      running: this.#running,
      backbone: this.backboneName,
      extensions: out,
    };
  }

  async health() {
    const backbone = this.eventSource?.health
      ? await this.eventSource.health().catch((err) => ({ ok: false, code: err?.code ?? 'error', detail: this.#scrubText(err?.message ?? '') }))
      : { ok: true };
    const extensions = {};
    let allOk = backbone.ok !== false;
    for (const entry of this.#entries.values()) {
      const paused = await this.#store.isPaused(entry.name);
      const dlqCount = typeof this.#store.listDeadLetters === 'function'
        ? (await this.#store.listDeadLetters(entry.name)).length
        : 0;
      if (!entry.extension.enabled || paused) {
        extensions[entry.name] = { ok: true, skipped: true, reason: paused ? 'paused' : 'disabled', dlq_count: dlqCount };
        continue;
      }
      try {
        const res = await entry.extension.health();
        const ok = res?.ok !== false && entry.healthy && entry.circuit.state !== 'open';
        if (!ok) allOk = false;
        extensions[entry.name] = this.#redactDeep({
          ...res,
          ok,
          circuit: entry.circuit.state,
          dlq_count: dlqCount,
          ...(entry.lastError && !entry.healthy ? { last_error: entry.lastError } : {}),
        });
      } catch (err) {
        allOk = false;
        extensions[entry.name] = this.#redactDeep({
          ok: false,
          code: err?.code ?? 'error',
          detail: this.#scrubText(err?.message ?? ''),
          circuit: entry.circuit.state,
          dlq_count: dlqCount,
        });
      }
    }
    return { ok: allOk, backbone: this.#redactDeep(backbone), extensions };
  }

  async stop() {
    this.#running = false;
    if (!this.#stopController.signal.aborted) {
      this.#stopController.abort(new BusError('aborted', 'ExtensionHost stopped'));
    }
    if (this.#timer) {
      clearInterval(this.#timer);
      this.#timer = null;
    }
    this.#subscription?.close?.();
    this.#subscription = null;
    this.#runtimeSub?.close?.();
    this.#runtimeSub = null;
    if (this.#pumping) await this.#pumping.catch(() => {});
    await Promise.allSettled([...this.#entries.values()].map(async (e) => {
      e.started = false;
      e.startRetryAt = 0;
      await e.extension.stop();
    }));
  }

  async close() {
    await this.stop();
    await Promise.allSettled([
      this.eventSource?.close?.(),
      this.#store?.close?.(),
    ]);
  }
}
