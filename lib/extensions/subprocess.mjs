import { spawn } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { BusError } from '../errors.mjs';
import { redactDeep, scrubText } from '../secrets.mjs';
import { dropUnsafeKeys, isPlainObject } from '../util.mjs';
import { BackboneExtension, checkExtensionCapabilities, scrubEvent } from './base.mjs';

export const SUBPROCESS_PROTOCOL_VERSION = 1;

const SHA256_RE = /^[a-f0-9]{64}$/;
const ENV_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;
const BASE_ALLOWLISTED_ENV = Object.freeze([
  'PATH',
  'HOME',
  'USER',
  'LOGNAME',
  'LANG',
  'LC_ALL',
  'TZ',
  'TMPDIR',
  'TMP',
  'TEMP',
  'TERM',
  'SYSTEMROOT',
  'COMSPEC',
]);
const INTERPRETERS = new Set([
  'node',
  'python',
  'python3',
  'deno',
  'bun',
  'ruby',
  'perl',
  'sh',
  'bash',
  'zsh',
]);
const MAX_STDERR_LINES = 64;
const MAX_STDERR_LINE_CHARS = 512;
const MAX_SEEN = 4096;

function defaultCapabilitiesForMode(mode) {
  if (mode === 'tap') {
    return { replicate: false, ingest: false, rooms: true, tap: true, ui_enhance: false };
  }
  if (mode === 'bridge') {
    return { replicate: true, ingest: true, rooms: true, tap: false, ui_enhance: false };
  }
  return { replicate: true, ingest: false, rooms: true, tap: false, ui_enhance: false };
}

function checkModeCompatibility(mode, caps, who) {
  if (mode === 'tap' && !caps.tap) {
    throw new BusError('bad_extension', `${who}: tap mode requires capabilities().tap === true`);
  }
  if (mode === 'replicate' && !caps.replicate) {
    throw new BusError('bad_extension', `${who}: replicate mode requires capabilities().replicate === true`);
  }
  if (mode === 'bridge' && (!caps.replicate || !caps.ingest)) {
    throw new BusError('bad_extension', `${who}: bridge mode requires replicate and ingest capabilities`);
  }
}

function resolvePinTarget(command, args, cwd, explicitTarget) {
  const baseDir = cwd || process.cwd();
  if (explicitTarget) {
    return path.isAbsolute(explicitTarget) ? explicitTarget : path.resolve(baseDir, explicitTarget);
  }
  const baseName = path.basename(command).toLowerCase().replace(/\.exe$/, '');
  if (INTERPRETERS.has(baseName)) {
    const scriptArg = args.find((a) => typeof a === 'string' && a.length > 0 && !a.startsWith('-'));
    if (!scriptArg) {
      throw new BusError(
        'digest_mismatch',
        `cannot verify sha256 pin for interpreter "${baseName}" without a script path or sha256_file`,
      );
    }
    return path.isAbsolute(scriptArg) ? scriptArg : path.resolve(baseDir, scriptArg);
  }
  return path.isAbsolute(command) ? command : path.resolve(baseDir, command);
}

function verifyFileDigest(filePath, expectedHex) {
  let bytes;
  try {
    const stat = fs.statSync(filePath);
    if (!stat.isFile()) {
      throw new BusError('digest_mismatch', `pinned extension target "${filePath}" is not a regular file`);
    }
    bytes = fs.readFileSync(filePath);
  } catch (err) {
    if (err instanceof BusError) throw err;
    throw new BusError('digest_mismatch', `could not read pinned extension target "${filePath}": ${scrubText(err.message)}`);
  }
  const actualHex = crypto.createHash('sha256').update(bytes).digest('hex');
  const a = Buffer.from(actualHex, 'hex');
  const b = Buffer.from(expectedHex, 'hex');
  if (a.length !== b.length || !crypto.timingSafeEqual(a, b)) {
    throw new BusError('digest_mismatch', `sha256 digest mismatch for extension target "${path.basename(filePath)}"`);
  }
  return actualHex;
}

