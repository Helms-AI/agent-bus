import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { mailboxBuckets } from '../lib/mailbox.mjs';
import { createContext } from '../lib/context.mjs';
import { DEFAULTS } from '../lib/config.mjs';
import { runDoctor } from '../lib/doctor.mjs';
import { run } from '../lib/cli.mjs';

function memory() {
  const buckets = new Map(), opens = [];
  const error = () => Object.assign(new Error('wrong last sequence'), {api_error: {err_code: 10071}});
  function open(name, {create}) {
    opens.push({name, create});
    if (!buckets.has(name)) {
      if (!create) throw Error('bucket not provisioned');
      const values = new Map(); let seq = 0;
      buckets.set(name, {
        get: async key => values.get(key),
        async create(key, value) {
          if (values.has(key)) throw error();
          values.set(key, {value, revision: ++seq}); return seq;
        },
        async update(key, value, old) {
          if (values.get(key)?.revision !== old) throw error();
          values.set(key, {value, revision: ++seq}); return seq;
        },
        async delete(key) { values.delete(key); },
        async purge(key) { values.delete(key); },
        async *keys(filter) {
          for (const key of values.keys()) if (key.startsWith(filter.slice(0, -1))) yield key;
        },
        async status() { return {}; },
      });
    }
    return buckets.get(name);
  }
  return {opens, connect: async () => ({kv: open, close() {}})};
}

function mailboxFixture(t, options = {}) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-kv-'));
  t.after(() => fs.rmSync(dir, {recursive: true, force: true}));
  const mem = memory();
  const config = structuredClone(DEFAULTS);
  config.agent = 'alice'; config.root = dir; config.record.queue_dir = path.join(dir, 'records');
  config.mailbox = {type: 'nats', bucket: 'TEST', provision: true, ...options.cfg};
  const ctx = (agent, extra = {}) => {
    const c = createContext({config, agent, env: options.env, connectMailbox: options.live ? undefined : mem.connect, ...extra});
    t.after(() => c.close());
    return c;
  };
  return {ctx, config, mem};
}

test('storage selection, idempotent submissions, notifications and floors across independent clients', async t => {
  const {ctx, config} = mailboxFixture(t);
  const a = ctx('alice'), a2 = ctx('alice'), b = ctx('bob'), b2 = ctx('bob');
  const send = {submission_id: 'retry-me', to: 'bob', marker: 'QUESTION', subject: 'one', body: 'hello', needs: 'ack'};
  const result = await Promise.all([a.router.send(send), a2.router.send(send)]);
  assert.equal(result[0].envelope.id, result[1].envelope.id);
  assert.equal((await b.router.receive()).messages.length, 1);
  await assert.rejects(a2.router.send({...send, body: 'changed'}), {code: 'submission_conflict'});
  const seen = await Promise.all([b.router.nextAnnouncements(), b2.router.nextAnnouncements()]);
  assert.equal(seen.reduce((n, r) => n + r.messages.length, 0), 1);
  const messages = (await b.router.receive()).messages;
  const [rx, ry] = await Promise.all([b.router.sendReceipts(messages), b2.router.sendReceipts(messages)]);
  assert.equal(rx.sent.length + ry.sent.length, 1);
  assert.equal((await a.router.receive()).messages.length, 1);
  await b.router.markHandled(messages);
  assert.equal((await b2.router.receive()).messages.length, 0);
  const floor = await b.state.floor('bob','local');
  assert.ok(floor);
  await b2.state.advanceFloor('bob', 'local', undefined, 'older');
  assert.equal(await b.state.floor('bob','local'), floor);
  assert.throws(() => b.state.markHandled('alice','x'), {code:'mailbox_identity'});
  assert.notEqual(mailboxBuckets(config.mailbox, 'alice').mailbox, mailboxBuckets(config.mailbox, 'Alice').mailbox);
  assert.equal(fs.existsSync(path.join(config.root, 'state')), false);
  assert.equal(fs.existsSync(config.record.queue_dir), false);
});

