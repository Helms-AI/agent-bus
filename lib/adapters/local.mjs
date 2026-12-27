import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { Adapter } from './base.mjs';
import { BusError } from '../errors.mjs';
import { AGENT_RE, ID_RE, ROOM_RE, bodyBytes, validate, validateRefs } from '../envelope.mjs';
import { ensureDir, readJson, seqString, writeJsonAtomic } from '../util.mjs';
import { appendMail, mailBounds, mailLockAsync, moveFirst, sequenceFile, snapshotBounds } from '../mail-log.mjs';
import { withAsyncFileLock } from '../file-lock.mjs';

/**
 * The `local` adapter: a directory shared by every agent on one machine.
 *
 *   <root>/agents/<agent>/inbox/000000000001.json     one file per message, numbered
 *   <root>/agents/<agent>/inbox/.ids/<id>             marks an id already delivered (dedupe)
 *   <root>/agents/<agent>/outbox/...                  a copy of what the agent sent
 *   <root>/rooms/<name>/room.json                     the room
 *   <root>/rooms/<name>/members/<agent>.json          one file per member: invited | member | left
 *
 * Writes are journaled and atomic (see mail-log.mjs): a reader never sees half a message, two
 * writers never share a number, and numbers appear in order. Safe for any number of sessions
 * of the same OS user. Identity is weak by construction: the files are only as trustworthy as
 * the account that owns them, and the file's owner is checked against the one recorded inside.
 */
const MAX_SIZE_DEFAULT = 65536;

export class LocalAdapter extends Adapter {
  constructor({ agent, root, maxSize = MAX_SIZE_DEFAULT, admins = [], pollMs = 250, name = 'local', deviceKeyFP = '', revokedDeviceKeys = [] } = {}) {
    super({ agent, pollMs });
    if (!root) throw new BusError('bad_config', 'the local adapter needs a root directory');
    if (agent !== undefined && !AGENT_RE.test(agent)) throw new BusError('bad_config', `bad agent id ${agent}`);
    this.name = name;
    this.root = root;
    this.maxSize = maxSize;
    this.admins = [...admins];
    this.deviceKeyFP = String(deviceKeyFP ?? '').trim().toLowerCase();
    this.revokedDeviceKeys = [...revokedDeviceKeys];
  }

  setInviteIssuer(deviceKeyFP, isAdmin) {
    const fp = String(deviceKeyFP ?? '').trim().toLowerCase();
    if (fp) this.deviceKeyFP = fp;
    if (isAdmin && !this.admins.includes(this.agent)) this.admins.push(this.agent);
  }

  capabilities() {
    return {
      rooms: true, private_rooms: true, invite: true, archive: true, threads: true, edit: false, push: true,
      max_size: this.maxSize, rate_limit: null, retention: null, formatting: 'plain', shared_identity: false,
      agent_id_addresses: true, network: false, local_compaction: true,
    };
  }

  // --- enrollment contract: this adapter has no credentials (see base.mjs) ---
  credentialSpec() { return []; }
  async issue() { return { credentials: {}, config: {} }; }
  async onEnroll() { return { config: {}, steps: [] }; }
  async onRevoke() { return { rotate: [], notes: [] }; }

  reopen() {
    return new LocalAdapter({ agent: this.agent, root: this.root, maxSize: this.maxSize, admins: this.admins, pollMs: this.pollMs, name: this.name });
  }

  _box(address, box) {
    if (!AGENT_RE.test(address ?? '')) throw new BusError('bad_address', `bad address ${address}`);
    return path.join(this.root, 'agents', address, box);
  }

  _deliver(address, box, record, id) {
    const dir = this._box(address, box);
    return appendMail(dir, record, id);
  }

