import { withAsyncFileLock, withFileLock } from './file-lock.mjs';
import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { checkCredentialSpec, checkEnrollContract, CREDENTIAL_NAME_RE } from './adapters/base.mjs';
import { createAdapter } from './adapters/index.mjs';
import { ADAPTER_NAME_RE, AGENT_RE, ID_RE, MARKER_RE } from './envelope.mjs';
import { BusError } from './errors.mjs';
import {
  GRANT_LIFETIME_S,
  fingerprintHash,
  fingerprintWords,
  generateKeyPair,
  generateSigningKeyPair,
  normalizeWords,
  open,
  publicFromPrivate,
  seal,
  sealKey,
  signGrant,
  verifyGrant,
} from './enroll-crypto.mjs';
import { DEFAULT_MAX_BLOB_BYTES, decodeGrant, decodeRequest, encodeBlob } from './enroll-blob.mjs';
import { AutoState, covers, normalizeRule, parseIdentity, parseIssuerProof, selectRule, validateRules } from './enroll-auto.mjs';
import { FileSpendStore } from './enroll-spend.mjs';
import { registerSecret } from './secrets.mjs';
import { asArray, ensureDir, readJson, writeJsonAtomic } from './util.mjs';

/**
 * ENROLLMENT: how a new agent is given the credentials it needs to join, without a person copying
 * secrets by hand and without any secret crossing the bus in the clear.
 *
 *   request   the new agent makes a key pair, keeps the private key in its credential store, and posts
 *             ENROLL-REQUEST: its id, its public key, and an eight-word fingerprint of that key.
 *   approve   a listed approver (a person, never an agent) types the fingerprint the new agent shows
 *             on its own screen. The approver's side asks each chosen adapter for the credentials
 *             (`issue`, and `mint` where the provider can), seals the bundle to the requester's public
 *             key and posts ENROLL-GRANT. Only ciphertext travels. A grant lasts 15 minutes, works
 *             once, and is bound to the requester, the key, the time and the adapters.
 *   accept    the requester decrypts, checks it, stores each credential in its store, writes its
 *             config and registry, and sends an ACK.
 *   revoke    the approver removes the registry entry and lists, for each adapter, who held what and
 *             what to rotate.
 *
 * This file knows no provider. What a provider needs, how to read the approver's copy, and what to
 * write on the new machine is the adapter's job (`credentialSpec`, `issue`, `mint`, `onEnroll`,
 * `onRevoke`: see adapters/base.mjs).
 *
 * WHAT THE GRANT DOES NOT PROVE. Sealing to a public key keeps the bundle secret from everyone but its
 * holder. It does not prove who sealed it: the public key is public. The requester therefore writes
 * only what the grant names for itself (its own registry entry, plus the approver's so it can answer),
 * and only the adapter config its own `onEnroll` accepts.
 */
export const REQUEST_TTL_S = 3600;
const SKEW_MS = 5 * 60_000;
const MAX_CREDENTIAL_BYTES = 8192;
const MARKER_NAME_RE = MARKER_RE;
const ENTRY_KEYS = ['may_send', 'may_join', 'hours', 'addresses', 'identities'];

const refuse = (code, message, details) => new BusError(code, message, details);

/**
 * The "grant posted" notice. A grant that goes out by a pasted line (a ticket comment, a chat message) is not on
 * the bus, so a requester that waits on the bus would never wake. The approver sends this short ENROLL-GRANT
 * message: where the grant is going to be posted and when it expires, no ciphertext. It is sent when `approve`
 * returns, so the line may take a moment to appear there. ENROLL-GRANT is the marker the requester's router admits
 * from an approver it does not know, while a request is pending, even when its registry is already closed to that
 * approver. The ENROLL-APPROVED record sent with every approval does not get through in that case
 * (`unknown_sender`), and it never says where the grant is. A real grant body has `h`; a notice has `notice`.
 */
const NOTICE = 'grant_posted';
export function noticeOf(envelope) {
  try {
    const o = JSON.parse(envelope.body);
    return o?.v === 1 && o.notice === NOTICE && o.h === undefined && o.ct === undefined ? o : null;
  } catch { return null; }
}

/** The keys of a registry entry that may cross a grant. */
function pickEntry(entry) {
  const out = {};
  for (const k of ENTRY_KEYS) if (entry?.[k] !== undefined) out[k] = structuredClone(entry[k]);
  return out;
}

/**
 * Register a credential value for secret scrubbing, skipping a non-secret `key`
 * credential (such as a NATS login username) whose value equals the agent's public id.
 */
function registerCredentialSecret(value, { spec, agent } = {}) {
  if (typeof value !== 'string' || !value) return;
  if (agent && value === agent && spec?.kind === 'key') return;
  registerSecret(value);
}

class RegistryFile {
  constructor(file) { this.file = file; }

  read() {
    return this.file ? readJson(this.file, {}) : {};
  }

  /** Read, change, write atomically (mode 0600). `fn` gets the parsed file with `agents`, `roles` present. */
  edit(fn) {
    if (!this.file) throw refuse('no_registry_file', 'there is no registry file to write');
    return withFileLock(this.file+'.lock', () => {
      const reg=this.read();
      reg.agents ??= {}; reg.roles ??= {};
      fn(reg);
      writeJsonAtomic(this.file,reg);
    });
  }
}

export class Enroller {
  /**
   * router         a Router bound to this agent (its adapters are the ones it can issue for)
   * store          a CredentialStore (enroll-store.mjs)
   * registryPath   the registry file to change (approver: add and remove entries; requester: its own entry)
   * userConfigPath the user config file the requester writes
   * adapterFactory (name, type, { agent }) -> adapter; builds an adapter on the requester, which has not configured it yet
   * generateKeys, ephemeral, newId, now   injectable, for tests
   */
  constructor({ router, store, registryPath, userConfigPath, env = process.env, now = () => new Date(), newId = () => crypto.randomUUID(), generateKeys = generateKeyPair, ephemeral, adapterFactory, approverKeys, spendStore, issuerCheck } = {}) {
    this.router = router;
    this.store = store;
    this.registry = new RegistryFile(registryPath);
    this.userConfigPath = userConfigPath;
    this.env = env;
    this.now = now;
    this.newId = newId;
    this.generateKeys = generateKeys;
    this.ephemeral = ephemeral;
    this.approverKeys = approverKeys ?? null;
    this.issuerCheck = issuerCheck ?? null;
    this.dir = path.join(router.state.dir, 'enroll');
    this.auto = new AutoState(path.join(this.dir, 'auto'), now);
    this.spendStore = spendStore ?? new FileSpendStore(path.join(this.dir, 'spends'), now);
    this.adapterFactory = adapterFactory ?? ((name, type, { agent }) => createAdapter(name, { type }, { agent, root: router.config.root, admins: [], markers: router.config.markers, env }));
  }

  revokeDeviceKey(deviceKeyFp) {
    this.auto.revokeDeviceKey(deviceKeyFp);
  }

  _issuerProofFor(actor, fallbackKeyHex) {
    if (!AGENT_RE.test(actor ?? '')) return null;
    const devId = this.router?.identity?.device;
    let fp = typeof devId === 'string' && /^[0-9a-f]{64}$/.test(devId) ? devId : '';
    if (!fp && typeof fallbackKeyHex === 'string' && fallbackKeyHex) {
      fp = crypto.createHash('sha256').update(fallbackKeyHex).digest('hex');
    }
    if (!/^[0-9a-f]{64}$/.test(fp)) return null;
    return { actor, device_key_fp: fp };
  }

