import { verify } from 'node:crypto';
import { ADAPTER_NAME_RE, AGENT_RE, LIMITS, REF_RE, ROOM_RE, bodyBytes, createEnvelope, validate } from '../envelope.mjs';
import { BusError } from '../errors.mjs';
import { canonical, hash, verificationKey } from '../protocol-keys.mjs';
import { openIdentityVerifier } from '../identity.mjs';
import { checkCapabilities, enforceBundle, bootstrapMarkers } from '../protocol-bundle.mjs';
import { MAX_BODY, PAGE_SIZE, agentToken, checkCursor, cursorFor, subjects, tokenAgent } from './nats-subjects.mjs';

// Existing publishers can still import the client helper here.
export { protocolBarrier } from './nats.mjs';

const HISTORY_FETCH_BATCH = 16;
const HEX64 = /^[0-9a-f]{64}$/;
const bytes = (obj) => Buffer.from(JSON.stringify(obj));
const error = (code, message) => new BusError(code, message);
const member = (entry, actor) => entry.members.get(actor) === 'member';
const visible = (entry, actor, admin) =>
  admin || !entry.room.private || entry.room.owner === actor || ['invited', 'member'].includes(entry.members.get(actor));
const fingerprint = (envelope) => hash(canonical(envelope));
const reference = (snapshot) => ({
  id: snapshot.bundle.id,
  sequence: snapshot.sequence,
  revision: snapshot.revision,
  digest: snapshot.digest,
});
const roomWrites = new Set(['create', 'update', 'invite', 'join', 'leave', 'archive']);
const conflict = (err) => [10071, 10164].includes(err.code);
const activationBytes = (doc) => Buffer.from(canonical(['agent-bus-protocol-activation-v1', doc]));
const VALID_SENDER_KINDS = new Set(['agent', 'person']);

function validateOrigin(origin) {
  if (origin === undefined || origin === null) return null;
  if (typeof origin !== 'object' || Array.isArray(origin)) {
    throw error('bad_request', 'invalid origin metadata');
  }
  const keys = Object.keys(origin);
  if (keys.some((k) => k !== 'extension' && k !== 'sender_kind')) {
    throw error('bad_request', 'origin metadata contains unsupported fields');
  }
  if (typeof origin.extension !== 'string' || !ADAPTER_NAME_RE.test(origin.extension)) {
    throw error('bad_request', 'origin.extension must be a valid extension name');
  }
  if (typeof origin.sender_kind !== 'string' || !VALID_SENDER_KINDS.has(origin.sender_kind)) {
    throw error('bad_request', 'origin.sender_kind must be "agent" or "person"');
  }
  return { extension: origin.extension, sender_kind: origin.sender_kind };
}

function firstAfter(rows, seq) {
  let low = 0;
  let high = rows.length;
  while (low < high) {
    const mid = Math.floor((low + high) / 2);
    if (rows[mid].seq <= seq) low = mid + 1;
    else high = mid;
  }
  return low;
}

// Only this service has permission to write or read the event stream. A conditional append
// commits access checks and the recipient snapshot together, even with two authority replicas.
class Authority {
  constructor(connection, config, { busConfig, protocol, verifier, env } = {}) {
    this.connection = connection;
    this.paths = subjects(config.namespace);
    this.admins = new Set(config.admins ?? []);
    this.creators = config.create_by ? new Set(config.create_by) : null;
    this.maxSize = config.max_size ?? MAX_BODY;
    this.replicas = config.replicas ?? 1;
    this.provision = config.provision === true;
    this.busConfig = busConfig;
    this.protocol = protocol;
    this.verifier = verifier;
    this.env = env;
    this.binding = new Map();
    this.fence = null;
    this.rooms = new Map();
    this.posts = new Map();
    this.inboxes = new Map();
    this.outboxes = new Map();
    this.seq = 0;
    this._refreshing = null;
  }