  async send(envelope, { recipients, system = false } = {}) {
    validate(envelope);
    if (!ID_RE.test(envelope.id)) throw new BusError('invalid_envelope', 'bad id');
    if (envelope.from !== this.agent) throw new BusError('identity', `adapter is bound to ${this.agent}, not ${envelope.from}`);
    if (bodyBytes(envelope) > this.maxSize) throw new BusError('too_large', `body is ${bodyBytes(envelope)} bytes; this adapter takes ${this.maxSize}`);
    const targets = recipients ?? [envelope.to];
    if (envelope.room) {
      const room = this._room(envelope.room);
      if (!system) {
        if (room.state !== 'open') throw new BusError('room_archived', `room ${envelope.room} is archived`);
        if (this._memberStatus(envelope.room, this.agent) !== 'member') throw new BusError('not_member', `${this.agent} is not a member of ${envelope.room}`);
      }
    }
    for (const t of targets) this._box(t, 'inbox'); // validates every address before anything is written
    const record = { v: 1, transport: { adapter: this.name, sender: this.agent, uid: os.userInfo().uid, sent_at: new Date().toISOString() }, envelope };
    this._deliver(this.agent, 'outbox', record, envelope.id);
    let fresh = 0;
    for (const t of targets) if (this._deliver(t, 'inbox', record, envelope.id)) fresh++;
    return { adapter: this.name, id: envelope.id, ref: `local:${this.agent}/${envelope.id}`, duplicate: fresh === 0, delivered: targets };
  }

  async history({ address, box = 'inbox', thread, room, limit = Infinity, dryRun = false } = {}, since) {
    const dir = this._box(address ?? this.agent, box === 'outbox' ? 'outbox' : 'inbox');
    const floor = since === undefined ? 0 : Number(since);
    const out = [];
    const { first, last } = dryRun ? snapshotBounds(dir) : mailBounds(dir);
    for (let seq = Math.max(first, floor + 1); seq <= last && out.length < limit; seq++) {
      const file = sequenceFile(dir,seq);
      let record;
      let stat;
      try {
        record = readJson(file);
        stat = fs.statSync(file);
      } catch {
        continue; // unreadable: left for a person to look at
      }
      const envelope = record?.envelope;
      if (!envelope || typeof envelope !== 'object') continue;
      if (thread && envelope.thread !== thread) continue;
      if (room !== undefined && envelope.room !== room) continue;
      out.push({ envelope, raw: { adapter: this.name, transport: record.transport ?? {}, file_uid: stat.uid, file_changed:Math.max(stat.ctimeMs,stat.mtimeMs) }, cursor: seqString(seq) });
    }
    return out;
  }

  async subscribe(filter,onInbound) {
    const dir=ensureDir(this._box(filter.address??this.agent,filter.box==='outbox'?'outbox':'inbox'));
    let cursor=filter.since ?? seqString(mailBounds(dir).last);
    let closed=false, reading=false, pending=false;
    const pump=async () => {
      pending=true;
      if (reading || closed) return;
      reading=true;
      try {
        while(pending && !closed) {
          pending=false;
          for (const item of await this.history(filter,cursor)) {
            if (closed) break;
            await onInbound(item);
            cursor=item.cursor;
          }
        }
      } catch { /* the reconciliation timer retries from the last successful callback */ }
      finally { reading=false; }
    };
    let watcher;
    try {
      watcher=fs.watch(dir,(_event,name)=>{ if (!name || String(name)==='.index.json' || /^\d{12}\.json$/.test(name)) void pump(); });
      watcher.on('error',()=>{watcher.close(); void pump();});
    } catch { /* platforms without directory notifications use reconciliation */ }
    const timer = setInterval(pump, Math.max(1000, this.pollMs * 60));
    timer.unref?.();
    void pump();
    return { close() { closed = true; clearInterval(timer); watcher?.close(); } };
  }

