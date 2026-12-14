import fs from 'node:fs';
import { BusError } from './errors.mjs';
import { canonicalBytes, sha256Hex } from './crypto.mjs';
import { openJetStream, validateNatsConfig } from './nats-client.mjs';

const BUCKET_RE = /^[A-Za-z0-9_-]{1,80}$/;
const DEFAULT_MAX_BYTES = 1024 * 1024;
const DEFAULT_TIMEOUT_MS = 5000;

/**
 * Detect JetStream KV optimistic-concurrency / revision-mismatch errors
 * (JetStream error codes 10071, 10164, or "wrong last sequence/revision").
 */
export function isKvConflict(err) {
  if (!err) return false;
  const codes = [err.code, err.api_error?.err_code, err.cause?.api_error?.err_code, err.err_code];
  if (codes.some((code) => Number(code) === 10071 || Number(code) === 10164)) return true;
  if (/wrong last (?:sequence|revision)/i.test(err.message ?? '')) return true;
  if (/wrong last (?:sequence|revision)/i.test(err.cause?.message ?? '')) return true;
  return false;
}

/**
 * Enumerate keys in a JetStream KV bucket matching `prefix` using paginated
 * `$JS.API.STREAM.INFO.KV_<bucket>` requests (requires no push consumer creation).
 */
export async function listKvKeys(nc, bucket, prefix = '', { timeoutMs = DEFAULT_TIMEOUT_MS } = {}) {
  if (!nc || typeof nc.request !== 'function') {
    throw new BusError('bad_config', 'listKvKeys requires an active NATS connection');
  }
  if (typeof bucket !== 'string' || !BUCKET_RE.test(bucket)) {
    throw new BusError('bad_config', 'Invalid JetStream bucket name');
  }
  if (typeof prefix !== 'string') {
    throw new BusError('bad_config', 'Invalid KV key prefix');
  }
  const base = `$KV.${bucket}.`;
  const matchPrefix = !prefix ? '' : prefix.endsWith('.') ? prefix : `${prefix}.`;
  const filter = `${base}${matchPrefix}>`;
  const keys = [];
  const seen = new Set();
  for (let offset = 0; ;) {
    const reply = await nc.request(
      `$JS.API.STREAM.INFO.KV_${bucket}`,
      Buffer.from(JSON.stringify({ subjects_filter: filter, offset })),
      { timeout: timeoutMs },
    );
    const info = reply.json();
    if (info.error) {
      throw new BusError('kv_list', info.error.description || `Could not list keys in bucket "${bucket}"`);
    }
    const subjects = Object.keys(info.state?.subjects ?? {});
    for (const subject of subjects) {
      if (!subject.startsWith(base)) continue;
      const key = subject.slice(base.length);
      if ((!matchPrefix || key.startsWith(matchPrefix)) && !seen.has(key)) {
        seen.add(key);
        keys.push(key);
      }
    }
    offset += subjects.length;
    if (!subjects.length || offset >= (info.total ?? subjects.length)) break;
  }
  return keys;
}

function authFingerprint(cfg, env) {
  if (cfg.token_env) {
    return sha256Hex(canonicalBytes(['tok', cfg.token_env, env[cfg.token_env] ?? '']));
  }
  if (cfg.user_env) {
    return sha256Hex(canonicalBytes(['usr', env[cfg.user_env] ?? '', env[cfg.password_env] ?? '']));
  }
  if (cfg.creds_file_env) {
    const credsPath = env[cfg.creds_file_env] ?? '';
    let contentHash = '';
    if (credsPath) {
      try {
        contentHash = sha256Hex(fs.readFileSync(credsPath));
      } catch {
        contentHash = 'unreadable';
      }
    }
    return sha256Hex(canonicalBytes(['creds', credsPath, contentHash]));
  }
  return 'none';
}

/**
 * Compute a deterministic, secret-free pool key for a NATS connection configuration.
 * Credentials are hashed with SHA-256 and never stored in raw form.
 */