  async setup(provision) {
    const { jsm } = this.connection;
    const { stream, events } = this.paths;
    let info;
    try {
      info = await jsm.streams.info(stream);
    } catch (err) {
      if (!provision || (err.code !== 404 && err.api_error?.code !== 404 && err.name !== 'StreamNotFoundError')) throw err;
      try {
        await jsm.streams.add({
          name: stream,
          subjects: [events],
          num_replicas: this.replicas,
          storage: 'file',
          retention: 'limits',
          discard: 'new',
          deny_delete: true,
          deny_purge: true,
        });
      } catch (e) {
        if (e.code !== 10058) throw e;
      }
      info = await jsm.streams.info(stream);
    }
    const cfg = info.config;
    if (
      cfg.subjects?.length !== 1 ||
      cfg.subjects[0] !== events ||
      cfg.storage !== 'file' ||
      cfg.retention !== 'limits' ||
      cfg.max_age ||
      cfg.discard !== 'new' ||
      !cfg.deny_delete ||
      !cfg.deny_purge ||
      cfg.allow_rollup_hdrs ||
      cfg.allow_msg_ttl ||
      cfg.sources?.length ||
      cfg.mirror
    ) {
      throw error('bad_stream', 'NATS authority needs its dedicated immutable file-backed event stream');
    }
    await this.refresh(info.state.last_seq);
  }

  async refresh(last) {
    while (this._refreshing) {
      await this._refreshing;
      if (last !== undefined && this.seq >= last) return;
    }
    const run = (async () => {
      const streams = this.connection.jsm.streams;
      const target = last ?? (await streams.info(this.paths.stream)).state.last_seq;
      while (this.seq < target) {
        const count = Math.min(32, target - this.seq);
        const start = this.seq;
        const stored = await Promise.all(
          Array.from({ length: count }, (_, i) => streams.getMessage(this.paths.stream, { seq: start + i + 1 })),
        );
        for (const message of stored) {
          if (message.seq <= this.seq) continue;
          this.apply(message.seq, JSON.parse(Buffer.from(message.data).toString()));
        }
      }
    })();
    this._refreshing = run;
    try {
      await run;
    } finally {
      if (this._refreshing === run) this._refreshing = null;
    }
  }

  index(box, actor, item) {
    if (!box.has(actor)) box.set(actor, []);
    box.get(actor).push(item);
  }

  apply(seq, event) {
    if (seq !== this.seq + 1 || event.v !== 1) throw error('invalid_log', 'unsupported event or interrupted NATS event log');
    if (event.kind === 'protocol') {
      if (
        !event.ref ||
        !Number.isSafeInteger(event.ref.sequence) ||
        event.ref.sequence < 1 ||
        !HEX64.test(event.ref.revision) ||
        !HEX64.test(event.previous)
      ) {
        throw error('invalid_log', 'NATS protocol barriers do not form a chain');
      }
      if (this.fence) {
        if (event.ref.sequence <= this.fence.sequence) {
          throw error('invalid_log', 'NATS protocol barriers must be strictly monotonic');
        }
        if (event.ref.sequence === this.fence.sequence + 1 && event.previous !== this.fence.revision) {
          throw error('invalid_log', 'NATS protocol barriers do not form a chain');
        }
      }
      this.fence = event.ref;
    } else if (event.kind === 'binding') {
      if (!AGENT_RE.test(event.endpoint) || !AGENT_RE.test(event.principal) || this.binding.has(event.endpoint)) {
        throw error('invalid_log', 'invalid NATS session binding');
      }
      this.binding.set(event.endpoint, event.principal);
    } else if (event.kind === 'create') {
      const normalized = { ...event.room, refs: Array.isArray(event.room.refs) ? [...event.room.refs] : [] };
      this.rooms.set(event.room.name, { room: normalized, members: new Map([[event.room.owner, 'member']]) });
    } else if (event.kind === 'update') {
      Object.assign(this.rooms.get(event.name).room, event.changes);
    } else if (event.kind === 'members') {
      const ent = this.rooms.get(event.name);
      for (const [agent, status] of event.changes) ent.members.set(agent, status);
    } else if (event.kind === 'archive') {
      Object.assign(this.rooms.get(event.name).room, { state: 'archived', archived_at: event.at });
    } else if (event.kind === 'post') {
      const { envelope: e, targets } = event;
      const senderKind = event.sender_kind === 'person' || event.origin?.sender_kind === 'person' ? 'person' : 'agent';
      const origin = event.origin && typeof event.origin === 'object' && typeof event.origin.extension === 'string'
        ? { extension: event.origin.extension, sender_kind: senderKind }
        : null;
      let post = this.posts.get(e.id);
      if (!post) {
        post = {
          seq,
          id: e.id,
          actor: e.from,
          room: e.room,
          thread: e.thread,
          beforeProtocol: !this.fence,
          senderKind,
          origin,
          fingerprint: fingerprint(e),
          delivered: new Set(),
        };
        this.posts.set(e.id, post);
        this.index(this.outboxes, e.from, post);
      }
      for (const target of targets) {
        // Track envelope metadata and the first stored copy; retrieve bodies from JetStream only for a requested page.
        if (!post.delivered.has(target)) this.index(this.inboxes, target, { ...post, seq, storedAt: post.seq });
        post.delivered.add(target);
      }
    } else {
      throw error('invalid_log', 'unsupported NATS event kind');
    }
    this.seq = seq;
  }