function buildChildEnv(parentEnv, allowlistedNames) {
  const out = {};
  for (const key of BASE_ALLOWLISTED_ENV) {
    if (parentEnv && Object.hasOwn(parentEnv, key) && typeof parentEnv[key] === 'string') {
      out[key] = parentEnv[key];
    }
  }
  for (const key of allowlistedNames) {
    if (parentEnv && Object.hasOwn(parentEnv, key) && typeof parentEnv[key] === 'string') {
      out[key] = parentEnv[key];
    }
  }
  return out;
}

// Build a fresh allowlist, including scalar checks at the untyped event boundary.
// New envelope fields must never expand what a metrics tap can see.
function metricsEvent(event) {
  const result = { kind: typeof event.kind === 'string' ? event.kind : '' };
  if (typeof event.ts === 'string' && event.ts) result.ts = event.ts;
  if (Number.isSafeInteger(event.seq) && event.seq >= 0) result.seq = event.seq;
  const env = event.envelope;
  if (result.kind === 'post' && isPlainObject(env)) {
    result.envelope = {
      id: typeof env.id === 'string' ? env.id : '',
      reply_to: typeof env.reply_to === 'string' ? env.reply_to : null,
      needs: typeof env.needs === 'string' ? env.needs : '',
      marker: typeof env.marker === 'string' ? env.marker : '',
      ts: typeof env.ts === 'string' ? env.ts : '',
      is_room: typeof env.room === 'string' && env.room.length > 0,
    };
  }
  return result;
}

function projectEventForSubprocess(event, projection) {
  if (projection === 'metrics') return metricsEvent(event);
  const clean = scrubEvent(event);
  if (clean && typeof clean === 'object' && clean.kind === 'create' && clean.room) {
    return {
      ...clean,
      room: redactDeep(clean.room),
    };
  }
  return clean;
}

function eventDedupeKey(event) {
  if (event?.seq !== undefined && event?.seq !== null) return `seq:${event.seq}`;
  if (event?.kind === 'post' && event?.envelope?.id) return `post:${event.envelope.id}`;
  if (event?.kind === 'runtime' && typeof event.id === 'string' && event.id) return `evt:${event.id}`;
  return null;
}

/**
 * SubprocessExtension (Tier 3 Out-of-Process Extension Protocol v1).
 *
 * Runs a trusted local executable over newline-delimited JSON-RPC 2.0 (`stdin`/`stdout`),
 * providing optional SHA-256 binary/script digest pinning, minimal allowlisted child
 * environment isolation, bounded framing, secret-scrubbed event delivery (`event` /
 * `eventBatch`), bidirectional bridge ingress (`inbound` / `pollInbound` / `ackInbound` /
 * `nackInbound`), liveness checks (`health`), and graceful shutdown (`shutdown`).
 */
export class SubprocessExtension extends BackboneExtension {
  #projection;
  #env;
  #envVars;
  #capabilities;
  #supportsBatch = false;
  #supportsPollInbound = false;
  #child = null;
  #alive = false;
  #stopping = false;
  #exitDetail = null;
  #nextId = 1;
  #pending = new Map();
  #stdoutBuf = Buffer.alloc(0);
  #stderrPartial = '';
  #stderrLines = [];
  #inboundQueue = [];
  #seen = new Set();
  #ctx = {};