test('shared record-worker claims fence expired tokens and preserve idempotent completion', async t => {
  const {ctx} = mailboxFixture(t);
  let epoch = Date.now();
  const now = () => new Date(epoch);
  const a = ctx('alice', {now}), b = ctx('bob', {now});
  await a.router.send({to:'bob', marker:'PROGRESS', subject:'PROJ-8', record:true});
  const [[entry], [other]] = await Promise.all([a.sink.claim(), b.sink.claim()]);
  assert.notEqual(Boolean(entry), Boolean(other));
  const first = entry ?? other, winner = entry ? a : b, replacement = entry ? b : a;
  await assert.rejects(replacement.sink.done(first.id, {lease:first.lease}), {code:'stale_lease'});
  epoch += 16 * 60_000;
  const next = await replacement.sink.next();
  assert.notEqual(next.lease, first.lease);
  await assert.rejects(winner.sink.done(first.id, {lease:first.lease}), {code:'stale_lease'});
  await replacement.sink.done(first.id, {lease:next.lease});
  assert.equal((await winner.sink.get(first.id)).state,'done');
  assert.equal((await replacement.sink.done(first.id, {lease:next.lease})).status,'done');
});

test('read-only doctor binds only, offline doctor never opens the remote store', async t => {
  const {config, mem} = mailboxFixture(t);
  const wire = args => createContext({...args, connectMailbox:mem.connect});
  const opts = {load:() => ({config, sources:[]}), wire};
  const offline = await runDoctor({...opts, offline:true, read:true});
  assert.equal(mem.opens.length, 0);
  assert.ok(offline.checks.some(c => c.id === 'mailbox.storage' && c.level === 'ok'));
  const live = await runDoctor(opts);
  assert.ok(live.checks.some(c => c.id === 'mailbox.storage' && c.level === 'fail'));
  assert.ok(mem.opens.every(o => !o.create));
});

test('CLI stores manual ACK intents and reports the selected backend', async t => {
  const {ctx} = mailboxFixture(t);
  const a = ctx('alice'), b = ctx('bob');
  await a.router.send({to:'bob', marker:'QUESTION', subject:'question', needs:'ack'});
  const out = [], io = {out:s => out.push(s),err:s => out.push(s)};
  assert.equal(await run(['ack','--all','--json'], {ctx:b, io}), 0);
  assert.equal((await b.state.pendingAcks('bob')).length, 0);
  assert.equal((await a.router.receive()).messages[0].envelope.marker, 'ACK');
  out.length = 0;
  assert.equal(await run(['status','--json'], {ctx:b, io}), 0);
  assert.equal(JSON.parse(out[0]).mailbox,'nats');
});