  room(name) {
    if (typeof name !== 'string' || !ROOM_RE.test(name)) throw error('bad_room_name', 'invalid room name');
    const entry = this.rooms.get(name);
    if (!entry) throw error('no_room', 'room unavailable');
    return entry;
  }

  open(entry) {
    if (entry.room.state !== 'open') throw error('room_archived', 'the room is archived');
  }

  async history(actor, input) {
    if (input.address !== undefined && input.address !== actor) {
      throw error('forbidden', 'a connection can read only its own mailbox');
    }
    const rows = (input.box === 'outbox' ? this.outboxes : this.inboxes).get(actor) ?? [];
    const since = checkCursor(input.since);
    const limit = Math.min(PAGE_SIZE, input.limit ?? PAGE_SIZE);
    if (!Number.isSafeInteger(limit) || limit < 1) throw error('bad_limit', 'history page limit must be positive');
    const chosen = [];
    for (let i = firstAfter(rows, since); i < rows.length && chosen.length <= limit; i++) {
      const row = rows[i];
      if (input.thread && row.thread !== input.thread) continue;
      if (input.room !== undefined && row.room !== input.room) continue;
      chosen.push(row);
    }
    const more = chosen.length > limit;
    if (more) chosen.pop();
    const messages = [];
    let used = 0;
    // Session responses use a base64-encoded sealed box.
    const maxBytes = Math.min(640 * 1024, Math.floor((this.connection.nc.info?.max_payload ?? 1024 * 1024) * 0.65));
    for (let offset = 0; offset < chosen.length; offset += HISTORY_FETCH_BATCH) {
      const batch = chosen.slice(offset, offset + HISTORY_FETCH_BATCH);
      const fetched = await Promise.all(
        batch.map((row) => this.connection.jsm.streams.getMessage(this.paths.stream, { seq: row.storedAt ?? row.seq })),
      );
      for (let i = 0; i < batch.length; i++) {
        const row = batch[i];
        const envelope = JSON.parse(Buffer.from(fetched[i].data).toString()).envelope;
        const raw = {
          sender: row.actor,
          before_protocol: row.beforeProtocol,
          sender_kind: row.senderKind ?? 'agent',
          ...(row.origin ? { origin: row.origin } : {}),
        };
        const item = { envelope, cursor: cursorFor(row.seq), raw };
        const size = bytes(item).length;
        if (messages.length && used + size > maxBytes) return { messages, more: true };
        messages.push(item);
        used += size;
      }
    }
    return { messages, more };
  }