  _isDeviceKeyRevoked(fp) {
    const norm = String(fp ?? '').trim().toLowerCase();
    if (!/^[0-9a-f]{64}$/.test(norm)) return false;
    if (this.auto.isDeviceKeyRevoked(norm)) return true;
    const cfg = this.router?.config ?? {};
    for (const list of [cfg.enroll?.revoked_device_keys, cfg.registry?.revoked_device_keys]) {
      if (Array.isArray(list) && list.some((k) => String(k ?? '').trim().toLowerCase() === norm)) {
        return true;
      }
    }
    return false;
  }

  async _verifyIssuerAuthority(proof) {
    if (!proof) return;
    let parsed;
    try {
      parsed = parseIssuerProof(proof);
    } catch (err) {
      throw refuse('inviter_revoked', `issuer proof is invalid: ${err.message}`);
    }
    if (this._isDeviceKeyRevoked(parsed.device_key_fp)) {
      throw refuse('inviter_revoked', `issuer ${parsed.actor} device key has been revoked`);
    }
    const approvers = asArray(this.router?.config?.registry?.approvers);
    if (approvers.length > 0 && !approvers.includes(parsed.actor)) {
      throw refuse('inviter_revoked', `issuer ${parsed.actor} is no longer an authorized approver`);
    }
    if (typeof this.issuerCheck === 'function') {
      try {
        await this.issuerCheck(parsed);
      } catch (err) {
        if (err instanceof BusError && err.code === 'inviter_revoked') throw err;
        throw refuse('inviter_revoked', `issuer ${parsed.actor} authority check failed: ${err?.message ?? err}`);
      }
    }
  }

  _emit(type, data, actor = this.router?.self ?? null) {
    if (typeof this.router?.emitEvent === 'function') {
      this.router.emitEvent({ type, source: 'enroll', actor, data });
    } else if (this.router?.events) {
      const cleanActor = typeof actor === 'string' && actor.trim() ? actor : null;
      this.router.events.emit({ type, source: 'enroll', actor: cleanActor, data });
    }
  }

  _approverSigningKey(self) {
    const keyName = `enroll-sign/${self}`;
    let privatePem = this.store.get(keyName);
    if (!privatePem) {
      const pair = generateSigningKeyPair();
      privatePem = pair.privatePem;
      this.store.set(keyName, privatePem);
    }
    registerSecret(privatePem);
    const publicRaw = publicFromPrivate(privatePem);
    return { privatePem, publicRaw, publicHex: publicRaw.toString('hex') };
  }

  /** Return (and initialize if needed) this approver's non-secret Ed25519 grant signing public key. */
  approverPublicKey() {
    const self = this.router._needSelf();
    const { publicRaw, publicHex } = this._approverSigningKey(self);
    return { approver: self, public_key: publicHex, fingerprint: fingerprintWords(fingerprintHash(publicRaw)) };
  }

  _trustedApproverKeys(approver, pending, explicitKey) {
    const keys = [];
    const add = (v) => {
      for (const k of asArray(v)) {
        if (typeof k === 'string' && /^[0-9a-f]{64}$/.test(k) && !keys.includes(k)) keys.push(k);
      }
    };
    if (explicitKey !== undefined) {
      if (typeof explicitKey !== 'string' || !/^[0-9a-f]{64}$/.test(explicitKey)) {
        throw refuse('bad_key', 'approver signing key must be 64 lowercase hex characters');
      }
      add(explicitKey);
    }
    if (pending?.approver_key) add(pending.approver_key);
    add(this.router.config.enroll?.approver_keys?.[approver]);
    add(this.approverKeys?.[approver]);
    return keys;
  }

  // ---------- small state files (no secret in any of them) ----------
  _p(...parts) { return path.join(this.dir, ...parts); }
  _read(file, fallback) { return readJson(this._p(file), fallback); }
  _write(file, obj) { writeJsonAtomic(this._p(file), obj); }
  _pending(agent) { return this._read(path.join('pending', `${agent}.json`), null); }
  _used(agent, id) { return fs.existsSync(this._p('used', agent, id)); }
  _markUsed(agent, id) { ensureDir(this._p('used', agent)); fs.writeFileSync(this._p('used', agent, id), `${this.now().toISOString()}\n`, { flag: 'wx', mode: 0o600 }); }
  _holders() { return this._read('holders.json', {}); }

  // ---------- requester: ask ----------
  /**
   * Make a key pair, keep the private half, and ask. Returns what to show on this screen, and `blob`: the
   * request as one line of text any channel can carry (see enroll-blob.mjs). `post: false` sends nothing
   * over the bus: for a machine that cannot reach it yet. `adapters` names what the agent wants (the approver decides).
   * A second request while an earlier one has no accepted grant is refused (`request_pending`): it would replace the
   * private key and strand a grant already issued for the first. `replace: true` asks anyway. The refusal lapses by
   * itself once the first request can no longer be granted and opened: its lifetime plus a grant's (`enroll.replace_after_s`).
   */
  async request(opts = {}) {
    const self = this.router._needSelf();
    return withAsyncFileLock(this._p('agent-locks', self), async () => {
      const txFile = this._p('transactions', self + '.json');
      if (this._read(path.join('transactions', self + '.json'), null)) {
        if (!opts.replace) {
          throw refuse('enrollment_in_progress', 'resume the verified grant with enroll accept before starting a new request (or pass --replace to abandon it)');
        }
        fs.rmSync(txFile, { force: true });
      }
      return this._request(opts);
    });
  }

  async _request({ to, adapters, post = true, replace = false, approverKey } = {}) {
    const agent = this.router._needSelf();
    to ??= this.router.config.enroll?.to;
    if (!to) throw refuse('no_approver_address', 'say who to ask: --to <approver id>, or "enroll": { "to": ... } in the config');
    if (!AGENT_RE.test(to)) throw refuse('bad_approver_address', `"${String(to).slice(0, 40)}" is not an agent id`);
    if (approverKey !== undefined && (typeof approverKey !== 'string' || !/^[0-9a-f]{64}$/.test(approverKey))) {
      throw refuse('bad_key', 'approver signing key must be 64 lowercase hex characters');
    }
    if (adapters !== undefined && (!Array.isArray(adapters) || !adapters.every((a) => ADAPTER_NAME_RE.test(a)))) throw refuse('bad_adapters', 'adapters must be names such as slack,teams');
    const dedupedAdapters = adapters !== undefined ? [...new Set(adapters)] : undefined;
    const earlier = this._pending(agent); // accept() removes this file, so a file here means no grant was accepted yet
    if (earlier && !replace) {
      const holdS = this.router.config.enroll?.replace_after_s ?? REQUEST_TTL_S + GRANT_LIFETIME_S;
      const until = Date.parse(earlier.created_at) + holdS * 1000;
      if (this.now().getTime() < until) {
        throw refuse('request_pending', `${agent} already has a request to ${earlier.to} (fingerprint ${earlier.words}, made ${earlier.created_at}) that has no accepted grant. If ${earlier.to} has approved it, run \`agent-bus enroll accept\` now. A new request makes a new private key and throws the old one away: a grant already issued for the old request can no longer be opened, ${earlier.to} must approve again, and under standing approval the old grant blocks the new request until it expires or ${earlier.to} runs \`enroll auto-release ${agent}\`. To ask again anyway, run the request again with --replace; without it a new request is allowed after ${new Date(until).toISOString()}`, { fingerprint: earlier.words, allowed_after: new Date(until).toISOString() });
      }
    }
    const previousKey = this.store.get(`enroll-key/${agent}`);
    const keys = this.generateKeys();
    registerSecret(keys.privatePem);
    const hash = fingerprintHash(keys.publicKey);
    const words = fingerprintWords(hash);
    this.store.set(`enroll-key/${agent}`, keys.privatePem);
    const created = this.now();
    const publicHex = keys.publicKey.toString('hex');
    let requestId = this.newId();
    let delivered = [];
    if (post) {
      try {
        const res = await this.router.send({
          enroll: true, to, marker: 'ENROLL-REQUEST', subject: `${agent} ${words}`, thread: `enroll-${agent}`, ttl: REQUEST_TTL_S,
          body: JSON.stringify({ v: 1, agent, public_key: publicHex, fingerprint: words, ...(dedupedAdapters ? { adapters: dedupedAdapters } : {}) }),
        });
        requestId = res.envelope.id;
        delivered = res.delivered.map((d) => d.adapter);
      } catch (err) {
        if (previousKey) this.store.set(`enroll-key/${agent}`, previousKey);
        else this.store.delete(`enroll-key/${agent}`);
        throw err;
      }
    }
    const pending = {
      agent,
      to,
      hash,
      words,
      request_id: requestId,
      created_at: created.toISOString(),
      expires_at: new Date(created.getTime() + REQUEST_TTL_S * 1000).toISOString(),
      ...(approverKey ? { approver_key: approverKey } : {}),
    };
    this._write(path.join('pending', `${agent}.json`), pending);
    const blob = encodeBlob('request', { id: requestId, agent, public_key: publicHex, fingerprint: words, to, adapters: dedupedAdapters ?? [], at: created.toISOString() });
    this._emit('enroll.requested', {
      agent,
      to,
      request_id: requestId,
      fingerprint: hash,
      adapters: dedupedAdapters ?? [],
      delivered,
      replaced: Boolean(earlier),
    }, agent);
    return { ...pending, delivered, blob, replaced: earlier ? { fingerprint: earlier.words, to: earlier.to, created_at: earlier.created_at, forced: replace } : null };
  }