test('real JetStream preserves receipts, journal ID and floors across a broker and client restart',
  {skip: !process.env.AGENT_BUS_NATS_SERVER, timeout: 25000}, async t => {
  const {spawn} = await import('node:child_process');
  const {once} = await import('node:events');
  const {setTimeout: delay} = await import('node:timers/promises');
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-broker-'));
  const {randomUUID} = await import('node:crypto');
  const own = mailboxBuckets({bucket:'TEST'}, 'alice').mailbox;
  const access = ['$KV.' + own + '.>', '$JS.API.STREAM.INFO.KV_' + own,
    '$JS.API.STREAM.MSG.GET.KV_' + own, '$JS.API.DIRECT.GET.KV_' + own + '.>'];
  const adminEnv = {AB_TEST_USER:'admin', AB_TEST_PASS:randomUUID()};
  const aliceEnv = {AB_TEST_USER:'alice', AB_TEST_PASS:randomUUID()};
  const conf = path.join(dir, 'server.conf');
  const login = (user, password) => ({user, password});
  fs.writeFileSync(conf, JSON.stringify({host:'127.0.0.1',port:-1,ports_file_dir:dir,jetstream:{store_dir:path.join(dir,'jetstream')},
    authorization:{users:[login('admin', adminEnv.AB_TEST_PASS),
      {...login('alice', aliceEnv.AB_TEST_PASS),permissions:{publish:{allow:access},subscribe:{allow:['reply.alice.>']}}}]}}), {mode:0o600});
  let proc, stopped;
  async function start() {
    proc = spawn(process.env.AGENT_BUS_NATS_SERVER, ['-c',conf], {stdio:'ignore'});
    stopped = once(proc, 'exit');
    for (let i = 0; i < 200; i++) {
      const name = fs.readdirSync(dir).find(n => n.endsWith('_' + proc.pid + '.ports'));
      if (name) return JSON.parse(fs.readFileSync(path.join(dir, name))).nats[0];
      if (proc.exitCode !== null) throw Error('broker exited before publishing its address');
      await delay(15);
    }
    throw Error('broker did not start');
  }
  async function stop() { if (proc && proc.exitCode === null) { proc.kill('SIGTERM'); await stopped; } }
  t.after(async () => {await stop(); fs.rmSync(dir, {recursive:true, force:true});});
  const url = await start();
  const {ctx, config} = mailboxFixture(t, {live:true,env:adminEnv,cfg:{servers:[url],user_env:'AB_TEST_USER',password_env:'AB_TEST_PASS',timeout_ms:500}});
  let sender = ctx('alice'), reader = ctx('bob'), peer = ctx('bob');
  const msg = {to:'bob',marker:'QUESTION',subject:'PROJ-8',body:'test',submission_id:'one',record:true};
  const first = await sender.router.send(msg);
  const seen = await Promise.all([reader.router.nextAnnouncements(), peer.router.nextAnnouncements()]);
  assert.equal(seen.flatMap(r => r.messages).length, 1);
  const messages = (await reader.router.receive()).messages;
  const receipts = await Promise.all([reader.router.sendReceipts(messages), peer.router.sendReceipts(messages)]);
  assert.equal(receipts.flatMap(r => r.sent).length, 1);
  await reader.router.markHandled(messages);
  const claim = await reader.sink.next();
  assert.equal(claim.id, first.envelope.id);
  await Promise.all([sender, reader, peer].map(c => c.close()));
  await stop();
  config.mailbox.servers = [await start()];
  config.mailbox.provision = false;
  sender = ctx('alice'); reader = ctx('bob');
  assert.equal((await sender.router.retrySubmission('one')).envelope.id, first.envelope.id);
  assert.equal((await sender.router.receive()).messages.filter(m => m.envelope.reply_to === first.envelope.id).length, 1);
  assert.equal((await reader.router.receive()).messages.length, 0);
  assert.equal((await reader.router.receive({includeHandled:true})).messages.length, 1);
  assert.equal((await reader.sink.done(claim.id, {lease:claim.lease})).status,'done');
  // The broker, independently of CLI --agent or application-level checks, binds
  // this principal to one mailbox bucket. No provisioning or shared-queue grant.
  config.mailbox.inbox_prefix = 'reply.alice';
  const limited = ctx('alice', {env:aliceEnv});
  await limited.state.markHandled('alice','scoped');
  assert.equal(await limited.state.handledHow('alice','scoped'),'ack');
  assert.equal((await limited.state.outbox('alice').list()).length, 1);
  const forged = ctx('bob', {env:aliceEnv});
  await assert.rejects(forged.state.markHandled('bob','outside-grant'));
  assert.equal(await reader.state.handledHow('bob','outside-grant'), null);
});