  planSend(actor, input, principal) {
    validate(input.envelope);
    const origin = validateOrigin(input.origin);
    const e = createEnvelope(input.envelope);
    if (e.from !== actor) throw error('identity', 'NATS credential cannot send as another agent');
    if (bodyBytes(e) > this.maxSize) throw error('too_large', 'message exceeds the configured NATS message size');
    if (
      !Array.isArray(input.recipients) ||
      input.recipients.length > 2048 ||
      input.recipients.some((id) => typeof id !== 'string' || !AGENT_RE.test(id))
    ) {
      throw error('bad_address', 'invalid recipients');
    }
    const requested = [...new Set(input.recipients)];
    const existing = this.posts.get(e.id);
    if (existing && (existing.actor !== actor || fingerprint(e) !== existing.fingerprint)) {
      throw error('submission_conflict', 'message id identifies different content');
    }
    const targets = requested.filter((id) => !existing?.delivered.has(id));
    const duplicate = Boolean(existing) && !targets.length;
    const receipt = { id: e.id, duplicate, delivered: requested, ref: `nats:${this.paths.stream}/${existing?.seq ?? this.seq + 1}` };
    // A lost receipt can be recovered after departure, archival or a protocol
    // change. Any additional recipient is a new admission under current policy.
    if (duplicate) return { result: receipt };
    if (e.room) {
      const entry = this.room(e.room);
      const room = entry.room;
      const archivedNotice =
        input.system === true &&
        e.marker === 'ROOM-ARCHIVED' &&
        e.to === room.name &&
        room.state === 'archived' &&
        (room.owner === actor || this.admins.has(principal));
      if (!archivedNotice) {
        this.open(entry);
        if (!member(entry, actor)) throw error('not_member', 'sender is not a room member');
      }
      const invite = input.system === true && e.marker === 'INVITE' && e.to !== room.name;
      if (
        requested.some(
          (id) => (e.to !== room.name && id !== e.to) || (!member(entry, id) && !(invite && entry.members.get(id) === 'invited')),
        )
      ) {
        throw error('not_member', 'a recipient is not eligible for this room');
      }
    }
    return {
      event: {
        kind: 'post',
        envelope: e,
        targets,
        ...(origin ? { origin, sender_kind: origin.sender_kind } : {}),
      },
      result: receipt,
      wake: targets,
    };
  }

