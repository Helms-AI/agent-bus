import fs from 'node:fs';
import path from 'node:path';
import { sign, verify } from 'node:crypto';
import { BusError } from './errors.mjs';
import { AGENT_RE } from './envelope.mjs';
import { withFileLock } from './file-lock.mjs';
import { readJson, writeJsonAtomic } from './util.mjs';
import { canonical, hash, publicKeyFingerprint, signingKey, verificationKey } from './protocol-keys.mjs';
import { protocolBarriers } from './protocol-barriers.mjs';
import { checkProtocolStore } from './protocol-store.mjs';
import { createProtocolStore, PROTOCOL_STORE_REGISTRY } from './protocol-storage.mjs';

export { initProtocolKeys } from './protocol-keys.mjs';

const HEX = /^[0-9a-f]{64}$/;
const MAX_STAGE_ATTEMPTS = 64;
const fail = (code, msg) => {
  throw new BusError(code, msg);
};
const pad = (seq) => String(seq).padStart(12, '0');
const revisionKey = (seq) => 'versions.' + pad(seq);
const stageKey = (seq, attempt = 0) => (attempt === 0 ? 'stages.' + pad(seq) : 'stages.' + pad(seq) + '-' + attempt);
const abortKey = (seq, attempt = 0) => (attempt === 0 ? 'aborts.' + pad(seq) : 'aborts.' + pad(seq) + '-' + attempt);
const receiptKey = (r) => 'receipts.' + hash(r.session) + '.' + pad(r.sequence);
const STATUSES = new Set(['loaded', 'delivered', 'unsupported', 'failed', 'pending']);
const signedBytes = (doc) => Buffer.from(canonical(['agent-bus-protocol-activation-v1', doc]));
const abortBytes = (doc) => Buffer.from(canonical(['agent-bus-protocol-abort-v1', doc]));
const metadata = ({ bundle, ...rest }) => rest;
function callNow(fn) {
  return new Date(fn()).toISOString();
}

/** Signed append-only chain. The storage key for sequence N+1 is the CAS, so
 * competing writers cannot fork the active chain or leave a dangling head. */