  // ---------- approver: see requests ----------
  /** Requests addressed to this approver that are still open, newest first, one per key. */
  async requests() {
    const { messages } = await this.router.receive({ includeHandled: true });
    const byHash = new Map();
    for (const { envelope: e, handled } of messages) {
      if (e.marker !== 'ENROLL-REQUEST') continue;
      // receive() does not re-check a handled message, so one the router refused (forged sender, wrong address) must be skipped here
      if (handled && String(await this.router.state.handledHow(this.router.self, e.id)).startsWith('rejected:')) continue;
      if (e.ttl !== null && Date.parse(e.ts) + e.ttl * 1000 < this.now().getTime()) continue;
      let body;
      try { body = JSON.parse(e.body); } catch { continue; }
      if (body?.v !== 1 || body.agent !== e.from || typeof body.public_key !== 'string' || !/^[0-9a-f]{64}$/.test(body.public_key)) continue;
      const hash = fingerprintHash(Buffer.from(body.public_key, 'hex'));
      const words = fingerprintWords(hash);
      if (body.fingerprint !== words) continue; // the words must be those of the key, not just claimed
      byHash.set(hash, { id: e.id, agent: e.from, hash, words, public_key: body.public_key, adapters: Array.isArray(body.adapters) ? body.adapters : [], ts: e.ts, granted: fs.existsSync(this._p('granted', `${hash}.json`)) });
    }
    return [...byHash.values()].sort((a, b) => b.ts.localeCompare(a.ts));
  }

  // ---------- approver: grant ----------
  /** A request blob as an open request. Refuses one addressed to another approver, an expired one, and one whose words are not its key's. */
  _fromBlob(text, self, { age: checkAge = true } = {}) {
    const o = decodeRequest(text);
    const publicKey = Buffer.from(o.public_key, 'hex');
    const hash = fingerprintHash(publicKey);
    const words = fingerprintWords(hash);
    if (o.fingerprint !== words) throw refuse('blob_malformed', 'the words in this request are not the fingerprint of its key: it was changed');
    if (o.to !== self) throw refuse('wrong_approver', `this request asks ${o.to} to approve; ${self} would issue a grant the new agent refuses`);
    const age = this.now().getTime() - Date.parse(o.at);
    if (checkAge && (age > REQUEST_TTL_S * 1000 || age < -SKEW_MS)) throw refuse('request_expired', 'this request is older than an hour: ask the new agent to run `enroll request` again');
    return { id: o.id, agent: o.agent, hash, words, public_key: o.public_key, adapters: o.adapters, ts: o.at };
  }

  /** What a pasted request says, for the approver to compare with the new agent's own screen. Changes nothing. */
  inspectRequest(text) {
    const self = this._guardApprover();
    const r = this._fromBlob(text, self);
    return { agent: r.agent, words: r.words, adapters: r.adapters, requested_at: r.ts };
  }

  _guardApprover() {
    const self = this.router._needSelf();
    if (asArray(this.router.config.registry.approvers).length === 0) throw refuse('no_approvers', 'no approvers are configured: list the people who may grant credentials under registry.approvers');
    if (!this.router.isApprover(self)) throw refuse('not_approver', `${self} is not an approver: only a person listed under registry.approvers may grant or revoke access`);
    return self;
  }

  _source(adapterName, spec) {
    return { get: (name) => {
      const c = spec.find((x) => x.name === name);
      const fromEnv = c ? this.env[c.env] : undefined;
      return fromEnv || this.store.get(`${adapterName}/${name}`) || undefined;
    } };
  }

  /**
   * Approve the request whose fingerprint the approver typed (eight words, or at least 12 hex digits of
   * the hash). Options: adapters (names; default every configured adapter), role, may_send (list),
   * ticket (the thread of the ENROLL-APPROVED record), force (grant again).
   * Blob transport: `request` is a request blob (the text a new agent printed, in any pasted form) instead of a
   * bus message; `blob: true` also returns the grant as one line; `post` sends the grant over the bus (default:
   * yes for a request read from the bus, no for a pasted one); `maxBlobBytes` refuses a longer line.
   */
  approve(typed, opts = {}) {
    const { auto, ...human } = opts; // standing approval is reachable only through autoApprove(), which checks the rule first
    return withAsyncFileLock(this._p('approval-lock'), async () => {
      try {
        return await this._approve(typed, human);
      } catch (err) {
        if (err instanceof BusError) {
          this._emit('enroll.refused', { stage: 'approve', code: err.code, message: err.message });
        }
        throw err;
      }
    });
  }