test('an expired outbox writer cannot overwrite a recovered journal or release another owner', async t => {
  const {ctx} = mailboxFixture(t);
  const box = ctx('alice').state.outbox('alice'), peer = ctx('alice').state.outbox('alice');
  let entered, resume;
  const inflight = new Promise(resolve => {entered=resolve;});
  const wait = new Promise(resolve => {resume=resolve;});
  const first = box.submit('opaque', {}, {id:'original'}, ['local'], async (journal, save) => {
    journal.destinations.local = {uncertain:true}; await save(); entered(); await wait;
    journal.destinations.local = {obsolete:true}; await save();
  });
  await inflight;
  const key = box.key('opaque'), row = await box.rows.row(key);
  assert.ok(await box.rows.cas(key, row.rev, {...row.value, until:0}));
  await peer.submit('opaque', {}, {id:'replacement'}, ['local'], async (journal, save) => {
    assert.equal(journal.envelope.id,'original');
    assert.equal(journal.destinations.local.uncertain,true);
    journal.destinations.local = {confirmed:true}; await save();
  });
  resume();
  await assert.rejects(first, {code:'stale_lease'});
  assert.deepEqual((await box.get('opaque')).destinations.local,{confirmed:true});
});

test('sessions open their enrolled principal bucket and isolate floors, receipts and submission lists',async t=>{
  const {ctx,config,mem}=mailboxFixture(t);
  const get=mailbox=>ctx('alice',{identity:{principal:'alice',mailbox}});
  const a=get('draft-one'),a2=get('draft-one'),b=get('draft-two');
  await a.state.markHandled('draft-one','message-one','ack');
  assert.equal(await a2.state.isHandled('draft-one','message-one'),true);
  assert.equal(await b.state.isHandled('draft-two','message-one'),false);
  await a.state.advanceFloor('draft-one','local',undefined,'cursor-one');
  assert.ok(await a2.state.floor('draft-one','local'));
  assert.notEqual(await b.state.floor('draft-two','local'),'cursor-one');
  await a.state.outbox('draft-one').submit('submission-one',{}, {id:'message-one'},[],async r=>r);
  assert.equal((await a2.state.outbox('draft-one').list()).length,1);
  assert.equal((await b.state.outbox('draft-two').list()).length,0);
  assert.deepEqual([...new Set(mem.opens.map(x=>x.name))],[mailboxBuckets(config.mailbox,'alice').mailbox]);
});

test('KVRows.leased preserves fn error when finally release fails and KVRecordSink partitions keys by status',async t=>{
  const {ctx,mem}=mailboxFixture(t);
  const a=ctx('alice');
  // Trigger a lease steal while fn is running, then throw a distinct error from fn: fn's error must not be masked by stale_lease.
  const box=a.state.outbox('alice');
  await assert.rejects(
    box.rows.leased('outbound.errtest',async()=>{
      const row=await box.rows.row('outbound.errtest');
      await box.rows.cas('outbound.errtest',row.rev,{owner:'stealer',until:Date.now()+60000,data:null});
      throw new Error('original-work-failure');
    }),
    /original-work-failure/,
  );

  // Partitioned record keys: done record moves out of records.pending.* into records.done.*.
  const env={id:'rec-part-1',from:'alice',to:'bob',marker:'HANDOFF',subject:'PROJ-9',body:'hi',thread:'PROJ-9',ts:new Date().toISOString()};
  const wrote=await a.sink.write(env);
  assert.equal(wrote.queued,true);
  const claimed=await a.sink.claim({limit:5});
  assert.equal(claimed.length,1);
  await a.sink.done(env.id,{ref:'comment-1',lease:claimed[0].lease});
  assert.equal((await a.sink.list('pending')).length,0);
  assert.equal((await a.sink.list('done')).length,1);
  assert.equal((await a.sink.get(env.id)).state,'done');
  assert.equal((await a.sink.write(env)).duplicate,true);
  assert.ok(mem.opens.length >= 2);
});