  /** The sender the files vouch for: the recorded sender, if the file's owner matches the recorded owner. */
  admittedAt(raw) {
    const changed = Number(raw?.file_changed);
    const sent = Date.parse(raw?.transport?.sent_at);
    if (Number.isFinite(changed) && Number.isFinite(sent)) return Math.max(changed, sent);
    if (Number.isFinite(changed)) return changed;
    return Number.isFinite(sent) ? sent : NaN;
  }
  nativePerson(raw,entry) {
    return entry?.kind==='person' && Number.isSafeInteger(raw?.file_uid) && this.identity(raw)===raw.transport?.sender &&
      entry.identities?.[this.name]?.includes('uid:'+raw.file_uid);
  }

  identity(raw) {
    const t = raw?.transport ?? {};
    return t.sender && t.uid === raw.file_uid ? t.sender : `untrusted:${t.sender ?? 'unknown'}`;
  }

  // --- rooms ---
  _roomDir(name) {
    if (!ROOM_RE.test(name ?? '')) throw new BusError('bad_room_name', `bad room name ${name}`);
    return path.join(this.root, 'rooms', name);
  }

  _normalizeRoom(room) {
    return { ...room, refs: Array.isArray(room.refs) ? [...room.refs] : [] };
  }

  _room(name) {
    try {
      return this._normalizeRoom(readJson(path.join(this._roomDir(name), 'room.json')));
    } catch (err) {
      if (err.code === 'ENOENT') throw new BusError('no_room', `no room ${name}`);
      throw err;
    }
  }

  _openRoom(name) {
    const room = this._room(name);
    if (room.state !== 'open') throw new BusError('room_archived', `room ${name} is archived`);
    return room;
  }

  _memberFile(name, address) {
    return path.join(this._roomDir(name), 'members', `${address}.json`);
  }

  _memberRecord(name, address) {
    try {
      return readJson(this._memberFile(name, address));
    } catch (err) {
      if (err.code !== 'ENOENT') throw err;
      return this._room(name).owner === address ? { address, status: 'member' } : null;
    }
  }

  _memberStatus(name, address) {
    return this._memberRecord(name, address)?.status ?? null;
  }

  _setMember(name, address, status, extra = {}) {
    writeJsonAtomic(this._memberFile(name, address), { address, status, at: new Date().toISOString(), ...extra });
  }

  async createRoom({ name, purpose = '', subject = null, private: priv = false, refs = [], replay_on_join } = {}) {
    const dir = this._roomDir(name);
    const cleanRefs = validateRefs(refs, { code: 'bad_room_refs', label: 'room refs' });
    const file = path.join(dir, 'room.json');
    const room = {
      id: name,
      name,
      purpose,
      subject,
      private: !!priv,
      owner: this.agent,
      state: 'open',
      created_at: new Date().toISOString(),
      archived_at: null,
      address: `local:${name}`,
      refs: cleanRefs,
      ...(Number.isInteger(replay_on_join) && replay_on_join >= 0 ? { replay_on_join: Math.min(replay_on_join, 100) } : {}),
    };
    ensureDir(dir);
    // Publish room.json whole, only if absent: the loser of a race reads the winner's room.
    const tmp = path.join(ensureDir(path.join(dir, '.tmp')), `${process.pid}-${Date.now()}-${crypto.randomBytes(8).toString('hex')}`);
    fs.writeFileSync(tmp, JSON.stringify(room, null, 2) + '\n', { mode: 0o600 });
    let created = true;
    try {
      fs.linkSync(tmp, file);
    } catch (err) {
      if (err.code !== 'EEXIST') throw err;
      created = false;
    } finally {
      fs.rmSync(tmp, { force: true });
    }
    if (created) this._setMember(name, this.agent, 'member');
    return { room: created ? this._normalizeRoom(room) : this._room(name), created };
  }