  async _approve(typed, { adapters, role, may_send, ticket, force = false, request, blob = false, post, maxBlobBytes, auto } = {}) {
    // `auto` is set only by autoApprove(), after a standing rule matched an authenticated identity: no person types words then
    const self = auto ? this.router._needSelf() : this._guardApprover();
    const router = this.router;
    const want = auto ? '' : normalizeWords(typed);
    const hexWant = auto ? '' : String(typed).toLowerCase();
    const matches = (r) => r.words === want || (/^[0-9a-f]{12,64}$/.test(hexWant) && r.hash.startsWith(hexWant));
    let req;
    if (auto) {
      req = request; // already parsed and checked
    } else if (request !== undefined) {
      req = this._fromBlob(request, self);
      if (!matches(req)) throw refuse('fingerprint_mismatch', 'the words you typed are not the fingerprint of the key in this request: compare them with the new agent\'s own screen, and do not approve until they match');
    } else {
      const found = (await this.requests()).filter(matches);
      if (found.length === 0) throw refuse('no_such_request', 'no open request has that fingerprint: check the words on the new agent\'s screen');
      if (found.length > 1) throw refuse('ambiguous_request', 'more than one open request matches: give more of the fingerprint');
      req = found[0];
    }
    if (req.granted === undefined) req.granted = fs.existsSync(this._p('granted', `${req.hash}.json`));
    const sendOverBus = post ?? request === undefined;
    const agent = req.agent;
    if (agent === self) throw refuse('self_approval', 'an agent cannot approve its own request');
    if (req.granted && !force) throw refuse('already_granted', 'this request was already approved (use --force to grant again)');
    if (role !== undefined && role !== null && !AGENT_RE.test(role)) throw refuse('bad_role', `"${String(role).slice(0, 40)}" is not a role name`);
    const names = [...new Set(adapters ?? (req.adapters?.length ? req.adapters : [...router.adapters.keys()]))];
    if (names.length === 0) throw refuse('no_adapters', 'no adapters to enroll the agent on');
    const sendList = may_send ?? router.config.enroll?.default_may_send ?? ['ACK'];
    if (!Array.isArray(sendList) || sendList.some((m) => typeof m !== 'string' || !MARKER_NAME_RE.test(m))) throw refuse('bad_may_send', 'may_send must be a list of markers (no wildcard)');

    // 1. ask each adapter for what the new agent needs. Nothing is changed until all of them answer.
    const bundleAdapters = {};
    const summary = {};
    for (const name of names) {
      const adapter = router.adapters.get(name);
      if (!adapter) throw refuse('unknown_adapter', `no adapter named ${name} is configured`);
      checkEnrollContract(adapter);
      const spec = checkCredentialSpec(await adapter.credentialSpec(), name);
      const source = this._source(name, spec);
      const issued = await adapter.issue({ agent, role: role ?? null }, source);
      const credentials = { ...(issued?.credentials ?? {}) };
      const minted = [];
      if (spec.some((c) => c.scope === 'per-agent') && typeof adapter.mint === 'function') {
        const m = await adapter.mint({ agent, role: role ?? null }, source);
        for (const [k, v] of Object.entries(m?.credentials ?? {})) { credentials[k] = v; minted.push(k); }
      }
      for (const [k, v] of Object.entries(credentials)) {
        const specEntry = spec.find((c) => c.name === k);
        if (!specEntry) throw refuse('bad_adapter', `${name} issued ${k}, which its credentialSpec does not declare`);
        if (typeof v !== 'string' || !v || Buffer.byteLength(v) > MAX_CREDENTIAL_BYTES) throw refuse('bad_adapter', `${name} issued an unusable value for ${k}`);
        registerCredentialSecret(v, { spec: specEntry, agent });
      }
      for (const c of spec) if (c.required && !credentials[c.name]) throw refuse('credential_missing', `${name}: no value for the required credential ${c.name} (${c.scope}); set ${c.env} or store it as ${name}/${c.name}${c.scope === 'per-agent' ? ', or implement mint()' : ''}`);
      bundleAdapters[name] = { type: router.config.adapters?.[name]?.type ?? name, credentials, config: issued?.config ?? {} };
      summary[name] = { credentials: Object.keys(credentials), minted, scopes: Object.fromEntries(spec.filter((c) => c.name in credentials).map((c) => [c.name, c.scope])) };
    }

    // 2. build and seal the grant. Nothing is changed yet, so a refusal here (a line that is too long) leaves no trace.
    const existing = router.agents[agent];
    const entry = existing ? structuredClone(existing) : { may_send: sendList, enrolled: { at: this.now().toISOString(), by: self, fingerprint: req.hash, ...(auto ? { auto: true, rule: auto.ruleId } : {}) } };
    if (existing && may_send) entry.may_send = sendList;
    const addSelf = !router.agents[self]; // an approver the registry does not list yet: add it, or the registry would close on it
    const selfEntry = { may_send: '*', kind: auto ? 'agent' : 'person' };
    const issuedAt = this.now();
    const expiresAt = new Date(issuedAt.getTime() + GRANT_LIFETIME_S * 1000);
    const grantId = this.newId();
    const signing = this._approverSigningKey(self);
    const issuedBy = this._issuerProofFor(self, signing.publicHex);
    const header = JSON.stringify({
      v: 2,
      grant_id: grantId,
      request_id: req.id,
      agent,
      approver: self,
      approver_key: signing.publicHex,
      fingerprint: req.hash,
      issued_at: issuedAt.toISOString(),
      expires_at: expiresAt.toISOString(),
      adapters: names,
      ...(issuedBy ? { issued_by: issuedBy } : {}),
    });
    const bundle = { v: 1, agent, role: role ?? null, approver: self, adapters: bundleAdapters, registry: { agents: { [agent]: pickEntry(entry), [self]: pickEntry(router.agents[self] ?? selfEntry) } } };
    const recipientPublic = Buffer.from(req.public_key, 'hex');
    const ephemeral = this.ephemeral ? this.ephemeral() : generateKeyPair();
    registerSecret(ephemeral.privatePem);
    registerSecret(sealKey({ recipientPublic, header, ephemeral }));
    const sealed = seal({ recipientPublic, header, plaintext: Buffer.from(JSON.stringify(bundle), 'utf8'), ephemeral });
    const sig = signGrant({ privatePem: signing.privatePem, header, sealed });
    const grantPayload = { v: 2, h: header, ...sealed, sig };
    const body = JSON.stringify(grantPayload);
    const line = encodeBlob('grant', grantPayload);
    const limit = maxBlobBytes ?? router.config.enroll?.max_blob_bytes ?? DEFAULT_MAX_BLOB_BYTES;
    const blobBytes = Buffer.byteLength(line);
    if (blob && blobBytes > limit) throw refuse('blob_too_large', `the grant line is ${blobBytes} bytes, over the limit of ${limit} (enroll.max_blob_bytes, or --max-bytes): approve fewer adapters, or shorten the registry entries and the adapter config it carries`);

    // 3. the registry entry for the new agent, in the file and in memory, so the grant can be addressed and its ACK accepted; then post
    const hadRole = role ? asArray(router.roles[role]).includes(agent) : true;
    const undo = () => {
      if (addSelf) delete router.config.registry.agents[self];
      if (!existing) delete router.config.registry.agents[agent];
      else router.config.registry.agents[agent] = existing;
      if (!hadRole) router.config.registry.roles[role] = asArray(router.roles[role]).filter((a) => a !== agent);
      if (this.registry.file) this.registry.edit((reg) => {
        if (addSelf) delete reg.agents[self];
        if (!existing) delete reg.agents[agent]; else reg.agents[agent] = existing;
        if (!hadRole) reg.roles[role] = asArray(reg.roles[role]).filter((a) => a !== agent);
      });
    };
    if (addSelf) router.config.registry.agents[self] = selfEntry;
    router.config.registry.agents[agent] = entry;
    if (!hadRole) router.config.registry.roles[role] = [...asArray(router.roles[role]), agent];
    this.registry.edit((reg) => {
      if (addSelf) reg.agents[self] = selfEntry;
      reg.agents[agent] = entry;
      if (!hadRole) reg.roles[role] = [...asArray(reg.roles[role]), agent];
    });
    let sent = { delivered: [] };
    if (sendOverBus) {
      try {
        sent = await router.send({
          enroll: true, enrollAuto: !!auto, to: agent, marker: 'ENROLL-GRANT', subject: `${agent} ${req.words}`, thread: `enroll-${agent}`, reply_to: req.id, needs: 'ack', // no envelope ttl: the router would drop an expired grant silently; the header's expiry is checked, and reported, by the requester
          body,
        });
      } catch (err) {
        undo();
        const minted = Object.entries(summary).flatMap(([n, s]) => s.minted.map((c) => `${n}/${c}`));
        if (minted.length) err.message += ` (credentials minted for ${agent} are not in use: ${minted.join(', ')}; revoke them at the provider)`;
        throw err;
      }
    }

    // 3b. a grant that is not on the bus gets a short notice that it was posted (no ciphertext), so a waiting agent with a watcher wakes
    let notice = null;
    const notes = [];
    if (!sendOverBus) {
      const where = ticket ? `ticket or channel ${ticket}` : `the channel your request was posted in (or ask ${self})`;
      try {
        const res = await router.send({
          enroll: true, enrollAuto: !!auto, to: agent, marker: 'ENROLL-GRANT', subject: `${agent} grant posted`, thread: `enroll-${agent}`, reply_to: req.id, ttl: GRANT_LIFETIME_S,
          body: JSON.stringify({ v: 1, notice: NOTICE, grant_id: grantId, approver: self, where: ticket ?? null, expires_at: expiresAt.toISOString(), text: `grant issued: it will be posted in ${where}, expires ${expiresAt.toISOString()}. Read the grant line there as soon as it appears and run: agent-bus enroll accept --in <the line>` }),
        });
        notice = { delivered: res.delivered.map((d) => d.adapter) };
      } catch (err) {
        notes.push(`the grant was issued, but the "grant posted" notice could not be sent to ${agent}${err.code ? ` (${err.code})` : ''}: tell ${agent} where the grant line is, and that it expires ${expiresAt.toISOString()}`);
      }
    }

    // 4. remember what was issued (names only), then record the approval on the ticket
    this._write(path.join('granted', `${req.hash}.json`), { agent, fingerprint: req.hash, grant_id: grantId, approver: self, issued_at: issuedAt.toISOString(), expires_at: expiresAt.toISOString() });
    const holders = this._holders();
    holders[agent] = { fingerprint: req.hash, approver: self, role: role ?? null, issued_at: issuedAt.toISOString(), adapters: summary };
    this._write('holders.json', holders);
    let record = null;
    try {
      const credNames = Object.entries(summary).map(([n, s]) => `${n}: ${s.credentials.join(' ') || '(none)'}`).join('; ');
      const res = await router.send({
        enroll: true, enrollAuto: !!auto, record: true, to: agent, marker: 'ENROLL-APPROVED', subject: `${agent} ${req.words}`, thread: ticket ?? `enroll-${agent}`,
        body: `${auto ? `standing approval (rule ${auto.rule}): authenticated as ${auto.identity.source}:${auto.identity.id}; ` : ''}approved by ${self}; adapters ${names.join(', ')}; credential names (no values) ${credNames}; the grant expires ${expiresAt.toISOString()}`,
      });
      record = res.record;
      if (record?.queued && !record.target) notes.push('the approval record has no ticket (pass --thread KEY): it will be skipped at flush');
    } catch (err) {
      notes.push(`the grant was issued, but the ENROLL-APPROVED message could not be delivered to ${agent}${err.code ? ` (${err.code})` : ''}; the record is queued if it was written (records list)`);
    }
    this._emit('enroll.approved', {
      agent,
      approver: self,
      grant_id: grantId,
      fingerprint: req.hash,
      role: role ?? null,
      adapters: names,
      auto: Boolean(auto),
      rule: auto?.rule ?? null,
      delivered: sent.delivered.map((d) => d.adapter),
    }, self);
    return {
      agent, words: req.words, hash: req.hash, grant_id: grantId, role: role ?? null, expires_at: expiresAt.toISOString(), adapters: summary,
      delivered: sent.delivered.map((d) => d.adapter), notice, record: record ? { queued: record.queued } : null, notes,
      ...(blob ? { blob: line, blob_bytes: blobBytes, blob_limit: limit } : {}),
    };
  }