test('mailbox room merges keep archive state, references and monotonic activity', async (t) => {
  const { ctx } = mailboxFixture(t);
  const first = ctx('alice');
  const second = ctx('alice');
  const name = 'review';
  const archivedAt = '2025-01-02T00:00:00.000Z';
  assert.equal(await first.state.getRoom(name), null);
  assert.equal((await first.state.mergeRoom({
    name,
    state: 'active',
    refs: ['initial'],
    adapters: { local: 'local-room' },
  })).created, true);
  assert.equal((await second.state.mergeRoom({
    name,
    state: 'archived',
    archived_at: archivedAt,
    adapters: { nats: 'remote-room' },
  })).created, false);
  await first.state.mergeRoom({ name, state: 'active', archived_at: '2025-01-03T00:00:00.000Z' });
  const archived = await second.state.getRoom(name);
  assert.equal(archived.state, 'archived');
  assert.equal(archived.archived_at, archivedAt);
  assert.deepEqual(archived.adapters, { local: 'local-room', nats: 'remote-room' });
  assert.deepEqual(archived.refs, ['initial']);
  archived.refs.push('local-edit');
  assert.deepEqual((await first.state.listRooms({ state: 'archived' }))[0].refs, ['initial']);
  assert.deepEqual(await second.state.listRooms({ state: 'active' }), []);
  await first.state.touchRoom(name, archivedAt);
  await second.state.touchRoom(name, '2025-01-01T00:00:00.000Z');
  assert.equal(await first.state.lastActivity(name), archivedAt);
});

test('mailbox control events and durable dispositions remain consistent across clients', async (t) => {
  const { ctx } = mailboxFixture(t);
  const first = ctx('alice');
  const second = ctx('alice');
  const events = [];
  first.state.events = { emit: (event) => events.push(event) };
  first.state.scrubber = {
    redactDeep: ({ paused }) => ({ target: '[redacted]', paused }),
  };

  await first.state.setPaused('ALL', true);
  await first.state.setPaused('local', true);
  assert.equal(await second.state.isPaused('nats'), true);
  await first.state.setPaused('ALL', false);
  assert.equal(await second.state.isPaused('local'), true);
  assert.equal(await second.state.isPaused('nats'), false);
  assert.deepEqual(await second.state.pausedList(), ['local']);
  await first.state.setPaused('local', false);
  assert.deepEqual(await second.state.pausedList(), []);
  assert.deepEqual(events.map(({ type, actor, data }) => [type, actor, data]), [
    ['control.paused', 'alice', { target: '[redacted]', paused: true }],
    ['control.paused', 'alice', { target: '[redacted]', paused: true }],
    ['control.resumed', 'alice', { target: '[redacted]', paused: false }],
    ['control.resumed', 'alice', { target: '[redacted]', paused: false }],
  ]);

  const id = (await first.router.send({
    to: 'bob',
    marker: 'QUESTION',
    subject: 'Review request',
    body: 'Are you ready?',
  })).envelope.id;
  assert.equal(await second.state.isTimedOut('alice', id), false);
  assert.equal(await first.state.markTimedOut('alice', id), true);
  assert.equal(await second.state.markTimedOut('alice', id), false);
  assert.equal(await second.state.isTimedOut('alice', id), true);
  assert.equal(await first.state.rejection('alice', 'local', 'cursor'), null);
  assert.equal(await first.state.rejection('alice', 'local', 'cursor', 'invalid'), 'invalid');
  assert.equal(await second.state.rejection('alice', 'local', 'cursor', 'changed'), 'invalid');
});

test('mailbox reconnects after a failed first open and fences duplicate ACK intents', async (t) => {
  const { ctx, mem } = mailboxFixture(t);
  let attempts = 0;
  const first = ctx('alice', {
    connectMailbox: async (...args) => {
      attempts += 1;
      if (attempts === 1) throw new Error('fixture broker unavailable');
      return mem.connect(...args);
    },
  });
  await assert.rejects(first.state.isPaused('local'), /fixture broker unavailable/);
  assert.equal(await first.state.isPaused('local'), false);
  assert.equal(attempts, 2);
  assert.deepEqual(await first.state.health(), { ok: true, type: 'nats', agent: 'alice' });
  assert.equal(first.state.hasEnrollPending('alice'), false);

  const second = ctx('alice');
  const id = (await first.router.send({ to: 'bob', marker: 'QUESTION', subject: 'Retry review' })).envelope.id;
  const intent = { to: 'bob', marker: 'ACK', reply_to: id };
  const created = await Promise.all([
    first.state.queueAck('alice', id, intent),
    second.state.queueAck('alice', id, intent),
  ]);
  assert.equal(created.filter(Boolean).length, 1);
  assert.deepEqual(await first.state.pendingAcks('alice'), [intent]);
  await second.state.removeAck('alice', id);
  assert.deepEqual(await first.state.pendingAcks('alice'), []);
});