export function natsPoolKey(config, { env = process.env } = {}) {
  validateNatsConfig(config);
  const servers = (config.servers ?? ['nats://127.0.0.1:4222'])
    .map((s) => new URL(s).toString())
    .sort();
  const tls = config.tls
    ? {
        ca_file: config.tls.ca_file ?? null,
        cert_file: config.tls.cert_file ?? null,
        key_file: config.tls.key_file ?? null,
      }
    : null;
  const descriptor = {
    servers,
    namespace: config.namespace ?? '',
    inbox_prefix: config.inbox_prefix ?? '',
    tls,
    auth: authFingerprint(config, env),
  };
  return sha256Hex(canonicalBytes(descriptor));
}

/**
 * Reference-counted NATS JetStream connection multiplexer keyed by normalized
 * `(servers, namespace, inbox_prefix, tls, authFingerprint)`. Supports explicit
 * isolated connections via `{ isolated: true }`.
 */
export class NatsConnectionPool {
  #entries = new Map();
  #open;

  constructor({ open = openJetStream } = {}) {
    if (typeof open !== 'function') {
      throw new BusError('bad_config', 'NatsConnectionPool open hook must be a function');
    }
    this.#open = open;
  }

  get size() {
    return this.#entries.size;
  }

  keyFor(config, opts = {}) {
    return natsPoolKey(config, opts);
  }

  refCount(key) {
    return this.#entries.get(key)?.refs ?? 0;
  }

  /**
   * Acquire a shared (default) or isolated (`{ isolated: true }`) JetStream connection handle.
   */
  async acquire(config, opts = {}) {
    const { env = process.env, name = 'agent-bus', isolated = false } = opts;
    if (isolated) {
      validateNatsConfig(config);
      const conn = await this.#open(config, { env, name });
      let closed = false;
      const closeOnce = () => {
        if (closed) return Promise.resolve();
        closed = true;
        return conn.close();
      };
      return {
        key: null,
        conn,
        nc: conn.nc,
        js: conn.js,
        jsm: conn.jsm,
        kv: (...args) => conn.kv(...args),
        isolated: true,
        release: closeOnce,
        close: closeOnce,
      };
    }

    const key = this.keyFor(config, { env });
    let entry = this.#entries.get(key);
    if (entry && (entry.closed || entry.conn?.nc?.isClosed?.())) {
      this.#entries.delete(key);
      entry.closed = true;
      entry = undefined;
    }

    if (entry) {
      entry.refs += 1;
      try {
        await entry.promise;
      } catch (err) {
        entry.refs -= 1;
        if (entry.refs <= 0 && this.#entries.get(key) === entry) {
          this.#entries.delete(key);
          entry.closed = true;
        }
        throw err;
      }
      if (entry.closed || !entry.conn) {
        throw new BusError('pool_closed', 'NATS connection pool entry closed during acquire');
      }
    } else {
      entry = { key, refs: 1, conn: null, closed: false, promise: null };
      entry.promise = Promise.resolve().then(() => this.#open(config, { env, name }));
      this.#entries.set(key, entry);
      try {
        const conn = await entry.promise;
        if (entry.closed) {
          // The pool shutdown or final release owns closing a pending connection.
          throw new BusError('pool_closed', 'NATS connection pool entry closed before connect completed');
        }
        entry.conn = conn;
      } catch (err) {
        if (this.#entries.get(key) === entry) {
          this.#entries.delete(key);
        }
        entry.closed = true;
        throw err;
      }
    }

    const boundEntry = entry;
    let released = false;
    const releaseHandle = () => {
      if (released) return Promise.resolve();
      released = true;
      return this.#releaseEntry(key, boundEntry);
    };
    return {
      key,
      conn: boundEntry.conn,
      nc: boundEntry.conn.nc,
      js: boundEntry.conn.js,
      jsm: boundEntry.conn.jsm,
      kv: (...args) => boundEntry.conn.kv(...args),
      isolated: false,
      release: releaseHandle,
      close: releaseHandle,
    };
  }

  async #releaseEntry(key, entry) {
    if (!entry || entry.closed) return;
    entry.refs -= 1;
    if (entry.refs > 0) return;
    if (this.#entries.get(key) === entry) {
      this.#entries.delete(key);
    }
    entry.closed = true;
    const conn = entry.conn ?? (await entry.promise?.catch(() => null));
    await conn?.close?.();
  }

