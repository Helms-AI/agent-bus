import { LIMITS, ROOM_RE, createEnvelope, validateRefs } from './envelope.mjs';
import { BusError } from './errors.mjs';
import { effectiveRoutes } from './routes.mjs';
import { scanFields } from './secrets.mjs';

/**
 * RoomManager (EIP Publish-Subscribe Channel management).
 *
 * Coordinates room creation, visibility composition across authority-backed and
 * cached transports, invitations, joins/leaves, archival, sync, and listing.
 */
export class RoomManager {
  constructor(router) {
    this.router = router;
  }

  roomAdapters(room) {
    return this.router._activeAdapters(
      Object.keys(room.adapters).filter((n) => room.adapters[n].address),
      null,
      [],
    );
  }

  roomAuthorities() {
    const { router } = this;
    const names = router.config.rooms.adapters
      ?? effectiveRoutes(router.config, router._registry.bundleRoutes ?? null).routes;
    return names
      .map((name) => router.adapters.get(name))
      .filter((a) => a?.capabilities().private_room_visibility === 'members');
  }

  requiresAuthority(binding, name) {
    return binding.visibility === 'members'
      || this.router.adapters.get(name)?.capabilities().private_room_visibility === 'members';
  }

  normalizeRoom(room) {
    return room ? { ...room, refs: Array.isArray(room.refs) ? [...room.refs] : [] } : null;
  }

  composeRoom(cached, live) {
    const bindings = Object.entries(cached?.adapters ?? {});
    // A room previously known to a different identity must never become visible from cache alone.
    if (bindings.some(([name, b]) => this.requiresAuthority(b, name) && !live.has(name))) return null;
    if (!live.size) return this.normalizeRoom(cached);
    const canonical = live.values().next().value;
    if ([...live.values()].some((r) => r.owner !== canonical.owner || r.private !== canonical.private)) return null;
    const matching = cached?.owner === canonical.owner && cached?.private === canonical.private ? cached : null;
    const adapters = { ...matching?.adapters };
    for (const [name, room] of live) {
      adapters[name] = { address: room.address, created: adapters[name]?.created ?? false, visibility: 'members' };
    }
    const archived = [...live.values()].find((r) => r.state === 'archived');
    return this.normalizeRoom({ ...matching, ...(archived ?? canonical), adapters });
  }

  async visibleRoom(name) {
    const { router } = this;
    const cached = await router.state.getRoom(name);
    const live = new Map();
    if (router.self && router._mayJoin(router.self, name)) {
      await router.activeRoutes();
      for (const adapter of await router._activeAdapters(this.roomAuthorities().map((a) => a.name), null, [])) {
        const room = await adapter.visibleRoom(name);
        if (room) live.set(adapter.name, room);
      }
    }
    return this.composeRoom(cached, live);
  }

  async liveRooms() {
    const { router } = this;
    const cached = new Map((await router.state.listRooms()).map((r) => [r.name, r]));
    const remote = new Map();
    if (router.self) {
      await router.activeRoutes();
      for (const adapter of await router._activeAdapters(this.roomAuthorities().map((a) => a.name), null, [])) {
        for (const room of await adapter.listRooms()) {
          if (!router._mayJoin(router.self, room.name)) continue;
          if (!remote.has(room.name)) remote.set(room.name, new Map());
          remote.get(room.name).set(adapter.name, room);
        }
      }
    }
    const names = [...new Set([...cached.keys(), ...remote.keys()])].sort();
    return names.map((n) => this.composeRoom(cached.get(n), remote.get(n) ?? new Map())).filter(Boolean);
  }

  async openRoomRecord(name) {
    const room = await this.visibleRoom(name);
    if (!room) throw new BusError('no_room', `no room ${name}`);
    if (room.state !== 'open') throw new BusError('room_archived', `room ${name} is archived`);
    return room;
  }