  constructor({
    name = 'subprocess',
    mode = 'replicate',
    projection,
    command,
    args = [],
    cwd = undefined,
    sha256 = null,
    sha256_file = null,
    sha256File = null,
    env_vars = null,
    envVars = null,
    env = process.env,
    config = null,
    extensionConfig = null,
    timeout_ms = 15_000,
    timeoutMs = null,
    shutdown_timeout_ms = 5_000,
    shutdownTimeoutMs = null,
    max_frame_bytes = 1_048_576,
    maxFrameBytes = null,
    max_inbound_queue = 1024,
    maxInboundQueue = null,
    capabilities = null,
    rooms = null,
    markers = null,
    enabled = true,
  } = {}) {
    super({ name, type: 'subprocess', mode, rooms, markers, enabled });

    if (projection !== undefined && (projection !== 'metrics' || mode !== 'tap')) {
      throw new BusError('bad_config', 'subprocess projection must be metrics and requires tap mode');
    }
    this.#projection = projection;
    if (typeof command !== 'string' || !command.trim()) {
      throw new BusError('bad_config', `subprocess extension "${name}" requires a non-empty command`);
    }
    if (!Array.isArray(args) || args.some((a) => typeof a !== 'string')) {
      throw new BusError('bad_config', `subprocess extension "${name}" args must be an array of strings`);
    }
    if (cwd !== undefined && cwd !== null && (typeof cwd !== 'string' || !cwd.trim())) {
      throw new BusError('bad_config', `subprocess extension "${name}" cwd must be a non-empty string`);
    }
    if (sha256 !== null && sha256 !== undefined) {
      if (typeof sha256 !== 'string' || !SHA256_RE.test(sha256)) {
        throw new BusError('bad_config', `subprocess extension "${name}" sha256 must be a 64-character lowercase hex digest`);
      }
    }

    const rawEnvVars = envVars ?? env_vars ?? [];
    if (!Array.isArray(rawEnvVars) || rawEnvVars.some((k) => typeof k !== 'string' || !ENV_NAME_RE.test(k))) {
      throw new BusError('bad_config', `subprocess extension "${name}" env_vars must be valid environment variable names`);
    }

    const effTimeout = timeoutMs ?? timeout_ms ?? 15_000;
    const effShutdownTimeout = shutdownTimeoutMs ?? shutdown_timeout_ms ?? 5_000;
    const effMaxFrame = maxFrameBytes ?? max_frame_bytes ?? 1_048_576;
    const effMaxInbound = maxInboundQueue ?? max_inbound_queue ?? 1024;

    if (!Number.isFinite(effTimeout) || effTimeout <= 0) {
      throw new BusError('bad_config', `subprocess extension "${name}" timeoutMs must be a positive number`);
    }
    if (!Number.isFinite(effShutdownTimeout) || effShutdownTimeout <= 0) {
      throw new BusError('bad_config', `subprocess extension "${name}" shutdownTimeoutMs must be a positive number`);
    }
    if (!Number.isInteger(effMaxFrame) || effMaxFrame < 1024) {
      throw new BusError('bad_config', `subprocess extension "${name}" maxFrameBytes must be an integer >= 1024`);
    }
    if (!Number.isInteger(effMaxInbound) || effMaxInbound <= 0) {
      throw new BusError('bad_config', `subprocess extension "${name}" maxInboundQueue must be a positive integer`);
    }

    const initialCaps = capabilities
      ? checkExtensionCapabilities({ ...capabilities }, name)
      : defaultCapabilitiesForMode(mode);
    checkModeCompatibility(mode, initialCaps, name);

    this.command = command;
    this.args = [...args];
    this.cwd = cwd ?? undefined;
    this.sha256 = sha256 ?? null;
    this.sha256File = sha256File ?? sha256_file ?? null;
    this.extensionConfig = isPlainObject(extensionConfig ?? config) ? { ...(extensionConfig ?? config) } : {};
    this.timeoutMs = effTimeout;
    this.shutdownTimeoutMs = effShutdownTimeout;
    this.maxFrameBytes = effMaxFrame;
    this.maxInboundQueue = effMaxInbound;
    this.#env = env;
    this.#envVars = [...new Set(rawEnvVars)];
    this.#capabilities = { ...initialCaps };
  }