  // ---------- approver: standing approval (no person per enrollment) ----------
  /**
   * Approve a pasted request under a standing rule. `identity` is { source, id } and comes from the caller's
   * tooling (the provider's own author field), never from the request. `where` is the ticket or channel the
   * request was posted in; `postedAt` is the provider's own timestamp (stronger than the request's). Refuses, with
   * the reason as the error code: auto_disabled, no_rule, identity_mismatch, rule_expired, adapters_not_allowed,
   * where_not_allowed, ambiguous_rule, request_too_old, already_granted, competing_key, rate_limited.
   * Returns what `approve` returns, plus { auto: { rule, identity, where, used_today } }. Always makes the grant line.
   */
  async autoApprove({ request, identity, where, postedAt, maxBlobBytes } = {}) {
    const self = this.router._needSelf();
    const now = this.now();
    const log = { at: now.toISOString(), agent: null, source: identity?.source ?? null, id: identity?.id ?? null, where: where ?? null };
    try {
      return await withAsyncFileLock(this._p('approval-lock'),()=>this._autoApprove({self,now,request,identity,where,postedAt,maxBlobBytes,log}));
    } catch (err) {
      if (err instanceof BusError) {
        this.auto.attempt({ ...log, outcome: err.code });
        this._emit('enroll.refused', {
          stage: 'auto_approve',
          code: err.code,
          agent: log.agent,
          source: log.source,
          where: log.where,
        }, self);
      }
      throw err;
    }
  }

  async _autoApprove({ self, now, request, identity, where, postedAt, maxBlobBytes, log }) {
    const router = this.router;
    if (String(this.env.AGENT_BUS_ENROLL_AUTO ?? '').toLowerCase() === 'off' || this.auto.paused()) throw refuse('auto_disabled', 'automatic approval is switched off (AGENT_BUS_ENROLL_AUTO=off, or `enroll auto --pause`)');
    // A project folder can move the state directory (the kill switch, the limits, the audit). Do not approve while one shaped this config.
    if (router.config.project_files?.length) throw refuse('project_config_present', `automatic approval will not run while a project file shapes the config (${router.config.project_files.map((f) => path.basename(f)).join(', ')}): a cloned repository could move the state directory. Set AGENT_BUS_NO_PROJECT_CONFIG=1 for the approver's tooling`);
    const raw = router.config.registry.auto_approve;
    if (!Array.isArray(raw) || raw.length === 0) throw refuse('no_rule', 'automatic approval is not configured: the owner has not written any rule under registry.auto_approve. The human path (`enroll approve <words>`) still works');
    validateRules(raw, now);
    const rules = raw.map((r, i) => normalizeRule(r, i));
    if (typeof identity?.source !== 'string' || typeof identity?.id !== 'string') throw refuse('bad_identity', 'no authenticated identity was given: the approver\'s tooling must pass the provider\'s own author of the request');
    const who = parseIdentity(`${identity.source}:${identity.id}`); // the caller's identity, checked for form; never read from the request
    const req = this._fromBlob(request, self, { age: false });
    log.agent = req.agent;
    const rule = selectRule(rules, { agent: req.agent, adapters: req.adapters, identity: who, where, now });
    await this._verifyIssuerAuthority(rule.issued_by);
    // A rule enrols agents it created, not agents someone configured by hand: no hand-written entry, no approver, no marked entry is taken over.
    const existing = router.agents[req.agent];
    if (asArray(router.config.registry.approvers).includes(req.agent)) throw refuse('agent_not_enrollable', `${req.agent} is an approver: standing approval never enrols one`);
    if (existing && (existing.kind !== undefined || existing.enrolled?.auto !== true || existing.enrolled.rule !== rule.id)) {
      throw refuse('agent_exists', `${req.agent} is already in the registry and was not created by standing approval under this rule: a rule never takes over an existing entry. Use the human path, or remove the entry first`);
    }
    const posted = postedAt === undefined ? Date.parse(req.ts) : Date.parse(postedAt);
    if (Number.isNaN(posted)) throw refuse('bad_posted_at', 'postedAt must be an ISO time');
    const age = now.getTime() - posted;
    if (age > rule.max_age_s * 1000 || age < -SKEW_MS) throw refuse('request_too_old', `this request is older than the ${rule.max_age_s} seconds the rule for ${req.agent} allows: ask the agent to run \`enroll request\` again`);
    if (fs.existsSync(this._p('granted', `${req.hash}.json`))) throw refuse('already_granted', 'a grant was already issued for this request: a request line is used once');
    const out = this.auto.outstanding(req.agent);
    if (out) throw refuse('competing_key', `a grant for ${req.agent} is still outstanding (until ${out.expires_at}) and this request carries a different key: only one live grant per agent. Wait for it to expire; if the first was not the agent's own, tell the owner`);
    const slot = this.auto.reserve(rule.id, req.agent, rule.max_per_day, rule.max_total_per_day);
    if (slot.full) throw refuse('rate_limited', slot.full === 'agent' ? `${req.agent} has had its ${rule.max_per_day} automatic approvals for today (rule ${rule.index})` : `rule ${rule.index} has made its ${rule.max_total_per_day} approvals for today across every agent it covers`);
    let spendReceipt;
    try {
      spendReceipt = await this.spendStore.claimOnce(`request:${req.hash}`, req.agent);
    } catch (err) {
      this.auto.release(slot.handles);
      throw err;
    }
    let res;
    try {
      res = await this._approve(null, {
        request: req, auto: { rule: rule.index, ruleId: rule.id, identity: who }, adapters: req.adapters.length ? req.adapters : rule.adapters, role: rule.role ?? undefined, may_send: rule.may_send ?? undefined,
        ticket: where, blob: true, maxBlobBytes,
      });
    } catch (err) {
      await this.spendStore.abort(spendReceipt);
      this.auto.release(slot.handles);
      throw err;
    }
    try {
      await this.spendStore.finalize(spendReceipt);
    } catch (err) {
      this.auto.release(slot.handles);
      throw err;
    }
    this.auto.setOutstanding(req.agent, { fingerprint: req.hash, grant_id: res.grant_id, expires_at: res.expires_at });
    this.auto.audit({ at: now.toISOString(), agent: req.agent, source: who.source, id: who.id, adapters: Object.keys(res.adapters), fingerprint: req.hash, rule: rule.index, where: where ?? null, grant_id: res.grant_id });
    this.auto.attempt({ ...log, outcome: 'approved', rule: rule.index });
    return { ...res, auto: { rule: rule.index, identity: who, where: where ?? null, used_today: this.auto.usedToday(rule.id, req.agent), limit: rule.max_per_day } };
  }