  roomName(name, subject) {
    const { name_prefix: prefix, name_pattern: pattern } = this.router.config.rooms;
    let n = name;
    if (!n || n === '-') {
      if (!subject || !prefix) {
        throw new BusError('bad_room_name', 'give a room name, or a --subject and a configured rooms.name_prefix to derive one');
      }
      n = `${prefix}-${subject}`.replace(/[^A-Za-z0-9-]+/g, '-');
    }
    n = n.toLowerCase();
    if (!ROOM_RE.test(n) || !new RegExp(pattern).test(n)) {
      throw new BusError('bad_room_name', `room name "${n}" must be lower case letters, digits and hyphens (1-80) and match ${pattern}`);
    }
    if (prefix && !n.startsWith(`${prefix}-`)) {
      throw new BusError('bad_room_name', `room name must start with "${prefix}-" (rooms.name_prefix)`);
    }
    return n;
  }

  async createRoom({ name, purpose = '', subject = null, private: priv, refs = [] } = {}) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    if (!router._mayCreate()) throw new BusError('forbidden', `${self} may not create rooms (rooms.create_by)`);
    if (subject !== null && !/^\S{1,128}$/.test(subject)) {
      throw new BusError('bad_subject', 'subject must be one word, such as a ticket key');
    }
    const cleanRefs = validateRefs(refs, { code: 'bad_room_refs', label: 'room refs' });
    const scanner = router.scrubber ? (f) => router.scrubber.scanFields(f) : scanFields;
    const hits = scanner({ purpose, refs: cleanRefs });
    if (hits.length) {
      throw new BusError(
        'secret_detected',
        `refused: the room ${[...new Set(hits.map((h) => h.field))].join('/')} looks like it contains a secret (${[...new Set(hits.map((h) => h.rule))].join(', ')}). Nothing was created.`,
        { hits },
      );
    }
    const roomName = this.roomName(name, subject);
    const existing = await this.visibleRoom(roomName);
    if (!existing && await router.state.getRoom(roomName)) {
      throw new BusError('name_unavailable', 'room name is unavailable');
    }
    const wanted = router.config.rooms.adapters ?? await router.activeRoutes();
    if (existing && (existing.state !== 'open' || wanted.every((n) => existing.adapters[n]?.address))) {
      return { room: this.normalizeRoom(existing), created: false, adapters: existing.adapters, skipped: [] };
    }
    if (existing && router.principalOf(existing.owner) !== router.principalOf(self) && !router._isAdmin()) {
      throw new BusError('forbidden', 'only the room owner or an admin can repair its bindings');
    }
    const open = (await this.listRooms({ state: 'open' })).length;
    if (!existing && open >= router.config.rooms.max_open) {
      throw new BusError('too_many_rooms', `${open} rooms are open; rooms.max_open is ${router.config.rooms.max_open}. Archive one first.`);
    }
    const wantPrivate = existing?.private ?? priv ?? router.config.rooms.private_by_default;
    const resolvedSubject = existing?.subject ?? subject;
    const resolvedPurpose = existing?.purpose ?? purpose;
    const resolvedRefs = existing ? (Array.isArray(existing.refs) ? existing.refs : cleanRefs) : cleanRefs;
    const skipped = [];
    const adapters = { ...existing?.adapters };
    let owner = existing?.owner;
    let createdAt = existing?.created_at;
    const authorityCreates = [];
    const active = await router._activeAdapters(wanted.filter((n) => !adapters[n]?.address), null, skipped);
    active.sort((a, b) => Number(b.capabilities().private_room_visibility === 'members') - Number(a.capabilities().private_room_visibility === 'members'));

    for (const adapter of active) {
      const caps = adapter.capabilities();
      if (!caps.rooms) {
        skipped.push({ adapter: adapter.name, reason: 'unsupported', fallback: 'thread in the default room (not built)' });
        continue;
      }
      if (wantPrivate && !caps.private_rooms) {
        skipped.push({ adapter: adapter.name, reason: 'private_rooms_unsupported' });
        continue;
      }
      try {
        const { room, created } = await adapter.createRoom({
          name: roomName,
          purpose: resolvedPurpose,
          subject: resolvedSubject,
          private: wantPrivate,
          refs: resolvedRefs,
        });
        if (room.private !== wantPrivate || (owner && router.principalOf(room.owner) !== router.principalOf(owner))) {
          throw new BusError('room_conflict', 'remote room owner or privacy differs from the existing binding');
        }
        owner = room.owner;
        adapters[adapter.name] = { address: room.address, created };
        if (caps.private_room_visibility === 'members') {
          createdAt ??= room.created_at;
          adapters[adapter.name].visibility = 'members';
          authorityCreates.push(created);
        }
      } catch (err) {
        if (err.code === 'name_unavailable') throw err;
        skipped.push({ adapter: adapter.name, reason: err.code ?? 'error', message: err.message });
      }
    }