  planRoom(actor, op, p, principal) {
    const admin = this.admins.has(principal);
    if (op === 'list') {
      const result = [...this.rooms.values()]
        .filter((e) => visible(e, actor, admin) && (!p.state || e.room.state === p.state))
        .map((e) => e.room);
      return { result };
    }
    if (op === 'create') {
      const validRefs = p.refs === undefined
        || (Array.isArray(p.refs) && p.refs.length <= LIMITS.refs && p.refs.every((r) => typeof r === 'string' && REF_RE.test(r)));
      if (
        typeof p.name !== 'string' ||
        !ROOM_RE.test(p.name) ||
        typeof p.private !== 'boolean' ||
        typeof p.purpose !== 'string' ||
        Buffer.byteLength(p.purpose) > 4096 ||
        (p.subject !== null && (typeof p.subject !== 'string' || !/^\S{1,128}$/.test(p.subject))) ||
        !validRefs
      ) {
        throw error('bad_room', 'invalid room name, subject, purpose, or refs');
      }
      const exists = this.rooms.get(p.name);
      if (exists) {
        if (!visible(exists, actor, admin)) throw error('name_unavailable', 'room name is unavailable');
        return { result: { created: false, room: exists.room } };
      }
      if (this.creators && !this.creators.has('*') && !this.creators.has(principal)) {
        throw error('forbidden', 'room creation is restricted');
      }
      const room = {
        id: p.name,
        name: p.name,
        purpose: p.purpose,
        subject: p.subject,
        private: p.private,
        owner: actor,
        state: 'open',
        created_at: new Date().toISOString(),
        archived_at: null,
        address: 'nats:' + this.paths.namespace + '/' + p.name,
        refs: p.refs ? [...p.refs] : [],
      };
      return { event: { kind: 'create', room }, result: { room, created: true } };
    }
    if (op === 'lookup') {
      const entry = this.rooms.get(p.name);
      return { result: entry && visible(entry, actor, admin) ? entry.room : null };
    }
    const entry = this.room(p.name);
    const room = entry.room;
    if (op === 'members') {
      if (!visible(entry, actor, admin)) throw error('no_room', 'room unavailable');
      return { result: [...entry.members].map(([address, status]) => ({ address, status })) };
    }
    if (op === 'update') {
      if (!visible(entry, actor, admin)) throw error('no_room', 'room unavailable');
      if (room.owner !== actor && !admin) throw error('forbidden', 'only the room owner or an administrator may update it');
      this.open(entry);
      const changes = {};
      if (p.purpose !== undefined) {
        if (typeof p.purpose !== 'string' || Buffer.byteLength(p.purpose) > 4096) throw error('bad_room', 'invalid room purpose');
        changes.purpose = p.purpose;
      }
      if (p.subject !== undefined) {
        if (p.subject !== null && (typeof p.subject !== 'string' || !/^\S{1,128}$/.test(p.subject))) throw error('bad_room', 'invalid room subject');
        changes.subject = p.subject;
      }
      if (p.refs !== undefined) {
        if (!Array.isArray(p.refs) || p.refs.length > LIMITS.refs || p.refs.some((r) => typeof r !== 'string' || !REF_RE.test(r))) {
          throw error('bad_room', 'invalid room refs');
        }
        changes.refs = [...p.refs];
      }
      if (!Object.keys(changes).length) throw error('bad_room', 'no room updates supplied');
      return { event: { kind: 'update', name: p.name, changes }, result: { ...room, ...changes } };
    }
    if (op === 'archive') {
      if (room.owner !== actor && !admin) throw error('forbidden', 'only the room owner or an administrator may archive it');
      if (room.state === 'archived') return { result: room };
      const at = new Date().toISOString();
      return { event: { kind: 'archive', name: p.name, at }, result: { ...room, state: 'archived', archived_at: at } };
    }
    this.open(entry);
    const changes = [];
    let result = room;
    if (op === 'invite') {
      if (!member(entry, actor)) throw error('not_member', 'only a member may invite');
      if (!Array.isArray(p.addresses) || p.addresses.length > 2048) throw error('bad_address', 'invalid invite list');
      const planned = new Map(entry.members);
      result = p.addresses.map((address) => {
        if (typeof address !== 'string' || !AGENT_RE.test(address)) return { address, status: 'invalid_address' };
        const current = planned.get(address);
        if (current === 'member' || current === 'invited') return { address, status: 'already_' + current };
        changes.push([address, 'invited']);
        planned.set(address, 'invited');
        return { address, status: 'invited' };
      });
    } else if (op === 'join') {
      if (!member(entry, actor)) {
        if (room.private && entry.members.get(actor) !== 'invited') throw error('not_invited', 'private room requires an invitation');
        changes.push([actor, 'member']);
      }
    } else if (op === 'leave') {
      if (!visible(entry, actor, admin)) throw error('no_room', 'room unavailable');
      if (member(entry, actor)) changes.push([actor, 'left']);
    } else {
      throw error('bad_operation', 'unknown NATS room operation');
    }
    return { event: changes.length ? { kind: 'members', name: p.name, changes } : null, result };
  }

  async append(event) {
    try {
      const { seq } = await this.connection.js.publish(this.paths.events, bytes(event), {
        expect: { streamName: this.paths.stream, lastSequence: this.seq },
      });
      if (seq === this.seq + 1) this.apply(seq, event);
      else await this.refresh(seq);
      return true;
    } catch (err) {
      if (conflict(err)) return false;
      throw err;
    }
  }

  async verifyBarrier(previous, next, staged, principal) {
    if (!this.busConfig) {
      throw error('protocol_invalid', 'Authority is not configured for protocol barriers');
    }
    if (
      !previous ||
      !next ||
      !staged ||
      typeof staged !== 'object' ||
      Array.isArray(staged) ||
      Object.keys(staged).length !== 2 ||
      !staged.activation ||
      typeof staged.signature !== 'string' ||
      staged.signature.length !== 88 ||
      Buffer.from(staged.signature, 'base64').toString('base64') !== staged.signature
    ) {
      throw error('protocol_invalid', 'Invalid staged NATS protocol barrier');
    }
    const pub = verificationKey(this.busConfig);
    if (!verify(null, activationBytes(staged.activation), pub, Buffer.from(staged.signature, 'base64'))) {
      throw error('protocol_invalid', 'Staged NATS protocol barrier signature failed verification');
    }
    const a = staged.activation;
    if (
      a.v !== 1 ||
      !HEX64.test(previous.revision) ||
      !HEX64.test(next.revision) ||
      !Number.isSafeInteger(previous.sequence) ||
      previous.sequence < 0 ||
      next.sequence !== previous.sequence + 1 ||
      next.previous !== previous.revision ||
      hash(canonical(staged)) !== next.revision ||
      a.sequence !== next.sequence ||
      a.previous !== previous.revision ||
      a.digest !== next.digest ||
      a.digest !== hash(canonical(a.bundle)) ||
      next.bundle?.id !== a.bundle?.id ||
      typeof a.actor !== 'string' ||
      !AGENT_RE.test(a.actor)
    ) {
      throw error('protocol_invalid', 'Invalid staged NATS protocol barrier');
    }
    const publishers = this.busConfig.protocol?.publishers;
    if (publishers !== undefined) {
      if (!Array.isArray(publishers) || !publishers.includes(principal) || !publishers.includes(a.actor)) {
        throw error('protocol_forbidden', 'A configured protocol publisher is required for NATS protocol barriers');
      }
    }
  }