test('mailbox chooses default record backends when record type is absent', async (t) => {
  const { ctx, config } = mailboxFixture(t);
  delete config.record.type;
  const remote = ctx('alice');
  const remoteResult = await remote.router.send({
    to: 'bob',
    marker: 'PROGRESS',
    subject: 'PROJ-9',
    record: true,
  });
  assert.ok(await remote.sink.get(remoteResult.envelope.id));
  assert.equal(fs.existsSync(config.record.queue_dir), false);

  const offline = createContext({ config: { ...config, mailbox: undefined }, agent: 'alice' });
  t.after(() => offline.close());
  const offlineResult = await offline.router.send({
    to: 'bob',
    marker: 'PROGRESS',
    subject: 'PROJ-9',
    record: true,
  });
  assert.ok(await offline.sink.get(offlineResult.envelope.id));
  assert.equal(fs.existsSync(config.record.queue_dir), true);
  assert.equal(await offline.sink.get(remoteResult.envelope.id), null);
});

test('mailbox keeps detection cursors and one-shot notices consistent after a client restart', async (t) => {
  const { ctx } = mailboxFixture(t);
  const initial = ctx('alice');
  await initial.state.setFloor('alice', 'local', 'first');
  assert.equal(await initial.state.once('startup-notice'), true);
  await initial.state.putRoom({ name: 'new-room', state: 'active', refs: ['record'] });

  const reopened = ctx('alice');
  assert.equal(await reopened.state.floor('alice', 'local'), 'first');
  await reopened.state.advanceFloor('alice', 'local', 'first', undefined);
  assert.equal(await reopened.state.floor('alice', 'local'), 'first');
  await reopened.state.advanceFloor('alice', 'local', 'first', 'second');
  await initial.state.advanceFloor('alice', 'local', 'first', 'stale');
  assert.equal(await initial.state.floor('alice', 'local'), 'second');
  assert.equal(await reopened.state.once('startup-notice'), false);

  await reopened.state.putRoom({ name: 'new-room', adapters: { local: 'room-pointer' } });
  await reopened.state.putRoom({ name: 'empty-room', state: 'active' });
  assert.deepEqual((await initial.state.listRooms()).map(({ name, refs }) => [name, refs]), [
    ['empty-room', []],
    ['new-room', ['record']],
  ]);
  assert.deepEqual((await initial.state.getRoom('new-room')).adapters, { local: 'room-pointer' });
  assert.throws(() => mailboxBuckets({ bucket: 'invalid bucket' }, 'alice'), { code: 'bad_key' });
  await assert.rejects(initial.state.getRoom('invalid room'), { code: 'bad_key' });
});

test('a mailbox without a session identity reports health and rejects scoped reads', async (t) => {
  const { ctx } = mailboxFixture(t);
  const anonymous = ctx(null);
  assert.equal((await anonymous.state.health()).agent, null);
  await assert.rejects(anonymous.state.floor('alice', 'local'), { code: 'mailbox_identity' });
  const events = [];
  const first = ctx('alice', { events: { emit: (event) => events.push(event) } });
  await first.state.setPaused('local', true);
  assert.deepEqual(events[0].data, { target: 'local', paused: true });
  assert.match(mailboxBuckets({}, 'alice').mailbox, /^AGENT_BUS_MAILBOX_[0-9a-f]{32}$/);
  assert.deepEqual(await first.state.claimAnnouncements('alice', [{ group: [] }], 0), []);

  await first.state.mergeRoom({ name: 'new-archive', state: 'archived' });
  assert.deepEqual((await first.state.getRoom('new-archive')).refs, []);
  assert.equal((await first.state.getRoom('new-archive')).archived_at, null);
});