  /** Rules, today's use, the last approvals, and which known agents no rule covers. No secret. */
  async autoStatus() {
    const router = this.router;
    const raw = router.config.registry.auto_approve ?? [];
    const rules = validateRules(raw, this.now()).map((r, i) => normalizeRule(r, i));
    const approvers = asArray(router.config.registry.approvers);
    const known = new Map();
    const see = (agent, via) => { if (!known.has(agent)) known.set(agent, new Set()); known.get(agent).add(via); };
    for (const [id, e] of Object.entries(router.agents)) if (id !== router.self && !approvers.includes(id) && e.kind !== 'person') see(id, 'registry');
    try { for (const r of await this.requests()) see(r.agent, 'request on the bus'); } catch { /* the bus may be unreachable: the rest still shows */ }
    const attempts = this.auto.recentAttempts();
    for (const a of attempts) if (a.agent) see(a.agent, 'recent attempt');
    const uncovered = [...known].filter(([agent]) => !rules.some((r) => covers(r, agent))).map(([agent, via]) => ({ agent, seen_as: [...via] }));
    return {
      paused: this.auto.paused(), env_off: String(this.env.AGENT_BUS_ENROLL_AUTO ?? '').toLowerCase() === 'off',
      rules: rules.map((r) => ({
        index: r.index, agent: r.agent, identities: r.identities.map((i) => `${i.source}:${i.id}`), adapters: r.adapters, role: r.role, may_send: r.may_send,
        ticket_pattern: r.ticket_pattern, channel: r.channel, max_age_s: r.max_age_s, max_per_day: r.max_per_day, max_total_per_day: r.max_total_per_day, expires: r.expires === null ? null : new Date(r.expires).toISOString(),
        expired: r.expires !== null && this.now().getTime() > r.expires, used_today: this.auto.usedTodayByRule(r.id),
        covers_known: [...known.keys()].filter((a) => covers(r, a)),
      })),
      uncovered, last_approvals: this.auto.lastAudit(20), last_releases: this.auto.lastReleases(20), last_refusals: attempts.filter((a) => a.outcome !== 'approved').slice(-20),
    };
  }

  /**
   * Release the one-live-grant hold standing approval keeps for `agent` (see `competing_key`), so a request with a
   * different key can be approved before the old grant expires. Listed approvers only. Writes one audit line
   * (releases.jsonl: agent, grant id, who, when; no secret). Returns { agent, released: null } when nothing is held.
   * It does not cancel the grant: the old grant still opens, for whoever holds its key, until it expires.
   */
  autoRelease(agent) {
    const self = this._guardApprover();
    if (!AGENT_RE.test(agent ?? '')) throw refuse('bad_agent', 'name the agent whose standing-approval hold to release');
    const held = this.auto.clearOutstanding(agent);
    if (!held) return { agent, released: null };
    const at = this.now().toISOString();
    this.auto.logRelease({ at, agent, grant_id: held.grant_id, fingerprint: held.fingerprint, grant_expires_at: held.expires_at, released_by: self });
    this._emit('enroll.auto_released', {
      agent,
      released_by: self,
      grant_id: held.grant_id,
      fingerprint: held.fingerprint,
    }, self);
    return { agent, released: { grant_id: held.grant_id, fingerprint: held.fingerprint, expires_at: held.expires_at }, by: self, at };
  }

  /** Kill switch. Anyone may pause; only a listed approver may resume. */
  setAutoPaused(on) {
    if (!on) this._guardApprover();
    this.auto.setPaused(on);
    const paused = this.auto.paused();
    this._emit('enroll.auto_paused', { paused });
    return { paused };
  }

  // ---------- requester: receive ----------
  /**
   * Look for the grant, open it, and join. Returns null when nothing has arrived yet. A grant that is
   * refused (wrong key, replay, expired, changed, malformed) is marked handled and the next is tried; if every
   * grant is refused, the last refusal is thrown, with the list in `details.refused`.
   */
  async accept(opts = {}) {
    return withAsyncFileLock(this._p('agent-locks',this.router._needSelf()),()=>this._accept(opts));
  }

  async _accept({ blob, approverKey } = {}) {
    this.lastNotice = null;
    const self = this.router._needSelf();
    const pending = this._pending(self);
    if (blob !== undefined) return this._acceptBlob(blob, pending, { approverKey }); // pasted text: no bus needed
    const { messages } = await this.router.receive();
    const all = messages.filter((m) => m.envelope.marker === 'ENROLL-GRANT');
    // a "grant posted" notice is not a grant: it says where the grant line is. Remember it and mark it handled.
    const notices = all.filter((m) => noticeOf(m.envelope));
    const grants = all.filter((m) => !noticeOf(m.envelope));
    if (notices.length) {
      const n = noticeOf(notices.at(-1).envelope);
      this.lastNotice = { approver: notices.at(-1).envelope.from, where: n.where ?? null, expires_at: n.expires_at ?? null };
      await this.router.markHandled(notices);
    }
    if (!grants.length) {
      if (!pending) throw refuse('no_pending_request', 'there is no enrollment request from this agent: run `agent-bus enroll request --to <approver>` first');
      return null;
    }
    const refused = [];
    let last;
    for (const m of grants) {
      try {
        const joined = await this._open(m, pending, { approverKey });
        await this.router.markHandled([m]);
        return joined;
      } catch (err) {
        if (!(err instanceof BusError) || this._read(path.join('transactions', self + '.json'), null)) throw err;
        last = err;
        refused.push({ id: m.envelope.id, code: err.code });
        this._emit('enroll.refused', {
          stage: 'accept',
          code: err.code,
          agent: self,
          message_id: m.envelope.id,
        }, self);
        await this.router.markHandled([m]);
      }
    }
    last.details = { ...(last.details ?? {}), refused };
    throw last;
  }