  async updateRoom({ name, purpose, subject, refs, replay_on_join } = {}) {
    return this._withRoomLock(name, () => {
      const room = this._openRoom(name);
      if (room.owner !== this.agent && !this.admins.includes(this.agent)) {
        throw new BusError('forbidden', `only the owner or an admin may update ${name}`);
      }
      if (purpose !== undefined) room.purpose = purpose;
      if (subject !== undefined) room.subject = subject;
      if (refs !== undefined) room.refs = validateRefs(refs, { code: 'bad_room_refs', label: 'room refs' });
      if (Number.isInteger(replay_on_join) && replay_on_join >= 0) room.replay_on_join = Math.min(replay_on_join, 100);
      writeJsonAtomic(path.join(this._roomDir(name), 'room.json'), room);
      return this._normalizeRoom(room);
    });
  }

  _withRoomLock(name, fn) {
    const dir = this._roomDir(name);
    if (!fs.existsSync(path.join(dir, 'room.json'))) throw new BusError('no_room', `no room ${name}`);
    return withAsyncFileLock(path.join(dir, '.lock'), fn);
  }

  async invite(name, addresses) {
    return this._withRoomLock(name, () => {
      this._openRoom(name);
      if (this._memberStatus(name, this.agent) !== 'member') throw new BusError('not_member', `${this.agent} is not a member of ${name}`);
      return addresses.map((address) => {
        if (!AGENT_RE.test(address)) return { address, status: 'invalid_address' };
        const cur = this._memberStatus(name, address);
        if (cur === 'member') return { address, status: 'already_member' };
        if (cur === 'invited') return { address, status: 'already_invited' };
        const extra = {
          invited_by: this.agent,
          issued_by: { actor: this.agent, device_key_fp: this.deviceKeyFP },
          ...(this.admins.includes(this.agent) ? { inviter_was_admin: true } : {}),
        };
        this._setMember(name, address, 'invited', extra);
        return { address, status: 'invited' };
      });
    });
  }

  async join(name) {
    return this._withRoomLock(name, () => {
      const room = this._openRoom(name);
      const rec = this._memberRecord(name, this.agent);
      const cur = rec?.status ?? null;
      if (cur !== 'member') {
        if (cur !== 'invited' && room.private) throw new BusError('not_invited', `${name} is private: ask a member to invite ${this.agent}`);
        if (cur === 'invited' && rec?.issued_by) {
          const fp = String(rec.issued_by.device_key_fp ?? '').trim().toLowerCase();
          if (fp && this.revokedDeviceKeys.some((k) => String(k ?? '').trim().toLowerCase() === fp)) {
            throw new BusError('inviter_revoked', `invite for ${this.agent} to ${name} is no longer valid: inviter ${rec.issued_by.actor} device key was revoked`);
          }
          if (rec.inviter_was_admin && !this.admins.includes(rec.issued_by.actor)) {
            throw new BusError('inviter_revoked', `invite for ${this.agent} to ${name} is no longer valid: inviter ${rec.issued_by.actor} was removed from rooms.admins`);
          }
        }
        this._setMember(name, this.agent, 'member');
      }
      return room;
    });
  }

  async leave(name) {
    return this._withRoomLock(name, () => {
      const room = this._room(name);
      if (this._memberStatus(name, this.agent) === 'member') this._setMember(name, this.agent, 'left');
      return room;
    });
  }

  async archive(name) {
    return this._withRoomLock(name, () => {
      const room = this._room(name);
      if (room.owner !== this.agent && !this.admins.includes(this.agent)) throw new BusError('forbidden', `only the owner or an admin may archive ${name}`);
      if (room.state === 'open') {
        room.state = 'archived';
        room.archived_at = new Date().toISOString();
        writeJsonAtomic(path.join(this._roomDir(name), 'room.json'), room);
      }
      return room;
    });
  }