    if (Object.keys(adapters).length === 0) {
      throw new BusError(
        'rooms_unsupported',
        `no adapter could create room ${roomName}: ${skipped.map((s) => `${s.adapter}: ${s.reason}`).join(', ')}`,
        { skipped },
      );
    }

    const record = {
      id: roomName,
      name: roomName,
      purpose: resolvedPurpose,
      subject: resolvedSubject,
      private: wantPrivate,
      owner: owner ?? self,
      state: 'open',
      created_at: createdAt ?? router.now().toISOString(),
      archived_at: null,
      refs: resolvedRefs,
      adapters,
    };
    const { room, created: cachedHere } = await router.state.mergeRoom(record);
    const created = authorityCreates.length ? !existing && authorityCreates.some(Boolean) : cachedHere;
    if (created) {
      await router.state.touchRoom(roomName, record.created_at);
      router.emitEvent({
        type: 'room.created',
        source: 'router',
        actor: self,
        data: {
          room: roomName,
          owner: record.owner,
          private: record.private,
          subject: record.subject,
          purpose: record.purpose,
          refs: record.refs,
          adapters: Object.keys(adapters),
        },
      });
    }
    if (created && resolvedSubject && router.sink.ticket.test(resolvedSubject)) {
      const env = createEnvelope(
        {
          from: self,
          to: roomName,
          room: roomName,
          marker: 'ROOM-CREATED',
          subject: roomName,
          thread: resolvedSubject,
          body: resolvedPurpose || `room ${roomName}`,
          refs: [...new Set([`room:${roomName}`, ...Object.values(adapters).map((a) => a.address), ...resolvedRefs])].slice(0, LIMITS.refs),
        },
        { markers: router.config.markers, now: router.now },
      );
      await router.sink.write(env);
    }
    return { room: this.normalizeRoom(room), created, adapters, skipped };
  }

  async showRoom(name) {
    const { router } = this;
    let room = await this.visibleRoom(name);
    if (!room && router.self) {
      await this.syncRooms(name);
      room = await this.visibleRoom(name);
    }
    if (!room) throw new BusError('no_room', `no room ${name}`);
    return this._enrichRoom(room, await router.state.lastActivity(room.name));
  }

  async updateRoom({ name, purpose, subject, refs } = {}) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    const room = await this.openRoomRecord(name);
    if (router.principalOf(room.owner) !== router.principalOf(self) && !router._isAdmin()) {
      throw new BusError('forbidden', `only ${room.owner} or a room admin (rooms.admins) may update ${name}`);
    }
    if (purpose !== undefined && typeof purpose !== 'string') {
      throw new BusError('bad_room', 'purpose must be a string');
    }
    if (subject !== undefined && subject !== null && !/^\S{1,128}$/.test(subject)) {
      throw new BusError('bad_subject', 'subject must be one word, such as a ticket key');
    }
    const cleanRefs = refs !== undefined ? validateRefs(refs, { code: 'bad_room_refs', label: 'room refs' }) : undefined;
    if (purpose === undefined && subject === undefined && cleanRefs === undefined) {
      throw new BusError('usage', 'specify at least one of purpose, subject, or refs to update');
    }
    const scanner = router.scrubber ? (f) => router.scrubber.scanFields(f) : scanFields;
    const hits = scanner({
      ...(purpose !== undefined ? { purpose } : {}),
      ...(cleanRefs !== undefined ? { refs: cleanRefs } : {}),
    });
    if (hits.length) {
      throw new BusError(
        'secret_detected',
        `refused: the room ${[...new Set(hits.map((h) => h.field))].join('/')} looks like it contains a secret (${[...new Set(hits.map((h) => h.rule))].join(', ')}). Nothing was updated.`,
        { hits },
      );
    }
    for (const adapter of await this.roomAdapters(room)) {
      await adapter.updateRoom?.({ name, purpose, subject, refs: cleanRefs });
    }
    const next = this.normalizeRoom({
      ...room,
      ...(purpose !== undefined ? { purpose } : {}),
      ...(subject !== undefined ? { subject } : {}),
      ...(cleanRefs !== undefined ? { refs: cleanRefs } : {}),
    });
    await router.state.putRoom(next);
    router.emitEvent({
      type: 'room.updated',
      source: 'router',
      actor: self,
      data: {
        room: name,
        purpose: next.purpose,
        subject: next.subject,
        refs: next.refs,
      },
    });
    return next;
  }

  _isDeviceKeyRevoked(fp) {
    const norm = String(fp ?? '').trim().toLowerCase();
    if (!norm) return false;
    const cfg = this.router?.config ?? {};
    for (const list of [cfg.rooms?.revoked_device_keys, cfg.enroll?.revoked_device_keys, cfg.registry?.revoked_device_keys]) {
      if (Array.isArray(list) && list.some((k) => String(k ?? '').trim().toLowerCase() === norm)) {
        return true;
      }
    }
    return false;
  }

  _isActorRoomAdmin(actor) {
    const admins = this.router?.config?.rooms?.admins ?? [];
    if (!actor || !Array.isArray(admins) || !admins.length) return false;
    const principal = this.router.principalOf(actor);
    return admins.includes(actor) || (principal && admins.includes(principal));
  }

  async _verifyInviteAuthority(adapter, name, self) {
    if (typeof adapter.members !== 'function') return;
    let list;
    try {
      list = await adapter.members(name);
    } catch {
      return;
    }
    const mine = this.router.addressFor(self, adapter) ?? self;
    const rec = list.find((m) => m.address === mine || m.address === self);
    if (!rec || rec.status !== 'invited' || !rec.issued_by) return;
    if (rec.issued_by.device_key_fp && this._isDeviceKeyRevoked(rec.issued_by.device_key_fp)) {
      throw new BusError('inviter_revoked', `invite to ${name} was issued by revoked device key for ${rec.issued_by.actor}`);
    }
    if (rec.inviter_was_admin && !this._isActorRoomAdmin(rec.issued_by.actor)) {
      throw new BusError('inviter_revoked', `invite to ${name} is no longer valid: inviter ${rec.issued_by.actor} was removed from rooms.admins`);
    }
  }

  async invite(name, agents) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    const room = await this.openRoomRecord(name);
    const results = [];
    for (const agent of agents) {
      const r = { agent, status: null, adapters: {}, invite_sent: false };
      results.push(r);
      const binding = router.identity?.lookup(agent);
      const target = binding ? (binding.legacy ? binding.principal : binding.mailbox) : agent;
      if (router.closed && !Object.hasOwn(router.agents, binding?.principal ?? agent)) {
        r.status = 'unknown_agent';
        router.emitEvent({
          type: 'room.invite_denied',
          source: 'router',
          actor: self,
          data: { room: name, agent, target, reason: 'unknown_agent' },
        });
        continue;
      }
      if (!router._mayJoin(target, name)) {
        r.status = 'refused_by_policy';
        router.emitEvent({
          type: 'room.invite_denied',
          source: 'router',
          actor: self,
          data: { room: name, agent, target, reason: 'refused_by_policy' },
        });
        continue;
      }
      for (const adapter of await this.roomAdapters(room)) {
        if (!adapter.capabilities().invite) {
          r.adapters[adapter.name] = 'unsupported';
          continue;
        }
        const address = router.addressFor(target, adapter);
        if (!address) {
          r.adapters[adapter.name] = 'no_address';
          continue;
        }
        try {
          if (typeof adapter.setInviteIssuer === 'function') {
            adapter.setInviteIssuer(router.identity?.device ?? '', router._isAdmin());
          }
          r.adapters[adapter.name] = (await adapter.invite(name, [address]))[0].status;
        } catch (err) {
          r.adapters[adapter.name] = err.code ?? 'error';
        }
      }
      const statuses = Object.values(r.adapters);
      r.status = statuses.includes('invited')
        ? 'invited'
        : statuses.find((s) => ['already_member', 'already_invited'].includes(s)) ?? statuses[0] ?? 'no_adapter';
      if (r.status === 'invited') {
        try {
          const inviteRefs = [...new Set([`room:${name}`, ...(Array.isArray(room.refs) ? room.refs : [])])].slice(0, LIMITS.refs);
          await router.send({
            to: target,
            marker: 'INVITE',
            subject: name,
            room: name,
            thread: room.subject ?? name,
            body: `${self} invites you to room ${name}${room.purpose ? `: ${room.purpose}` : ''}`,
            refs: inviteRefs,
            internal: true,
            system: true,
          });
          r.invite_sent = true;
        } catch (err) {
          r.invite_error = `${err.code ?? 'error'}: ${err.message}`;
        }
        router.emitEvent({
          type: 'room.invited',
          source: 'router',
          actor: self,
          data: {
            room: name,
            agent,
            target,
            status: r.status,
            invite_sent: r.invite_sent,
            adapters: r.adapters,
          },
        });
      }
    }
    return results;
  }

  async roomNotice(name, marker, body) {
    const { router } = this;
    try {
      await router.send({
        to: name,
        marker,
        subject: name,
        room: name,
        thread: (await router.state.getRoom(name))?.subject ?? name,
        body,
        internal: true,
        system: true,
      });
    } catch {
      /* a notice nobody can receive (an empty room) is not an error */
    }
  }

  async syncRooms(name) {
    const { router } = this;
    const self = router._needSelf();
    const merged = [];
    const errors = [];
    for (const adapter of await router._activeAdapters(router.config.rooms.adapters ?? await router.activeRoutes(), null, [])) {
      if (!adapter.capabilities().rooms) continue;
      try {
        for (const room of await adapter.listRooms()) {
          if ((name && room.name !== name) || !ROOM_RE.test(room.name) || !router._mayJoin(self, room.name)) continue;
          if (room.private && router.principalOf(room.owner) !== router.principalOf(self)) {
            const mine = router.addressFor(self, adapter);
            if (!(await adapter.members(room.name)).some((m) => m.address === mine && ['invited', 'member'].includes(m.status))) {
              continue;
            }
          }
          const current = await router.state.getRoom(room.name);
          if (current && (current.private !== room.private || router.principalOf(current.owner) !== router.principalOf(room.owner))) {
            continue;
          }
          const binding = { address: room.address, created: false };
          if (adapter.capabilities().private_room_visibility === 'members') binding.visibility = 'members';
          await router.state.mergeRoom({ ...room, adapters: { [adapter.name]: binding } });
          merged.push({ room: room.name, adapter: adapter.name });
        }
      } catch (err) {
        errors.push({ adapter: adapter.name, code: err.code ?? 'error' });
      }
    }
    router.emitEvent({
      type: 'room.synced',
      source: 'router',
      actor: self,
      data: {
        room: name ?? null,
        merged,
        errors,
      },
    });
    return { merged, errors };
  }

  async join(name) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    if (!router._mayJoin(self, name)) {
      throw new BusError('forbidden', `registry does not let ${self} join ${name} (may_join)`);
    }
    if (!await router.state.getRoom(name)) await this.syncRooms(name);
    const room = await this.openRoomRecord(name);
    let first;
    let ok = 0;
    for (const adapter of await this.roomAdapters(room)) {
      await this._verifyInviteAuthority(adapter, name, self);
      try {
        await adapter.join(name);
        ok++;
      } catch (err) {
        if (err instanceof BusError && err.code === 'inviter_revoked') throw err;
        first ??= err;
      }
    }
    if (!ok) throw first ?? new BusError('no_adapter', `room ${name} has no usable adapter`);
    await this.roomNotice(name, 'JOIN', `${self} joined`);
    router.emitEvent({
      type: 'room.joined',
      source: 'router',
      actor: self,
      data: { room: name, agent: self },
    });
    return room;
  }

  async leave(name) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    const room = await this.visibleRoom(name);
    if (!room) throw new BusError('no_room', `no room ${name}`);
    await this.roomNotice(name, 'LEAVE', `${self} left`);
    for (const adapter of await this.roomAdapters(room)) await adapter.leave(name);
    router.emitEvent({
      type: 'room.left',
      source: 'router',
      actor: self,
      data: { room: name, agent: self },
    });
    return room;
  }

  async archive(name) {
    const { router } = this;
    if (router.identity) await router.identity.refresh({ write: true });
    await router.protocol?.readyForWork?.();
    const self = router._needSelf();
    const room = await this.visibleRoom(name);
    if (!room) throw new BusError('no_room', `no room ${name}`);
    if (router.principalOf(room.owner) !== router.principalOf(self) && !router._isAdmin()) {
      throw new BusError('forbidden', `only ${room.owner} or a room admin (rooms.admins) may archive ${name}`);
    }
    if (room.state === 'archived') return room;
    const adapters = await this.roomAdapters(room);
    const unsupported = adapters.filter((a) => !a.capabilities().archive);
    if (unsupported.length && unsupported.length === adapters.length) {
      throw new BusError(
        'archive_unsupported',
        `no adapter supports archiving room ${name}: ${unsupported.map((a) => a.name).join(', ')}`,
      );
    }
    for (const adapter of adapters) {
      if (!adapter.capabilities().archive) continue;
      await adapter.archive(name);
    }
    const next = { ...room, state: 'archived', archived_at: router.now().toISOString(), archived_by: self };
    await router.state.putRoom(next);
    await this.roomNotice(name, 'ROOM-ARCHIVED', `${self} archived the room`);
    router.emitEvent({
      type: 'room.archived',
      source: 'router',
      actor: self,
      data: {
        room: name,
        archived_by: self,
        archived_at: next.archived_at,
        subject: next.subject ?? null,
      },
    });
    return next;
  }

  async archiveSubject(subject) {
    const out = [];
    for (const room of (await this.listRooms({ state: 'open' })).filter((r) => r.subject === subject)) {
      try {
        out.push({ room: (await this.archive(room.name)).name, ok: true });
      } catch (err) {
        out.push({ room: room.name, ok: false, error: `${err.code ?? 'error'}: ${err.message}` });
      }
    }
    return out;
  }

  async members(name) {
    const { router } = this;
    const room = await this.visibleRoom(name);
    if (!room) throw new BusError('no_room', `no room ${name}`);
    const out = [];
    for (const adapter of await this.roomAdapters(room)) {
      for (const m of await adapter.members(name)) {
        out.push({
          adapter: adapter.name,
          agent: router.agentForAddress(m.address, adapter),
          address: m.address,
          status: m.status,
        });
      }
    }
    return out;
  }

  _enrichRoom(r, last) {
    const limitH = this.router.config.rooms.max_idle_hours;
    const ts = last ?? r.created_at;
    const idleHours = (this.router.now().getTime() - Date.parse(ts)) / 3_600_000;
    return this.normalizeRoom({ ...r, last_activity: ts, idle: limitH !== null && r.state === 'open' && idleHours > limitH });
  }

  async listRooms({ state, idle = false } = {}) {
    const { router } = this;
    await router.activeRoutes();
    const managed = this.roomAuthorities().length > 0;
    const rows = managed ? await this.liveRooms() : await router.state.listRooms({ state });
    const visible = rows.filter(
      (r) => (!state || r.state === state)
        && (managed || !Object.entries(r.adapters).some(([n, b]) => this.requiresAuthority(b, n))),
    );
    const enriched = await Promise.all(visible.map(async (r) => this._enrichRoom(r, await router.state.lastActivity(r.name))));
    return enriched.filter((r) => !idle || r.idle);
  }
}