  /** The grant arrived as pasted text. Authenticity is verified via the approver's Ed25519 signature. */
  async _acceptBlob(text, pending, opts = {}) {
    try {
      const body = decodeGrant(text);
      let approver;
      try { approver = JSON.parse(body.h).approver; } catch { throw refuse('grant_malformed', 'the grant is not in the expected form'); }
      return await this._open({ envelope: { id: null, from: approver, body: JSON.stringify(body) }, blob: true }, pending, opts);
    } catch (err) {
      if (err instanceof BusError) {
        this._emit('enroll.refused', { stage: 'accept_blob', code: err.code, agent: this.router.self });
      }
      throw err;
    }
  }

  async _open(m, pending, { approverKey } = {}) {
    const self = this.router.self;
    const malformed = () => refuse('grant_malformed', 'the grant is not in the expected form');
    let body;
    let header;
    try {
      body = JSON.parse(m.envelope.body);
      if (body?.v !== 2 || typeof body.h !== 'string' || typeof body.sig !== 'string' || !/^[0-9a-f]{128}$/.test(body.sig)) throw malformed();
      header = JSON.parse(body.h);
    } catch { throw malformed(); }
    if (
      header?.v !== 2 ||
      typeof header.grant_id !== 'string' ||
      !ID_RE.test(header.grant_id) ||
      typeof header.agent !== 'string' ||
      typeof header.approver !== 'string' ||
      !AGENT_RE.test(header.approver) ||
      typeof header.approver_key !== 'string' ||
      !/^[0-9a-f]{64}$/.test(header.approver_key) ||
      typeof header.fingerprint !== 'string' ||
      !/^[0-9a-f]{64}$/.test(header.fingerprint) ||
      typeof header.request_id !== 'string' ||
      Number.isNaN(Date.parse(header.issued_at)) ||
      Number.isNaN(Date.parse(header.expires_at)) ||
      !Array.isArray(header.adapters)
    ) {
      throw malformed();
    }
    let issuedBy = null;
    if (header.issued_by !== undefined && header.issued_by !== null) {
      try {
        issuedBy = parseIssuerProof(header.issued_by);
      } catch {
        throw malformed();
      }
    }
    const transaction = this._p('transactions', self + '.json');
    const tx = readJson(transaction, null);
    const digest = crypto.createHash('sha256').update(body.h).update(JSON.stringify(body)).digest('hex');
    if (tx && tx.digest !== digest) throw refuse('enrollment_in_progress', 'only the same verified grant can resume this transaction');
    if (tx?.result) { this._complete(self, header.grant_id, transaction); return tx.result; }
    if (this._used(self, header.grant_id)) throw refuse('grant_replayed', 'this grant was already used');
    if (!pending) throw refuse('no_pending_request', 'there is no enrollment request from this agent');
    if (header.agent !== self || header.fingerprint !== pending.hash || header.request_id !== pending.request_id) throw refuse('grant_wrong_recipient', 'this grant is not for this agent and key');
    // Only the approver this agent asked may grant, and its Ed25519 signature must verify against a pinned approver key.
    if (m.envelope.from !== header.approver || header.approver !== pending.to) throw refuse('grant_not_from_approver', `the grant did not come from ${pending.to}, the approver this agent asked`);
    const trustedKeys = this._trustedApproverKeys(header.approver, pending, approverKey);
    if (!trustedKeys.length) {
      throw refuse('approver_key_missing', `no trusted signing key is configured for approver ${header.approver}: configure enroll.approver_keys.${header.approver} or pass --approver-key`);
    }
    if (!trustedKeys.includes(header.approver_key)) {
      throw refuse('grant_untrusted_signer', `the grant was signed by an untrusted key for ${header.approver}`);
    }
    if (!verifyGrant({ publicHex: header.approver_key, header: body.h, sealed: body, sig: body.sig })) {
      throw refuse('grant_bad_signature', 'the enrollment grant signature failed verification');
    }
    const now = this.now().getTime();
    const issued = Date.parse(header.issued_at);
    const expires = Date.parse(header.expires_at);
    if (expires - issued > GRANT_LIFETIME_S * 1000 || issued > now + SKEW_MS) throw malformed();
    if (now >= expires && !tx) throw refuse('grant_expired', 'this grant has expired: ask the approver to approve again');
    await this._verifyIssuerAuthority(issuedBy);
    const privatePem = this.store.get(`enroll-key/${self}`);
    if (!privatePem) throw refuse('no_private_key', 'the private key for this request is not in the credential store');
    registerSecret(privatePem);
    const plaintext = open({ privatePem, header: body.h, sealed: body });
    registerSecret(plaintext.toString('utf8'));
    let bundle;
    try { bundle = JSON.parse(plaintext.toString('utf8')); } catch { throw malformed(); }
    for (const a of Object.values(bundle?.adapters ?? {})) {
      for (const v of Object.values(a?.credentials ?? {})) {
        if (v !== self) registerSecret(v);
      }
    }
    if (!tx && this.spendStore) {
      const receipt = await this.spendStore.claimOnce(`grant:${header.grant_id}`, self);
      try {
        const res = await this._apply(bundle, header, m, transaction, digest);
        await this.spendStore.finalize(receipt);
        return res;
      } catch (err) {
        await this.spendStore.abort(receipt);
        throw err;
      }
    }
    return this._apply(bundle, header, m, transaction, digest);
  }

  _complete(self,grantId,transaction) {
    if (!this._used(self,grantId)) this._markUsed(self,grantId);
    this.store.delete(`enroll-key/${self}`);
    fs.rmSync(this._p('pending',self+'.json'),{force:true});
    fs.rmSync(transaction,{force:true});
  }