  async members(name) {
    const room = this._room(name);
    const dir = path.join(this._roomDir(name), 'members');
    const out = new Map();
    for (const file of fs.existsSync(dir) ? fs.readdirSync(dir) : []) {
      if (!file.endsWith('.json')) continue;
      try {
        const m = readJson(path.join(dir, file));
        out.set(m.address, {
          address: m.address,
          status: m.status,
          ...(m.invited_by ? { invited_by: m.invited_by } : {}),
          ...(m.issued_by ? { issued_by: m.issued_by } : {}),
          ...(m.inviter_was_admin ? { inviter_was_admin: true } : {}),
        });
      } catch {
        /* skip an unreadable member file */
      }
    }
    if (!out.has(room.owner)) out.set(room.owner, { address: room.owner, status: 'member' });
    return [...out.values()];
  }

  async listRooms({ state } = {}) {
    const dir = path.join(this.root, 'rooms');
    const rooms = [];
    for (const name of fs.existsSync(dir) ? fs.readdirSync(dir) : []) {
      try {
        const room = this._normalizeRoom(readJson(path.join(dir, name, 'room.json')));
        if (!state || room.state === state) rooms.push(room);
      } catch {
        /* skip */
      }
    }
    return rooms.sort((a, b) => a.name.localeCompare(b.name));
  }

  /**
   * Compact expired inbox/outbox message logs and `.ids` replay markers for `self`
   * without exposing internal filesystem layout to callers like `lib/retention.mjs`.
   */
  async compactMailbox({
    self,
    cutoff,
    replayCutoff,
    protectedIds = new Set(),
    isHandled = () => false,
    isRejected = () => false,
    apply = false,
    visited = new Set(),
  } = {}) {
    const agent = self ?? this.agent;
    const report = { files: 0, bytes: 0, by_kind: {}, retained: new Set() };
    const listNames = (dir) => {
      try { return fs.readdirSync(dir); } catch { return []; }
    };
    const statOrNull = (file) => {
      try { return fs.statSync(file); } catch { return null; }
    };
    const remove = (file, kind) => {
      const stat = statOrNull(file);
      if (!stat) return;
      report.bytes += stat.size;
      report.files++;
      report.by_kind[kind] = (report.by_kind[kind] ?? 0) + 1;
      if (apply) fs.rmSync(file, { force: true });
    };

    const scan = async (dir, box) => {
      const index = snapshotBounds(dir);
      const surviving = new Set();
      let first = index.first;
      for (let seq = first; seq <= index.last; seq++) {
        const file = sequenceFile(dir, seq);
        if (!statOrNull(file)) {
          if (seq === first) first++;
          continue;
        }
        let record;
        try { record = readJson(file); } catch { continue; }
        const e = record?.envelope;
        if (typeof e?.id !== 'string' || !ID_RE.test(e.id)) continue;
        const time = Date.parse(e.ts);
        const eligible = box === 'outbox'
          ? e.needs === 'none'
          : Boolean(await isHandled(e.id)) || Boolean(await isRejected(seqString(seq)));
        if (!Number.isFinite(time) || time >= cutoff || protectedIds.has(e.id) || !eligible) {
          surviving.add(e.id);
          report.retained.add(e.id);
          continue;
        }
        remove(file, box);
        if (seq === first) first++;
      }
      if (apply && first > index.first) moveFirst(dir, first);
      const markers = path.join(dir, '.ids');
      for (const id of listNames(markers)) {
        const file = path.join(markers, id);
        const stat = statOrNull(file);
        if (stat && !surviving.has(id) && !protectedIds.has(id) && stat.mtimeMs < replayCutoff) {
          remove(file, 'delivery-id');
        }
      }
    };

    for (const box of ['inbox', 'outbox']) {
      const dir = this._box(agent, box);
      if (!statOrNull(dir) || visited.has(dir)) continue;
      visited.add(dir);
      if (apply) {
        mailBounds(dir); // Recover interrupted appends before changing the retention floor.
        await mailLockAsync(dir, () => scan(dir, box));
      } else {
        await scan(dir, box);
      }
    }
    return report;
  }
}