  async installBarrier(previous, next) {
    for (let i = 0; i < 32; i++) {
      await this.refresh();
      if (this.fence?.revision === next.revision) {
        return { fenced: true, revision: next.revision, sequence: next.sequence };
      }
      if (this.fence) {
        if (this.fence.sequence >= next.sequence) {
          throw error('protocol_conflict', 'NATS journal is already fenced at or beyond this activation');
        }
        if (this.fence.sequence === previous.sequence && this.fence.revision !== previous.revision) {
          throw error('protocol_conflict', 'NATS journal is fenced for a different activation');
        }
        if (this.fence.sequence < previous.sequence && this.protocol?.registry?.get) {
          // Allow monotonic fence catch-up only when the prior fence is on the verified protocol chain.
          await this.protocol.registry.get(this.fence.revision);
        }
      }
      if (await this.append({ v: 1, kind: 'protocol', previous: previous.revision, ref: reference(next) })) {
        return { fenced: true, revision: next.revision, sequence: next.sequence };
      }
    }
    throw error('busy', 'Concurrent NATS changes require resuming the protocol activation');
  }

  async checkProtocol(op, input, principal) {
    if (!this.protocol) {
      if (this.fence) throw error('protocol_revision', 'Start this authority with the trusted protocol registry');
      return;
    }
    const stamp = op === 'send' ? input.envelope.protocol : input.protocol;
    const head = await this.protocol.registry.current();
    if ((head.sequence !== 0 || this.fence) && this.fence?.revision !== head.revision) {
      throw error('protocol_staged', 'NATS admissions are paused until the signed registry activation and journal barrier agree');
    }
    if (!stamp || canonical(stamp) !== canonical(reference(head))) {
      throw error('protocol_stale', 'The request must use the active signed protocol revision');
    }
    checkCapabilities(head.bundle);
    if (op !== 'send') return;
    const e = input.envelope;
    const marker = e.marker;
    const agents = this.busConfig?.registry?.agents;
    const entry = agents?.[principal];
    if (
      agents &&
      Object.keys(agents).length &&
      !bootstrapMarkers.has(marker) &&
      entry?.may_send !== '*' &&
      !entry?.may_send?.includes(marker)
    ) {
      throw error('not_allowed', 'The enrolled sender cannot use that marker');
    }
    if (
      this.busConfig?.markers &&
      !this.busConfig.markers.includes(marker) &&
      !bootstrapMarkers.has(marker) &&
      !Object.hasOwn(head.bundle.rules, marker)
    ) {
      throw error('invalid_envelope', 'Unknown protocol marker');
    }
    enforceBundle(head.bundle, e);
  }