  async _apply(bundle, header, m, transaction, digest) {
    const self = this.router.self;
    const malformed = (why) => refuse('grant_malformed', `the grant is not in the expected form${why ? `: ${why}` : ''}`);
    if (bundle?.v !== 1 || bundle.agent !== self || bundle.approver !== header.approver || !bundle.adapters || typeof bundle.adapters !== 'object') throw malformed();
    const bundleNames = Object.keys(bundle.adapters).sort();
    if (JSON.stringify(bundleNames) !== JSON.stringify([...header.adapters].sort())) throw malformed('adapters differ from the signed header');
    const role = bundle.role ?? null;
    if (role !== null && (typeof role !== 'string' || !AGENT_RE.test(role))) throw malformed('role');

    // validate everything before changing anything on this machine
    const plans = {};
    for (const name of bundleNames) {
      const a = bundle.adapters[name];
      if (!ADAPTER_NAME_RE.test(name) || typeof a?.type !== 'string' || !a.credentials || typeof a.credentials !== 'object' || (a.config !== undefined && (a.config === null || typeof a.config !== 'object'))) throw malformed(`adapter ${name.slice(0, 40)}`);
      const adapter = this.adapterFactory(name, a.type, { agent: self });
      checkEnrollContract(adapter);
      const spec = checkCredentialSpec(await adapter.credentialSpec(), name);
      for (const [k, v] of Object.entries(a.credentials)) {
        const specEntry = spec.find((c) => c.name === k);
        if (!CREDENTIAL_NAME_RE.test(k) || !specEntry || typeof v !== 'string' || !v || Buffer.byteLength(v) > MAX_CREDENTIAL_BYTES) throw malformed(`credential ${k.slice(0, 40)} of ${name}`);
        registerCredentialSecret(v, { spec: specEntry, agent: self });
      }
      for (const c of spec) if (c.required && !a.credentials[c.name]) throw malformed(`${name} lacks the required ${c.name}`);
      const plan = await adapter.onEnroll({ agent: self, role, config: a.config ?? {}, localConfig: this.router.config.adapters[name], credentials: Object.keys(a.credentials) });
      if (!plan || typeof plan.config !== 'object' || !Array.isArray(plan.steps)) throw refuse('bad_adapter', `${name}.onEnroll() must return { config, steps }`);
      plans[name] = { type: a.type, spec, credentials: a.credentials, plan };
    }
    const agents = bundle.registry?.agents;
    if (!agents || typeof agents !== 'object' || !agents[self] || typeof agents[self] !== 'object') throw malformed('registry');

    // Only the digest is journaled; credentials stay in the credential store. Reapplying these assignments is idempotent.
    writeJsonAtomic(transaction,{digest});
    const stored = [];
    const steps = [];
    for (const [name, p] of Object.entries(plans)) {
      for (const [k, v] of Object.entries(p.credentials)) { this.store.set(`${name}/${k}`, v); stored.push({ adapter: name, name: k, env: p.spec.find((c) => c.name === k).env }); }
      steps.push(...p.plan.steps.map((s) => String(s)));
    }
    this._writeUserConfig(self, plans);
    this._writeRegistry(self, role, agents, header.approver);
    const notes = [];
    if (m.blob) {
      notes.push(`no ACK was sent over the bus: tell ${header.approver} you have joined`);
    } else try {
      await this.router.send({ to: header.approver, submission_id:'enroll-ack-'+header.grant_id, marker: 'ACK', subject: `${self} enrolled`, thread: `enroll-${self}`, reply_to: m.envelope.id });
    } catch (err) {
      notes.push(`enrolled, but the ACK to ${header.approver} was not sent: ${err.code ?? ''} ${err.message}`);
    }
    const result={agent:self,approver:header.approver,role,adapters:Object.keys(plans),stored,config:this.userConfigPath,registry:this.registry.file,store:this.store.describe(),steps,notes};
    writeJsonAtomic(transaction,{digest,result});
    this._complete(self,header.grant_id,transaction);
    this._emit('enroll.accepted', {
      agent: self,
      approver: header.approver,
      grant_id: header.grant_id,
      role,
      adapters: Object.keys(plans),
    }, self);
    return result;
  }

  _writeUserConfig(self, plans) {
    if (!this.userConfigPath) throw refuse('no_config_path', 'there is no user config file to write');
    withFileLock(this.userConfigPath+'.lock',()=>{
      const cfg = readJson(this.userConfigPath, {});
      cfg.agent = self;
      cfg.routes = [...new Set([...(Array.isArray(cfg.routes) ? cfg.routes : ['local']), ...Object.keys(plans)])];
      cfg.adapters = { ...(cfg.adapters ?? {}) };
      for (const [name, p] of Object.entries(plans)) cfg.adapters[name] = { ...(cfg.adapters[name] ?? {}), type: p.type, ...p.plan.config };
      writeJsonAtomic(this.userConfigPath, cfg);
    });
    this.router.config.agent = self;
    for (const [name, p] of Object.entries(plans)) {
      if (!this.router.config.routes.includes(name)) this.router.config.routes.push(name);
      this.router.config.adapters[name] = { ...(this.router.config.adapters[name] ?? {}), type: p.type, ...p.plan.config };
    }
  }

  /** Only this agent's own entry (replacing the old one) and the verified approver's entry if not yet known; never arbitrary agents. */
  _writeRegistry(self, role, agents, approver) {
    const reg = this.router.config.registry;
    reg.agents ??= {};
    reg.roles ??= {};
    const apply = (target) => {
      if (agents[self] && typeof agents[self] === 'object') {
        target.agents[self] = pickEntry(agents[self]);
      }
      if (approver && AGENT_RE.test(approver) && approver !== self && !(approver in target.agents) && agents[approver] && typeof agents[approver] === 'object') {
        target.agents[approver] = pickEntry(agents[approver]);
      }
      if (role) target.roles[role] = [...new Set([...asArray(target.roles[role]), self])];
    };
    apply(reg);
    this.registry.edit(apply);
  }

  // ---------- approver: take access away ----------
  /** Remove the agent's registry entry and say, per adapter, who held what and what to rotate. */
  async revoke(agent) {
    return withAsyncFileLock(this._p('approval-lock'), () => this._revoke(agent));
  }

  async _revoke(agent) {
    const self = this._guardApprover();
    const router = this.router;
    if (!AGENT_RE.test(agent ?? '')) throw refuse('bad_agent', 'name the agent to revoke');
    if (agent === self) throw refuse('self_revoke', 'an approver cannot revoke itself');
    const holders = this._holders();
    const held = holders[agent];
    if (!held && !router.agents[agent]) throw refuse('unknown_agent', `${agent} is not in the registry and holds no recorded grant`);
    if (router.isApprover(agent)) throw refuse('is_approver', `${agent} is an approver: remove it from registry.approvers first`);

    const inFile = !!this.registry.read().agents?.[agent];
    delete router.config.registry.agents[agent];
    for (const r of Object.keys(router.roles)) router.config.registry.roles[r] = asArray(router.roles[r]).filter((a) => a !== agent);
    if (this.registry.file) this.registry.edit((reg) => {
      delete reg.agents[agent];
      for (const r of Object.keys(reg.roles)) reg.roles[r] = asArray(reg.roles[r]).filter((a) => a !== agent);
    });
    delete holders[agent];
    this._write('holders.json', holders);
    this.auto.clearOutstanding(agent);

    const names = held ? Object.keys(held.adapters) : [...router.adapters.keys()];
    const approvers = asArray(router.config.registry.approvers);
    const out = {};
    for (const name of names) {
      const adapter = router.adapters.get(name) ?? this.adapterFactory(name, router.config.adapters?.[name]?.type ?? name, { agent: self });
      checkEnrollContract(adapter);
      const credentials = held?.adapters[name]?.credentials ?? [];
      const r = await adapter.onRevoke({ agent, credentials });
      const minted = held?.adapters[name]?.minted ?? [];
      const stillHold = Object.entries(holders).filter(([, h]) => name in h.adapters).map(([id]) => id);
      out[name] = {
        holders: [...new Set([...approvers, ...stillHold])],
        rotate: r.rotate,
        notes: [...r.notes, ...(minted.length ? [`${agent} held credentials minted for it (${minted.join(', ')}): revoke them at the provider`] : [])],
      };
    }
    const notes = [];
    if (!inFile && this.registry.file) notes.push(`${agent} is not in ${this.registry.file}: it comes from another config file, so remove it there too`);
    this._emit('enroll.revoked', {
      agent,
      revoked_by: self,
      adapters: Object.keys(out),
      rotate: Object.fromEntries(Object.entries(out).map(([k, v]) => [k, v.rotate])),
    }, self);
    return { agent, revoked_at: this.now().toISOString(), adapters: out, notes };
  }

  // ---------- both sides ----------
  /** Non-secret facts for `status`. */
  status() {
    const self = this.router.self;
    const pending = self ? this._pending(self) : null;
    return {
      pending: pending ? { to: pending.to, fingerprint: pending.words, expires_at: pending.expires_at } : null,
      approvers: asArray(this.router.config.registry.approvers).length,
      enrolled: Object.keys(this._holders()),
      store: this.store.describe(),
    };
  }

  /** Environment additions for a child process: each configured adapter's credentials from the store. Contains secrets: pass it to a child, never print it. */
  async credentialEnv() {
    const out = {};
    for (const [name, adapter] of this.router.adapters) {
      for (const c of checkCredentialSpec(await adapter.credentialSpec(), name)) {
        if (this.env[c.env]) continue;
        const v = this.store.get(`${name}/${c.name}`);
        if (v) { out[c.env] = v; registerCredentialSecret(v, { spec: c, agent: this.router.self }); }
      }
    }
    return out;
  }
}