  /** Decrement the reference count for `key`, closing the underlying connection when it reaches 0. */
  async release(key) {
    const entry = this.#entries.get(key);
    if (!entry) return;
    await this.#releaseEntry(key, entry);
  }

  /** Close every pooled connection immediately and clear the pool. */
  async closeAll() {
    const entries = [...this.#entries.values()];
    this.#entries.clear();
    for (const entry of entries) entry.closed = true;
    await Promise.allSettled(
      entries.map(async (entry) => {
        const conn = entry.conn ?? (await entry.promise?.catch(() => null));
        await conn?.close?.();
      }),
    );
  }
}

export const sharedNatsPool = new NatsConnectionPool();

function watchFilter(prefix) {
  if (!prefix || prefix === '>') return '>';
  if (prefix.includes('*') || prefix.includes('>')) return prefix;
  return prefix.endsWith('.') ? `${prefix}>` : `${prefix}.>`;
}

/**
 * Shared JetStream KV JSON client providing revisioned CAS, prefix key listing,
 * and watch subscriptions over a single bucket.
 */
export class NatsKvClient {
  constructor({ nc = null, js = null, kv, bucket, maxBytes = DEFAULT_MAX_BYTES, timeoutMs = DEFAULT_TIMEOUT_MS } = {}) {
    if (!kv || typeof kv.get !== 'function') {
      throw new BusError('bad_config', 'NatsKvClient requires a JetStream KV bucket handle');
    }
    if (typeof bucket !== 'string' || !BUCKET_RE.test(bucket)) {
      throw new BusError('bad_config', 'NatsKvClient requires a valid JetStream bucket name');
    }
    this.nc = nc;
    this.js = js;
    this.kv = kv;
    this.bucket = bucket;
    this.maxBytes = maxBytes;
    this.timeoutMs = timeoutMs;
  }

  #encode(value) {
    const bytes = Buffer.from(JSON.stringify(value), 'utf8');
    if (bytes.length > this.maxBytes) {
      throw new BusError('kv_too_large', `KV value exceeds limit of ${this.maxBytes} bytes`);
    }
    return bytes;
  }

  /** Read and JSON-decode `key`. Returns `{ rev: 0, value: null }` when absent or deleted. */
  async getJson(key) {
    const entry = await this.kv.get(key);
    if (!entry || entry.operation === 'DEL' || entry.operation === 'PURGE') {
      return { rev: 0, value: null };
    }
    const raw = Buffer.from(entry.value);
    if (raw.length > this.maxBytes) {
      throw new BusError('kv_too_large', `KV value exceeds limit of ${this.maxBytes} bytes`);
    }
    return { rev: entry.revision, value: JSON.parse(raw.toString('utf8')) };
  }