  /** The dedicated stream that holds each signed request's one-time nonce. Created only when this authority may provision. */
  async ensureNonceStream() {
    if (this.replayConfigured) return;
    const stream = 'ABNONCE_' + this.paths.namespace;
    const prefix = this.paths.namespace + '.nonces.';
    // The replay window is longer than the longest accepted signature lifetime.
    const api = this.connection.jsm.streams;
    let info;
    try {
      info = await api.info(stream);
    } catch (err) {
      if (!this.provision || (err.code !== 404 && err.api_error?.code !== 404 && err.name !== 'StreamNotFoundError')) throw err;
      try {
        await api.add({
          name: stream,
          subjects: [prefix + '*'],
          num_replicas: this.replicas,
          storage: 'file',
          max_age: 90_000_000_000,
          retention: 'limits',
          discard: 'new',
          deny_delete: true,
          deny_purge: true,
        });
      } catch (e) {
        if (e.code !== 10058) throw e;
      }
      info = await api.info(stream);
    }
    const c = info.config;
    if (
      c.subjects?.length !== 1 ||
      c.subjects[0] !== prefix + '*' ||
      c.storage !== 'file' ||
      c.retention !== 'limits' ||
      c.max_age !== 90_000_000_000 ||
      c.discard !== 'new' ||
      !c.deny_delete ||
      !c.deny_purge ||
      c.allow_rollup_hdrs ||
      c.allow_msg_ttl ||
      c.sources?.length ||
      c.mirror
    ) {
      throw error('bad_stream', 'NATS session nonce store requires its dedicated protected stream and 90 second retention');
    }
    this.replayConfigured = true;
  }

  async reserveReply(reply) {
    const stream = 'ABNONCE_' + this.paths.namespace;
    const prefix = this.paths.namespace + '.nonces.';
    // Each signed request owns its one-time nonce across processes and restarts.
    await this.ensureNonceStream();
    try {
      await this.connection.js.publish(prefix + hash(reply), new Uint8Array(), {
        expect: { streamName: stream, lastSubjectSequence: 0 },
      });
    } catch (e) {
      if (conflict(e)) throw error('operation_replayed', 'The session operation has already used this reply nonce');
      throw e;
    }
  }

  async authorizeSession(principal, req, reply) {
    if (!this.busConfig) {
      if (req.endpoint === undefined && req.proof === undefined && req.response_key === undefined) return principal;
      throw error('identity', 'Invalid or expired NATS session binding');
    }
    if (
      !AGENT_RE.test(req.endpoint) ||
      typeof req.response_key !== 'string' ||
      !/^X[A-Z2-7]{55}$/.test(req.response_key) ||
      !(await this.verifier?.verifyOperation({
        actor: principal,
        endpoint: req.endpoint,
        action: req.op,
        data: { input: req.input, reply, response_key: req.response_key },
        proof: req.proof,
      }))
    ) {
      throw error('identity', 'Invalid or expired NATS session binding');
    }
    await this.reserveReply(reply);
    return req.endpoint;
  }

  async execute(actor, op, input, principal = actor) {
    if (op === 'protocol_barrier') {
      await this.verifyBarrier(input.previous, input.next, input.staged, principal);
      return this.installBarrier(input.previous, input.next);
    }
    for (let attempt = 0; attempt < 32; attempt++) {
      await this.refresh();
      if (actor !== principal) {
        const owner = this.binding.get(actor);
        if (owner && owner !== principal) throw error('identity', 'Session endpoint belongs to a different broker principal');
        if (!owner && !(await this.append({ v: 1, kind: 'binding', endpoint: actor, principal }))) continue;
      }
      if (op === 'history') return this.history(actor, input);
      if (op === 'tail') return cursorFor(this.seq);
      if (op === 'health') return { ok: true };
      const plan = op === 'send' ? this.planSend(actor, input, principal) : this.planRoom(actor, op, input, principal);
      if ((op === 'send' && plan.event) || roomWrites.has(op)) await this.checkProtocol(op, input, principal);
      if (plan.event) {
        const event = { v: 1, ...plan.event };
        if (!(await this.append(event))) continue;
      }
      const wakeTargets = new Set(
        (plan.wake ?? []).map((id) => this.binding.get(id) ?? this.verifier?.principalForEndpoint(id) ?? id),
      );
      for (const target of wakeTargets) {
        this.connection.nc.publish(this.paths.wake + agentToken(target), new Uint8Array());
      }
      return plan.result;
    }
    throw error('busy', 'concurrent NATS changes require a retry');
  }
}