export async function openProtocolRegistry({
  config,
  env = process.env,
  builtin,
  validateBundle,
  identity,
  now = Date.now,
  beforeActivate,
  store: injectedStore = null,
  barriers = null,
  events = null,
  scrubber = null,
  storeRegistry = PROTOCOL_STORE_REGISTRY,
}) {
  const spec = config.protocol ?? {};
  const cfg = spec.registry ?? { type: 'filesystem' };
  let store;
  let storeType;
  let remote;
  let base;
  let namespace;
  let anchorScope;

  if (injectedStore) {
    store = checkProtocolStore(injectedStore);
    storeType = store.type;
    remote = storeType === 'nats';
    base = cfg.directory ?? path.join(config.root, 'protocol-registry');
    namespace = cfg.id ?? (remote ? 'nats:' + (cfg.bucket ?? 'AGENT_BUS_PROTOCOL') : storeType);
    anchorScope = remote ? 'jetstream' : storeType;
  } else {
    storeType = cfg.type ?? 'filesystem';
    if (!storeRegistry.has(storeType)) {
      fail('bad_config', 'Unknown protocol registry backend');
    }
    remote = storeType === 'nats';
    base = cfg.directory ?? path.join(config.root, 'protocol-registry');
    if ((remote || cfg.directory) && !spec.public_key_file) {
      fail('protocol_keys', 'A shared protocol registry requires an explicitly configured public_key_file');
    }
    if (storeType === 'filesystem' && !path.isAbsolute(base)) {
      fail('bad_config', 'Use an absolute protocol registry directory');
    }
    store = createProtocolStore(cfg, { env, directory: base }, { registry: storeRegistry });
    namespace = cfg.id ?? (remote ? 'nats:' + (cfg.bucket ?? 'AGENT_BUS_PROTOCOL') : storeType);
    anchorScope = remote ? 'jetstream' : (storeType === 'filesystem' ? base : storeType);
  }

  let pub = !injectedStore && (remote || cfg.directory) ? verificationKey(config) : null;
  if (!pub) {
    try {
      pub = verificationKey(config);
    } catch {
      pub = null;
    }
  }

  function emitProtocolEvent(type, data, actor = identity?.agent ?? null) {
    if (!events) return;
    const cleanActor = typeof actor === 'string' && actor.trim() ? actor : null;
    const cleanData = scrubber ? scrubber.redactDeep(data) : data;
    events.emit({ type, source: 'protocol', actor: cleanActor, data: cleanData });
  }

  // Key the local anti-rewind anchor on the public key SHA-256 fingerprint (not the file path string),
  // so moving or symlinking public_key_file never resets the rewind guard.
  function statePaths() {
    const keyId = pub ? publicKeyFingerprint(pub) : 'local';
    const local = path.join(config.root, 'protocol-state', hash(canonical([namespace, anchorScope, keyId])));
    return { local, anchor: path.join(local, 'verified.json'), pending: path.join(local, 'pending') };
  }

  function baseline(bundle) {
    const digest = hash(canonical(bundle));
    return {
      revision: hash(canonical(['agent-bus-protocol-builtin-v1', digest])),
      sequence: 0,
      digest,
      bundle,
      source: 'builtin',
      previous: null,
      action: 'builtin',
      actor: null,
      at: null,
    };
  }

  const genesis = baseline(validateBundle(structuredClone(builtin)));
  let cache = [genesis];
  let closed = false;
  const subscriptions = new Set();

  function assertOpen() {
    if (closed) fail('protocol_closed', 'Protocol registry has closed');
  }

  function verifySignature(payloadBytes, sig) {
    pub ??= verificationKey(config);
    return (
      typeof sig === 'string' &&
      sig.length === 88 &&
      Buffer.from(sig, 'base64').toString('base64') === sig &&
      verify(null, payloadBytes, pub, Buffer.from(sig, 'base64'))
    );
  }

  function check(row, previous, rows) {
    const { activation: a, signature } = row ?? {};
    if (!a || Object.keys(row).length !== 2 || !verifySignature(signedBytes(a), signature)) {
      fail('protocol_invalid', 'Protocol activation signature failed verification');
    }
    if (
      a.v !== 1 ||
      a.namespace !== namespace ||
      a.previous !== previous.revision ||
      a.sequence !== previous.sequence + 1 ||
      !['publish', 'rollback'].includes(a.action) ||
      typeof a.actor !== 'string' ||
      !AGENT_RE.test(a.actor) ||
      !Number.isFinite(Date.parse(a.at)) ||
      a.digest !== hash(canonical(a.bundle))
    ) {
      fail('protocol_invalid', 'Protocol activation failed chain validation');
    }
    if (spec.publishers !== undefined && (!Array.isArray(spec.publishers) || !spec.publishers.includes(a.actor))) {
      fail('protocol_invalid', 'Protocol activation actor is not in configured protocol.publishers');
    }
    if (a.action === 'rollback' && !rows.some((r) => r.revision === a.target && r.digest === a.digest)) {
      fail('protocol_invalid', 'Protocol rollback targets an unverified revision');
    }
    if (a.action === 'publish' && a.target !== null) {
      fail('protocol_invalid', 'Unexpected protocol target');
    }
    if (a.baseline !== undefined) {
      try {
        if (
          a.sequence !== 1 ||
          baseline(a.baseline).revision !== previous.revision ||
          canonical(validateBundle(structuredClone(a.baseline))) !== canonical(a.baseline)
        ) {
          throw Error();
        }
      } catch {
        fail('protocol_invalid', 'Invalid signed protocol baseline');
      }
    }
    const { baseline: original, ...publicActivation } = a;
    return { ...publicActivation, revision: hash(canonical(row)), source: storeType };
  }

  function validAbort(doc, seq, attempt, stageRevision) {
    const { abort: a, signature } = doc ?? {};
    if (!a || Object.keys(doc).length !== 2 || !verifySignature(abortBytes(a), signature)) return false;
    if (
      a.v !== 1 ||
      a.namespace !== namespace ||
      a.sequence !== seq ||
      a.attempt !== attempt ||
      a.stage_revision !== stageRevision ||
      typeof a.actor !== 'string' ||
      !AGENT_RE.test(a.actor) ||
      !Number.isFinite(Date.parse(a.at))
    ) {
      return false;
    }
    if (spec.publishers !== undefined && (!Array.isArray(spec.publishers) || !spec.publishers.includes(a.actor))) {
      return false;
    }
    return true;
  }

  function supported(row) {
    try {
      const bundle = validateBundle(structuredClone(row.bundle));
      if (canonical(bundle) !== canonical(row.bundle)) throw new Error('Protocol is not in canonical form');
      return structuredClone({ ...row, bundle });
    } catch (err) {
      throw new BusError(err.code ?? 'invalid_protocol', err.message, {
        revision: row.revision,
        sequence: row.sequence,
        digest: row.digest,
      });
    }
  }

  async function findStageSlot(seq) {
    for (let attempt = 0; attempt < MAX_STAGE_ATTEMPTS; attempt++) {
      const row = await store.read(stageKey(seq, attempt));
      if (!row) return { row: null, attempt };
      const aborted = await store.read(abortKey(seq, attempt));
      if (aborted && validAbort(aborted, seq, attempt, hash(canonical(row)))) continue;
      return { row, attempt };
    }
    fail('protocol_conflict', 'Too many superseded protocol stages for this sequence');
  }

  async function history(retries = 2) {
    assertOpen();
    // A reader with an observed activation must reject a rewound or replaced
    // chain even if the replacement contains documents validly signed earlier.
    let rows = cache.slice();
    let tail = rows.at(-1);
    if (tail.sequence) {
      const stored = await store.read(revisionKey(tail.sequence));
      if (!stored || hash(canonical(stored)) !== tail.revision) {
        emitProtocolEvent('protocol.rewind_detected', {
          expected_sequence: tail.sequence,
          expected_revision: tail.revision,
          observed_revision: stored ? hash(canonical(stored)) : null,
          reason: 'tail_changed',
        });
        fail('protocol_rewind', 'Previously verified protocol history disappeared or changed');
      }
    } else {
      // A later plugin may package a newer default. The first publisher signs
      // the old baseline in full so peers can still verify its genesis, and
      // decode messages stamped before that first activation.
      const first = await store.read(revisionKey(1));
      const proof = first ?? (await findStageSlot(1)).row;
      if (proof?.activation?.baseline !== undefined) {
        const original = baseline(proof.activation.baseline);
        const verified = check(proof, original, [original]);
        rows = first ? [original, verified] : [original];
      } else if (first) {
        rows.push(check(first, rows[0], rows));
      }
    }
    for (;;) {
      const row = await store.read(revisionKey(rows.length));
      if (!row) break;
      const next = check(row, rows.at(-1), rows);
      rows.push(next);
    }
    tail = rows.at(-1);
    const { anchor } = statePaths();
    function advance() {
      const known = readJson(anchor, null);
      if (known?.sequence > tail.sequence && retries > 0) return false;
      if (known && rows[known.sequence]?.revision !== known.revision) {
        emitProtocolEvent('protocol.rewind_detected', {
          expected_sequence: known.sequence,
          expected_revision: known.revision,
          observed_sequence: tail.sequence,
          observed_revision: rows[known.sequence]?.revision ?? null,
          reason: 'anchor_ahead',
        });
        fail('protocol_rewind', 'Registry history is behind the locally verified activation');
      }
      if (tail.sequence > (known?.sequence ?? 0)) writeJsonAtomic(anchor, metadata(tail));
      return true;
    }
    if ((tail.sequence || fs.existsSync(anchor)) && !withFileLock(anchor + '.lock', advance)) {
      return history(retries - 1);
    }
    if (tail.sequence >= cache.length - 1) cache = rows;
    return rows;
  }

  async function current() {
    return supported((await history()).at(-1));
  }

  async function get(revision) {
    if (typeof revision !== 'string' || !HEX.test(revision)) fail('protocol_revision', 'Invalid protocol revision');
    const row = (await history()).find((r) => r.revision === revision);
    if (!row) fail('protocol_not_found', 'Unknown protocol revision');
    return supported(row);
  }

  function publisher(actor, expectedRevision) {
    if (
      typeof actor !== 'string' ||
      !AGENT_RE.test(actor) ||
      (spec.publishers !== undefined && (!Array.isArray(spec.publishers) || !spec.publishers.includes(actor)))
    ) {
      fail('protocol_forbidden', 'A configured protocol publisher is required');
    }
    if (typeof expectedRevision !== 'string' || !HEX.test(expectedRevision)) {
      fail('protocol_revision', 'Supply the expected active revision');
    }
    const key = signingKey(config);
    pub ??= verificationKey(config);
    return key;
  }

  // A signed stage freezes the proposed bytes (timestamp, actor, targets and
  // signature). Any authorized publisher with matching NATS namespace access can
  // complete those exact bytes after every required messaging authority has fenced.
  const { managed, fences, install } = protocolBarriers({ config, env, identity, beforeActivate, barriers });

  async function finish(row, rows) {
    const head = rows.at(-1);
    const next = check(row, head, rows);
    supported(next);
    if (next.managed) {
      await install({ previous: structuredClone(head), next: structuredClone(next), staged: structuredClone(row) });
    }
    const key = revisionKey(next.sequence);
    if (!(await store.create(key, row))) {
      const winner = await store.read(key);
      if (!next.managed || !winner || hash(canonical(winner)) !== next.revision) {
        fail('protocol_conflict', 'Another publisher activated the next revision first');
      }
    }
    await history();
    if (next.action === 'publish') {
      emitProtocolEvent('protocol.published', {
        sequence: next.sequence,
        revision: next.revision,
        previous: next.previous,
        digest: next.digest,
        actor: next.actor,
        id: next.bundle.id,
        title: next.bundle.title,
        routes: next.bundle.routes ?? null,
      }, next.actor);
    } else if (next.action === 'rollback') {
      emitProtocolEvent('protocol.rolled_back', {
        sequence: next.sequence,
        revision: next.revision,
        target: next.target,
        previous: next.previous,
        digest: next.digest,
        actor: next.actor,
        id: next.bundle.id,
      }, next.actor);
    }
    emitProtocolEvent('protocol.switched', {
      from_revision: head.revision,
      to_revision: next.revision,
      from_sequence: head.sequence,
      to_sequence: next.sequence,
      action: next.action,
      actor: next.actor,
      id: next.bundle.id,
    }, next.actor);
    return structuredClone(next);
  }

  async function stage(rows) {
    const { row } = await findStageSlot(rows.length);
    if (row) check(row, rows.at(-1), rows);
    return row;
  }

  async function activate(action, bundle, target, { expectedRevision, actor } = {}) {
    const key = publisher(actor, expectedRevision);
    const rows = await history();
    const head = rows.at(-1);
    if (expectedRevision !== head.revision) fail('protocol_conflict', 'Protocol changed since the revision you supplied');
    if (action === 'rollback') {
      const match = rows.find((r) => r.revision === target);
      if (!match) fail('protocol_not_found', 'Rollback target is outside verified history');
      bundle = match.bundle;
    }
    const normalized = validateBundle(structuredClone(bundle));
    const a = {
      v: 1,
      namespace,
      sequence: head.sequence + 1,
      previous: head.revision,
      action,
      target,
      actor,
      at: callNow(now),
      digest: hash(canonical(normalized)),
      bundle: normalized,
      managed,
      fences,
    };
    if (a.sequence === 1) a.baseline = head.bundle;
    let row = { activation: a, signature: sign(null, signedBytes(a), key).toString('base64') };
    const slot = await findStageSlot(a.sequence);
    if (slot.row) {
      row = slot.row;
      check(row, head, rows);
      if (
        row.activation.action !== action ||
        row.activation.target !== target ||
        row.activation.digest !== a.digest ||
        row.activation.actor !== actor ||
        row.activation.managed !== managed
      ) {
        const code = row.activation.managed ? 'protocol_staged' : 'protocol_conflict';
        fail(code, 'Another signed change won this revision; inspect the current or staged activation');
      }
    } else if (!(await store.create(stageKey(a.sequence, slot.attempt), row))) {
      row = await stage(rows);
      if (
        !row ||
        row.activation.action !== action ||
        row.activation.target !== target ||
        row.activation.digest !== a.digest ||
        row.activation.actor !== actor ||
        row.activation.managed !== managed
      ) {
        const code = row?.activation.managed ? 'protocol_staged' : 'protocol_conflict';
        fail(code, 'Another signed change won this revision; inspect the current or staged activation');
      }
    } else {
      emitProtocolEvent('protocol.staged', {
        sequence: a.sequence,
        action,
        actor,
        digest: a.digest,
        managed,
        revision: hash(canonical(row)),
      }, actor);
    }
    return finish(row, rows);
  }

  async function resume({ actor, expectedRevision } = {}) {
    publisher(actor, expectedRevision);
    const rows = await history();
    if (rows.at(-1).revision !== expectedRevision) fail('protocol_conflict', 'Active protocol changed before resume');
    const row = await stage(rows);
    if (!row) fail('protocol_not_found', 'No signed protocol activation is awaiting completion');
    return finish(row, rows);
  }

  /** Sign and publish an immutable abort record superseding a stuck stage so a fresh activation can proceed. */
  async function abortStage({ actor, expectedRevision, reason } = {}) {
    const key = publisher(actor, expectedRevision);
    const rows = await history();
    const head = rows.at(-1);
    if (head.revision !== expectedRevision) fail('protocol_conflict', 'Active protocol changed before abort');
    const seq = rows.length;
    const { row, attempt } = await findStageSlot(seq);
    if (!row) fail('protocol_not_found', 'No signed protocol activation is awaiting completion');
    const stageRevision = hash(canonical(row));
    const a = {
      v: 1,
      namespace,
      sequence: seq,
      attempt,
      stage_revision: stageRevision,
      actor,
      reason: reason ?? null,
      at: callNow(now),
    };
    const abortDoc = { abort: a, signature: sign(null, abortBytes(a), key).toString('base64') };
    await store.create(abortKey(seq, attempt), abortDoc);
    emitProtocolEvent('protocol.aborted', {
      sequence: seq,
      attempt,
      aborted_revision: stageRevision,
      actor,
      reason: a.reason,
    }, actor);
    return { sequence: seq, attempt, aborted_revision: stageRevision, actor, at: a.at, reason: a.reason };
  }

  async function stagedProof() {
    return structuredClone(await stage(await history()));
  }

  async function staged() {
    const rows = await history();
    const row = await stage(rows);
    return row ? metadata(check(row, rows.at(-1), rows)) : null;
  }

  function authentic(row) {
    const r = row?.data;
    return Boolean(
      r &&
        AGENT_RE.test(r.session) &&
        AGENT_RE.test(r.agent) &&
        HEX.test(r.revision) &&
        Number.isSafeInteger(r.sequence) &&
        r.sequence >= 0 &&
        STATUSES.has(r.status) &&
        Number.isFinite(Date.parse(r.at)) &&
        identity?.verifyProtocolReceipt?.(r, row.proof),
    );
  }

  function keep(old, next) {
    if (!authentic(old) || old.data.revision !== next.data.revision) return false;
    // Re-observing loaded/delivered on reconnect should not downgrade a
    // successful application or overwrite a more recent attempt.
    if (old.data.status === next.data.status && old.data.detail === next.data.detail) return true;
    if (old.data.status === 'delivered' && ['pending', 'loaded', 'delivered'].includes(next.data.status)) return true;
    return old.data.at > next.data.at;
  }

  async function flushReceipts() {
    if (!identity?.address) return;
    const { pending } = statePaths();
    const dir = path.join(pending, hash(identity.address));
    let files;
    try {
      files = fs.readdirSync(dir);
    } catch (e) {
      if (e.code === 'ENOENT') return;
      throw e;
    }
    for (const name of files.filter((n) => HEX.test(n))) {
      const file = path.join(dir, name);
      let row = null;
      try {
        row = readJson(file, null);
      } catch {
        // Quarantine corrupt queued receipt file so it never blocks subsequent valid receipts.
        fs.rmSync(file, { force: true });
        continue;
      }
      if (!row) continue;
      if (!authentic(row) || row.data.session !== identity.address || hash(canonical(row)) !== name) {
        fs.rmSync(file, { force: true });
        continue;
      }
      await store.receipt(receiptKey(row.data), row, keep);
      fs.rmSync(file, { force: true });
    }
  }

  async function receipt({ session, agent, revision, status, detail } = {}) {
    assertOpen();
    if (
      !identity?.signProtocolReceipt ||
      session !== identity.address ||
      agent !== identity.agent ||
      !STATUSES.has(status) ||
      (detail !== undefined && (typeof detail !== 'string' || detail.length > 256))
    ) {
      fail('protocol_receipt', 'Invalid session, agent or protocol receipt status');
    }
    let snap;
    try {
      snap = (await history()).find((r) => r.revision === revision);
      if (!snap) fail('protocol_not_found', 'Unknown protocol revision');
      if (['loaded', 'delivered'].includes(status)) supported(snap);
    } catch (err) {
      if (err instanceof BusError && !['protocol_offline', 'nats_unavailable'].includes(err.code)) throw err;
      snap = cache.find((r) => r.revision === revision) ?? readJson(statePaths().anchor, null);
      if (snap?.revision !== revision) throw err;
    }
    const data = { session, agent, revision, sequence: snap.sequence, status, detail: detail ?? null, at: callNow(now) };
    const row = { data, proof: identity.signProtocolReceipt(data) };
    if (!authentic(row)) fail('protocol_receipt', 'Session did not authenticate its protocol receipt');
    writeJsonAtomic(path.join(statePaths().pending, hash(session), hash(canonical(row))), row);
    try {
      await flushReceipts();
      emitProtocolEvent('protocol.receipt_recorded', {
        session,
        agent,
        revision,
        sequence: snap.sequence,
        status,
        detail: detail ?? null,
        synced: true,
      }, agent);
      return { ...data, synced: true };
    } catch (err) {
      if (err instanceof BusError && !['protocol_offline', 'nats_unavailable'].includes(err.code)) throw err;
      emitProtocolEvent('protocol.receipt_recorded', {
        session,
        agent,
        revision,
        sequence: snap.sequence,
        status,
        detail: detail ?? null,
        synced: false,
      }, agent);
      return { ...data, synced: false };
    }
  }

  async function receipts() {
    assertOpen();
    if (!identity?.verifyProtocolReceipt) {
      fail('protocol_receipt', 'A verified session identity is required to inspect receipts');
    }
    await flushReceipts();
    const rows = await history();
    const out = [];
    for (const key of await store.receiptKeys()) {
      const row = await store.read(key);
      if (authentic(row) && key === receiptKey(row.data) && rows[row.data.sequence]?.revision === row.data.revision) {
        out.push(row.data);
      }
    }
    return out.sort((a, b) => b.sequence - a.sequence || a.session.localeCompare(b.session));
  }

  async function watch(onChange, { signal, pollMs = 15000, onError = () => {} } = {}) {
    assertOpen();
    if (typeof onChange !== 'function' || !Number.isFinite(pollMs) || pollMs < 10) {
      fail('bad_config', 'Invalid protocol watcher');
    }
    let stopped = false;
    let running = false;
    let dirty = false;
    let seen;
    let unsub;
    const pump = async () => {
      dirty = true;
      if (running || stopped) return;
      running = true;
      try {
        while (dirty && !stopped) {
          dirty = false;
          try {
            const head = await current();
            if (stopped) break;
            if (seen !== head.revision) {
              await onChange(head);
              seen = head.revision;
            }
            await flushReceipts();
          } catch (err) {
            if (!stopped) onError(err);
          }
        }
      } finally {
        running = false;
      }
    };
    try {
      unsub = await store.subscribe(() => void pump());
    } catch (err) {
      onError(err);
    }
    const timer = setInterval(() => void pump(), pollMs);
    timer.unref?.();
    const h = {
      close() {
        stopped = true;
        clearInterval(timer);
        unsub?.();
        signal?.removeEventListener('abort', h.close);
        subscriptions.delete(h);
      },
    };
    subscriptions.add(h);
    signal?.addEventListener('abort', h.close, { once: true });
    if (signal?.aborted) h.close();
    else void pump();
    return h;
  }

  return {
    current,
    get,
    resume,
    abortStage,
    staged,
    stagedProof,
    versions: async () => (await history()).map(metadata).reverse(),
    publish: (bundle, opts) => activate('publish', bundle, null, opts),
    rollback: (revision, opts) => activate('rollback', null, revision, opts),
    watch,
    receipt,
    receipts,
    flushReceipts,
    async close() {
      closed = true;
      for (const h of subscriptions) h.close();
      await store.close?.();
    },
  };
}