  /** Create `key` with JSON `value` only if it does not currently exist (or was deleted). */
  async createJson(key, value) {
    return await this.kv.create(key, this.#encode(value));
  }

  /** Unconditionally store JSON `value` at `key`. */
  async putJson(key, value) {
    return await this.kv.put(key, this.#encode(value));
  }

  /** Update `key` with JSON `value` only when its current revision equals `rev`. */
  async updateJson(key, value, rev) {
    return await this.kv.update(key, this.#encode(value), rev);
  }

  /** Delete (or purge) `key`. */
  async delete(key, { purge = false } = {}) {
    if (purge && typeof this.kv.purge === 'function') {
      await this.kv.purge(key);
      return;
    }
    if (typeof this.kv.delete === 'function') {
      await this.kv.delete(key);
      return;
    }
    if (typeof this.kv.purge === 'function') {
      await this.kv.purge(key);
      return;
    }
    throw new BusError('bad_config', 'KV handle supports neither delete nor purge');
  }

  /**
   * Optimistic compare-and-swap read-modify-write loop over `key`.
   * `mutator(currentValue, currentRev)` returns the next JSON value, or `undefined` to skip writing.
   */
  async cas(key, mutator, { retries = 8 } = {}) {
    if (typeof mutator !== 'function') {
      throw new BusError('bad_config', 'NatsKvClient.cas requires a mutator function');
    }
    if (!Number.isSafeInteger(retries) || retries < 1) {
      throw new BusError('bad_config', 'NatsKvClient.cas retries must be a positive integer');
    }
    for (let attempt = 0; attempt < retries; attempt++) {
      const current = await this.getJson(key);
      const next = await mutator(current.value, current.rev);
      if (next === undefined) {
        return { rev: current.rev, value: current.value, changed: false };
      }
      const bytes = this.#encode(next);
      try {
        const rev = current.rev
          ? await this.kv.update(key, bytes, current.rev)
          : await this.kv.create(key, bytes);
        return { rev: rev ?? current.rev + 1, value: next, changed: true };
      } catch (err) {
        if (isKvConflict(err)) continue;
        const observed = await this.getJson(key).catch(() => null);
        if (observed && observed.rev !== current.rev) continue;
        throw err;
      }
    }
    throw new BusError('kv_conflict', `KV key "${key}" changed concurrently; retry`);
  }

  /** List keys under `prefix` using `$JS.API.STREAM.INFO.KV_<bucket>` (or `kv.keys` fallback). */
  async listKeys(prefix = '') {
    if (this.nc && typeof this.nc.request === 'function') {
      return listKvKeys(this.nc, this.bucket, prefix, { timeoutMs: this.timeoutMs });
    }
    if (typeof this.kv.keys === 'function') {
      const keys = [];
      const iter = await this.kv.keys(watchFilter(prefix));
      for await (const k of iter) keys.push(k);
      return keys;
    }
    throw new BusError('bad_config', 'NatsKvClient requires nc or kv.keys() to list keys');
  }

  /**
   * Watch changes to keys matching `prefix`, invoking `onEvent(event)` for each update.
   * Returns `{ close() }` to stop watching cleanly.
   */
  async watch(prefix, onEvent, opts = {}) {
    if (typeof onEvent !== 'function') {
      throw new BusError('bad_config', 'NatsKvClient.watch requires an onEvent callback');
    }
    const filter = watchFilter(prefix);
    const reportError = (err) => {
      if (typeof opts.onError === 'function') {
        try {
          opts.onError(err);
        } catch {
          // Isolate watcher error handler faults.
        }
      }
    };

    if (!opts.subjectOnly && typeof this.kv.watch === 'function') {
      const watcher = await this.kv.watch({
        key: filter,
        ...(opts.include !== undefined ? { include: opts.include } : {}),
        ...(opts.ignoreDeletes !== undefined ? { ignoreDeletes: opts.ignoreDeletes } : {}),
      });
      let stopped = false;
      const loop = (async () => {
        try {
          for await (const entry of watcher) {
            if (stopped) break;
            const isDel = entry.operation === 'DEL' || entry.operation === 'PURGE';
            let value = null;
            if (!isDel && entry.value && entry.value.length > 0) {
              try {
                value = JSON.parse(Buffer.from(entry.value).toString('utf8'));
              } catch {
                value = null;
              }
            }
            try {
              await onEvent({
                key: entry.key,
                rev: entry.revision,
                operation: entry.operation,
                value,
                delta: entry.delta,
                isUpdate: Boolean(entry.isUpdate),
              });
            } catch (err) {
              reportError(err);
            }
          }
        } catch (err) {
          if (!stopped) reportError(err);
        }
      })();
      return {
        async close() {
          if (stopped) return;
          stopped = true;
          watcher.stop();
          await loop;
        },
      };
    }

    if (this.nc && typeof this.nc.subscribe === 'function') {
      const base = `$KV.${this.bucket}.`;
      const sub = this.nc.subscribe(base + filter, {
        callback: (err, msg) => {
          if (err) {
            reportError(err);
            return;
          }
          const key = msg?.subject?.startsWith(base) ? msg.subject.slice(base.length) : '';
          let value = null;
          if (msg?.data && msg.data.length > 0) {
            try {
              value = JSON.parse(Buffer.from(msg.data).toString('utf8'));
            } catch {
              value = null;
            }
          }
          Promise.resolve(onEvent({ key, rev: null, operation: 'PUT', value, isUpdate: true })).catch(reportError);
        },
      });
      await this.nc.flush?.();
      return {
        close() {
          sub.unsubscribe();
        },
      };
    }

    throw new BusError('bad_config', 'NatsKvClient requires kv.watch() or nc.subscribe() to watch keys');
  }
}