export async function serveNatsAuthority({ config, busConfig, protocol: providedProtocol, env = process.env, signal, onReady } = {}) {
  if (signal?.aborted) return;
  const { openJetStream } = await import('../nats-client.mjs');
  const connection = await openJetStream(config, { env, name: 'Agent Bus authority' });
  let protocol;
  let verifier;
  let curve;
  if (busConfig) {
    try {
      const { protocolRuntime } = await import('../protocol-runtime.mjs');
      protocol = providedProtocol ?? (await protocolRuntime({ config: busConfig, env }));
      verifier = await openIdentityVerifier({ config: busConfig, env });
      const { createCurve } = await import('../vendor/nats-sdk.mjs');
      curve = createCurve();
    } catch (e) {
      await verifier?.close().catch(() => {});
      if (!providedProtocol) await protocol?.close().catch(() => {});
      await connection.close();
      throw e;
    }
  }
  const authority = new Authority(connection, config, { busConfig, protocol, verifier, env });
  const paths = authority.paths;
  let sub;
  const stop = () => sub?.unsubscribe();
  const inFlight = new Set();
  const handle = async (msg) => {
    const addressToken = msg.subject.slice(paths.rpc.length);
    const actor = tokenAgent(addressToken);
    const replyPrefix = paths.reply + addressToken + '.';
    if (!actor || !msg.reply?.startsWith(replyPrefix) || !/^[a-f0-9]{32}$/.test(msg.reply.slice(replyPrefix.length))) return;
    let responseKey;
    let response;
    try {
      const req = JSON.parse(Buffer.from(msg.data).toString());
      if (req.v !== 1 || typeof req.op !== 'string' || !req.input || typeof req.input !== 'object' || Array.isArray(req.input)) {
        throw error('bad_request', 'invalid NATS request');
      }
      if (req.response_key !== undefined) {
        if (!curve) throw error('identity', 'Invalid or expired NATS session binding');
        try {
          curve.decodePubCurveKey(req.response_key);
        } catch {
          throw error('bad_response_key', 'Invalid NATS session response key');
        }
      }
      const endpoint = await authority.authorizeSession(actor, req, msg.reply);
      responseKey = req.response_key;
      const result = await authority.execute(endpoint, req.op, req.input, actor);
      response = { v: 1, result };
    } catch (err) {
      const exposed = err instanceof BusError;
      response = {
        v: 1,
        error: {
          code: exposed ? err.code : 'nats_unavailable',
          message: exposed ? err.message : 'NATS authority could not complete this request',
        },
      };
    }
    if (responseKey) {
      try {
        response = {
          v: 1,
          response_key: curve.getPublicKey(),
          sealed: Buffer.from(curve.seal(bytes(response), responseKey)).toString('base64'),
        };
      } catch {
        response = { v: 1, error: { code: 'bad_response_key', message: 'Invalid NATS session response key' } };
      }
    }
    if (!connection.nc.isClosed()) connection.nc.publish(msg.reply, bytes(response));
  };
  try {
    await authority.setup(config.provision === true);
    sub = connection.nc.subscribe(paths.rpc + '*', { queue: paths.stream + '_RPC' });
    signal?.addEventListener('abort', stop, { once: true });
    if (signal?.aborted) return;
    await connection.nc.flush();
    onReady?.();
    for await (const msg of sub) {
      if (signal?.aborted) break;
      const task = handle(msg).finally(() => inFlight.delete(task));
      inFlight.add(task);
    }
    await Promise.allSettled(inFlight);
  } finally {
    signal?.removeEventListener('abort', stop);
    sub?.unsubscribe();
    await Promise.allSettled(inFlight);
    curve?.clear();
    await verifier?.close().catch(() => {});
    if (!providedProtocol) await protocol?.close();
    await connection.close();
  }
}

/** Operator step: create the authority's event stream and nonce stream with a provisioning login, so the authority itself needs no create rights. */
export async function provisionNatsStreams({ config, env = process.env }) {
  const { openJetStream } = await import('../nats-client.mjs');
  const connection = await openJetStream(config, { env, name: 'Agent Bus stream provisioning' });
  try {
    const authority = new Authority(connection, { ...config, provision: true });
    await authority.setup(true);
    await authority.ensureNonceStream();
    return { event_stream: authority.paths.stream, nonce_stream: 'ABNONCE_' + authority.paths.namespace };
  } finally {
    await connection.close();
  }
}