  capabilities() {
    return { ...this.#capabilities };
  }

  get projection() {
    return this.#projection;
  }

  get supportsBatch() {
    return this.#supportsBatch;
  }

  get stderrLines() {
    return [...this.#stderrLines];
  }

  #remember(key) {
    if (!key) return;
    this.#seen.add(key);
    if (this.#seen.size > MAX_SEEN) {
      this.#seen.delete(this.#seen.values().next().value);
    }
  }

  #pushStderrLine(rawLine) {
    const clean = scrubText(rawLine).slice(0, MAX_STDERR_LINE_CHARS);
    if (!clean) return;
    this.#stderrLines.push(clean);
    if (this.#stderrLines.length > MAX_STDERR_LINES) {
      this.#stderrLines.splice(0, this.#stderrLines.length - MAX_STDERR_LINES);
    }
  }

  #rejectAllPending(err) {
    for (const entry of this.#pending.values()) {
      clearTimeout(entry.timer);
      entry.reject(err);
    }
    this.#pending.clear();
  }

  #writeFrame(payload) {
    if (!this.#alive || !this.#child?.stdin || this.#child.stdin.destroyed || !this.#child.stdin.writable) {
      throw new BusError('process_exited', `subprocess extension "${this.name}" is not running`);
    }
    const line = `${JSON.stringify(payload)}\n`;
    const byteLen = Buffer.byteLength(line, 'utf8');
    if (byteLen > this.maxFrameBytes) {
      throw new BusError(
        'frame_too_large',
        `outbound frame (${byteLen} bytes) exceeds maxFrameBytes (${this.maxFrameBytes})`,
      );
    }
    this.#child.stdin.write(line);
  }

  #notify(method, params) {
    if (!this.#alive) return;
    try {
      this.#writeFrame({ jsonrpc: '2.0', method, params });
    } catch {
      /* notifications are best-effort if the process is exiting */
    }
  }

  #request(method, params, timeoutMs = this.timeoutMs) {
    return new Promise((resolve, reject) => {
      if (!this.#alive || !this.#child) {
        reject(new BusError('process_exited', `subprocess extension "${this.name}" is not running`));
        return;
      }
      const id = this.#nextId++;
      const timer = setTimeout(() => {
        this.#pending.delete(id);
        reject(new BusError('timeout', `subprocess extension "${this.name}" timed out on "${method}" after ${timeoutMs}ms`));
      }, timeoutMs);
      timer.unref?.();

      this.#pending.set(id, { resolve, reject, timer, method });
      try {
        this.#writeFrame({ jsonrpc: '2.0', id, method, params });
      } catch (err) {
        clearTimeout(timer);
        this.#pending.delete(id);
        reject(err);
      }
    });
  }

  #handleNotification(msg) {
    if (msg.method === 'inbound' && !this.#projection) {
      const params = isPlainObject(msg.params) ? msg.params : {};
      const items = Array.isArray(params.items)
        ? params.items
        : (params.envelope ? [params] : []);
      for (const item of items) {
        if (!isPlainObject(item)) continue;
        if (typeof this.#ctx?.emitInbound === 'function') {
          Promise.resolve(this.#ctx.emitInbound(item)).catch(() => {
            /* host handles inbound errors through its own pipeline */
          });
        } else if (this.#inboundQueue.length < this.maxInboundQueue) {
          this.#inboundQueue.push(item);
        } else {
          const itemId = item.envelope?.id ?? item.id ?? '';
          this.#notify('nackInbound', { id: String(itemId), reason: 'inbound_queue_full' });
        }
      }
    }
  }

  #handleMessage(raw) {
    if (!isPlainObject(raw) || raw.jsonrpc !== '2.0') return;
    if (Object.hasOwn(raw, 'id') && raw.id !== null && raw.id !== undefined) {
      const entry = this.#pending.get(raw.id);
      if (!entry) return;
      this.#pending.delete(raw.id);
      clearTimeout(entry.timer);
      if (raw.error) {
        const errCode = typeof raw.error.data?.code === 'string'
          ? raw.error.data.code
          : (typeof raw.error.code === 'string' ? raw.error.code : 'extension_rpc_error');
        const errMsg = scrubText(raw.error.message ?? `RPC "${entry.method}" failed`);
        entry.reject(new BusError(errCode, errMsg));
        return;
      }
      entry.resolve(raw.result);
      return;
    }
    if (typeof raw.method === 'string') {
      this.#handleNotification(raw);
    }
  }

  #failFrameTooLarge() {
    const err = new BusError(
      'frame_too_large',
      `subprocess extension "${this.name}" exceeded maxFrameBytes (${this.maxFrameBytes})`,
    );
    this.#exitDetail = err.message;
    this.#alive = false;
    this.#rejectAllPending(err);
    try {
      this.#child?.kill('SIGTERM');
    } catch {
      /* ignore */
    }
  }

  #onStdoutChunk(chunk) {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    if (this.#stdoutBuf.length + buf.length > this.maxFrameBytes + 1 && !buf.includes(0x0a)) {
      this.#stdoutBuf = Buffer.alloc(0);
      this.#failFrameTooLarge();
      return;
    }
    let combined = this.#stdoutBuf.length ? Buffer.concat([this.#stdoutBuf, buf]) : buf;
    let offset = 0;
    for (;;) {
      const nl = combined.indexOf(0x0a, offset);
      if (nl === -1) break;
      let lineEnd = nl;
      if (lineEnd > offset && combined[lineEnd - 1] === 0x0d) lineEnd--;
      const lineLen = lineEnd - offset;
      if (lineLen > this.maxFrameBytes) {
        this.#stdoutBuf = Buffer.alloc(0);
        this.#failFrameTooLarge();
        return;
      }
      if (lineLen > 0) {
        const text = combined.subarray(offset, lineEnd).toString('utf8').trim();
        if (text) {
          try {
            const parsed = dropUnsafeKeys(JSON.parse(text));
            this.#handleMessage(parsed);
          } catch {
            /* ignore malformed non-JSON lines on stdout */
          }
        }
      }
      offset = nl + 1;
    }
    const remaining = combined.length - offset;
    if (remaining > this.maxFrameBytes) {
      this.#stdoutBuf = Buffer.alloc(0);
      this.#failFrameTooLarge();
      return;
    }
    this.#stdoutBuf = remaining > 0 ? Buffer.from(combined.subarray(offset)) : Buffer.alloc(0);
  }

  #onStderrChunk(chunk) {
    const text = this.#stderrPartial + (Buffer.isBuffer(chunk) ? chunk.toString('utf8') : String(chunk));
    const lines = text.split(/\r?\n/);
    this.#stderrPartial = lines.pop() ?? '';
    for (const line of lines) this.#pushStderrLine(line);
  }

  async start(ctx = {}) {
    if (this.started && this.#alive) return;

    if (this.sha256) {
      const target = resolvePinTarget(this.command, this.args, this.cwd, this.sha256File);
      verifyFileDigest(target, this.sha256);
    }

    this.#ctx = ctx ?? {};
    this.#stopping = false;
    this.#exitDetail = null;
    this.#stdoutBuf = Buffer.alloc(0);
    this.#stderrPartial = '';
    this.#stderrLines = [];
    this.#inboundQueue = [];

    const childEnv = buildChildEnv(this.#env, this.#envVars);
    const child = spawn(this.command, this.args, {
      cwd: this.cwd,
      env: childEnv,
      stdio: ['pipe', 'pipe', 'pipe'],
      windowsHide: true,
    });
    this.#child = child;
    this.#alive = true;

    child.stdin.on('error', () => {
      /* handled via exit/close lifecycle */
    });

    child.stdout.on('data', (chunk) => this.#onStdoutChunk(chunk));
    child.stderr.on('data', (chunk) => this.#onStderrChunk(chunk));

    child.on('error', (err) => {
      this.#alive = false;
      this.#exitDetail = scrubText(err?.message ?? 'failed to spawn subprocess');
      this.#rejectAllPending(new BusError('process_exited', `subprocess extension "${this.name}" failed: ${this.#exitDetail}`));
    });

    child.on('exit', (code, signal) => {
      if (this.#stderrPartial) {
        this.#pushStderrLine(this.#stderrPartial);
        this.#stderrPartial = '';
      }
      this.#alive = false;
      const reason = signal ? `signal ${signal}` : `code ${code ?? 'unknown'}`;
      this.#exitDetail = this.#exitDetail ?? `exited with ${reason}`;
      if (!this.#stopping) {
        this.#rejectAllPending(
          new BusError('process_exited', `subprocess extension "${this.name}" exited unexpectedly (${reason})`),
        );
      } else {
        this.#rejectAllPending(new BusError('process_exited', `subprocess extension "${this.name}" stopped`));
      }
    });

    try {
      const initResult = await this.#request('initialize', {
        protocol_version: SUBPROCESS_PROTOCOL_VERSION,
        extension: this.name,
        mode: this.mode,
        ...(this.#projection ? { projection: this.#projection } : {}),
        backbone: ctx.backbone ?? 'nats',
        config: this.extensionConfig,
      });

      if (!isPlainObject(initResult)) {
        throw new BusError('bad_extension', `subprocess extension "${this.name}" returned invalid initialize response`);
      }
      if (initResult.protocol_version !== undefined && initResult.protocol_version !== SUBPROCESS_PROTOCOL_VERSION) {
        throw new BusError(
          'unsupported_protocol',
          `subprocess extension "${this.name}" reported unsupported protocol_version ${initResult.protocol_version}`,
        );
      }
      const caps = checkExtensionCapabilities(initResult.capabilities, this.name);
      checkModeCompatibility(this.mode, caps, this.name);
      this.#capabilities = { ...caps };
      this.#supportsBatch = Boolean(initResult.batch || initResult.supports_batch);
      this.#supportsPollInbound = Boolean(initResult.poll_inbound || initResult.pollInbound);
      await super.start(ctx);
    } catch (err) {
      await this.stop().catch(() => {});
      throw err;
    }
  }

  async onEvent(event, _ctx = {}) {
    if (!event || typeof event !== 'object') {
      throw new BusError('bad_extension', 'subprocess event must be an object');
    }
    if (!this.started || !this.#alive) {
      throw new BusError('process_exited', `subprocess extension "${this.name}" is not running`);
    }
    if (event.kind === 'post' && event.envelope && this.shouldSkipLoop(event.envelope)) {
      return { skipped: true, reason: 'loop' };
    }
    const key = eventDedupeKey(event);
    if (key && this.#seen.has(key)) {
      return { skipped: true, duplicate: true };
    }

    const prepared = projectEventForSubprocess(event, this.#projection);
    const res = await this.#request('event', { event: prepared });
    this.#remember(key);
    return res ?? { delivered: true };
  }

  async onBatch(events, ctx = {}) {
    if (!Array.isArray(events)) {
      throw new BusError('bad_extension', 'onBatch events must be an array');
    }
    if (!this.started || !this.#alive) {
      throw new BusError('process_exited', `subprocess extension "${this.name}" is not running`);
    }

    const filtered = [];
    const keys = [];
    const pending = new Set();
    for (const event of events) {
      if (!event || typeof event !== 'object') continue;
      if (event.kind === 'post' && event.envelope && this.shouldSkipLoop(event.envelope)) continue;
      const key = eventDedupeKey(event);
      if (key && (this.#seen.has(key) || pending.has(key))) continue;
      if (key) pending.add(key);
      filtered.push(projectEventForSubprocess(event, this.#projection));
      keys.push(key);
    }

    if (filtered.length === 0) return { delivered: 0 };

    if (this.#supportsBatch) {
      const res = await this.#request('eventBatch', { events: filtered });
      for (const key of keys) this.#remember(key);
      return res ?? { delivered: filtered.length };
    }

    let delivered = 0;
    for (let i = 0; i < filtered.length; i++) {
      await this.#request('event', { event: filtered[i] });
      this.#remember(keys[i]);
      delivered++;
    }
    return { delivered };
  }

  async pollInbound(_ctx = {}) {
    if (this.#projection) return [];
    const items = this.#inboundQueue.splice(0, this.#inboundQueue.length);
    if (this.#alive && this.#supportsPollInbound) {
      const res = await this.#request('pollInbound', { extension: this.name });
      const polled = Array.isArray(res) ? res : (Array.isArray(res?.items) ? res.items : []);
      for (const item of polled) {
        if (isPlainObject(item)) items.push(item);
      }
    }
    return items;
  }

  async ackInbound(ids) {
    const list = (Array.isArray(ids) ? ids : [ids])
      .map((x) => (typeof x === 'string' ? x : (x?.envelope?.id ?? x?.id ?? null)))
      .filter((x) => typeof x === 'string' && x.length > 0);
    if (list.length === 0) return;
    this.#notify('ackInbound', { ids: list });
  }

  async nackInbound(id, reason = 'rejected') {
    const resolved = typeof id === 'string' ? id : (id?.envelope?.id ?? id?.id ?? '');
    if (!resolved) return;
    this.#notify('nackInbound', { id: resolved, reason: scrubText(String(reason)) });
  }

  async health() {
    const base = await super.health();
    if (!this.started || !this.#alive) {
      return {
        ...base,
        ok: false,
        code: 'process_exited',
        detail: this.#exitDetail ?? 'subprocess is not running',
      };
    }
    try {
      const res = await this.#request('health', {}, Math.min(this.timeoutMs, 5_000));
      const extra = isPlainObject(res) ? redactDeep(res) : {};
      return {
        ...base,
        ...extra,
        ok: extra.ok !== false,
      };
    } catch (err) {
      return {
        ...base,
        ok: false,
        code: err?.code ?? 'health_failed',
        detail: scrubText(err?.message ?? 'subprocess health check failed'),
      };
    }
  }

  async stop() {
    this.#stopping = true;
    const child = this.#child;
    this.started = false;

    if (!child) return;

    const waitExit = (ms) => new Promise((resolve) => {
      if (child.exitCode !== null || child.signalCode !== null) {
        resolve(true);
        return;
      }
      const onExit = () => {
        clearTimeout(timer);
        resolve(true);
      };
      const timer = setTimeout(() => {
        child.off('exit', onExit);
        resolve(false);
      }, ms);
      timer.unref?.();
      child.once('exit', onExit);
    });

    if (this.#alive) {
      try {
        await this.#request('shutdown', {}, Math.min(this.shutdownTimeoutMs, 1500));
      } catch {
        /* child may exit immediately or not respond to shutdown */
      }
      try {
        child.stdin?.end();
      } catch {
        /* ignore */
      }
      const exitedGracefully = await waitExit(Math.min(this.shutdownTimeoutMs, 1000));
      if (!exitedGracefully && child.exitCode === null && child.signalCode === null) {
        try {
          child.kill('SIGTERM');
        } catch {
          /* ignore */
        }
        const exitedTerm = await waitExit(Math.min(this.shutdownTimeoutMs, 2000));
        if (!exitedTerm && child.exitCode === null && child.signalCode === null) {
          try {
            child.kill('SIGKILL');
          } catch {
            /* ignore */
          }
          await waitExit(1000);
        }
      }
    }

    this.#alive = false;
    this.#child = null;
    this.#rejectAllPending(new BusError('process_exited', `subprocess extension "${this.name}" stopped`));
  }
}
