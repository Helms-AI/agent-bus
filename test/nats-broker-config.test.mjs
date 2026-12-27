import assert from 'node:assert/strict';
import {execFileSync} from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {randomBytes} from 'node:crypto';
import {test} from 'node:test';
import {NatsAdapter} from '../lib/adapters/nats.mjs';
import {provisionNatsStreams,serveNatsAuthority} from '../lib/adapters/nats-authority.mjs';
import {mk} from './helpers/conformance.mjs';
import {DEFAULTS} from '../lib/config.mjs';
import {identityDirectory} from '../lib/identity-directory.mjs';
import {createMailbox,mailboxBuckets} from '../lib/mailbox.mjs';
import {clientSettings,inboxPrefixFor,loginGrants,passwordVariable,renderBrokerConfig,checkSpec} from '../lib/nats-broker-config.mjs';
import {openJetStream} from '../lib/nats-client.mjs';
import {NatsProtocolStore} from '../lib/protocol-storage.mjs';
import {binary,freePort,startBrokerOnConfig} from './helpers/nats-server.mjs';

// The generated broker configuration and certificate script, run as a deployment would: TLS from a private CA,
// passwords from the environment, a provisioning login, then the authority and two people on their own logins.

const here=import.meta.dirname, makeCerts=path.join(here,'../deploy/nats/make-certs.sh');
const spec=(dir)=>({
  namespace:'bus',tls:{cert_file:path.join(dir,'certs/server.pem'),key_file:path.join(dir,'certs/server.key')},store_dir:path.join(dir,'data'),
  people:[{login:'alice',agents:['alice'],publisher:true},{login:'bob',agents:['bob']}],
});

test('the rendered configuration names no password and every login has a variable',()=>{
  const text=renderBrokerConfig(spec('/tmp/x'));
  for (const login of ['ops','authority','alice','bob']) assert.match(text,new RegExp('password: \\$'+passwordVariable(login)+'[ ,]'));
  assert.doesNotMatch(text,/password: "/);
  const aliceLine=text.split('\n').find(l=>l.includes('user: "alice"'));
  assert.ok(!aliceLine.includes('"bus.events"'),'publisher does not receive direct event journal publish rights');
  assert.ok(!aliceLine.includes('ABUS_bus'),'publisher does not receive direct event stream read rights');
  assert.deepEqual(clientSettings(spec('/tmp/x')).bob,{inbox_prefix:'_INBOX.bob',agents:{bob:'626f62'}});
});

test('a spec with several namespaces gives every login the grants for each, and refuses a repeated or malformed name',()=>{
  const two={...spec('/tmp/x'),namespace:undefined,namespaces:['bus','standby']};
  const text=renderBrokerConfig(two);
  for (const ns of ['bus','standby']) {
    assert.match(text,new RegExp(ns+'\\.rpc\\.'),'the authority may read '+ns+' requests');
    assert.match(text,new RegExp(ns+'\\.wake\\.626f62'),'bob hears wake-ups on '+ns);
    assert.match(text,new RegExp('ABNONCE_'+ns),'the authority reaches the '+ns+' nonce stream');
  }
  assert.equal(checkSpec(two).namespace,'bus','the first namespace stays the default');
  assert.throws(()=>checkSpec({...two,namespaces:['bus','bus']}),/different names/);
  assert.throws(()=>checkSpec({...two,namespaces:['bad name']}),/not a valid name/);
});

test('a spec with a duplicate login, a reserved login, two publishers or a relative path is refused',()=>{
  const base=spec('/tmp/x');
  assert.throws(()=>checkSpec({...base,people:[...base.people,{login:'bob',agents:['bob2']}]}),/twice/);
  assert.throws(()=>checkSpec({...base,people:[{login:'ops',agents:['x']}]}),/ops or authority/);
  assert.throws(()=>checkSpec({...base,people:base.people.map(p=>({...p,publisher:true}))}),/only one login/);
  assert.throws(()=>checkSpec({...base,tls:{cert_file:'server.pem',key_file:'/k'}}),/absolute/);
  assert.throws(()=>checkSpec({...base,people:[{login:'alice',agents:['a']},{login:'bob',agents:['a']}]}),/two logins/);
  assert.throws(()=>checkSpec({...base,people:[{login:'foo-bar',agents:['a']},{login:'foo_bar',agents:['b']}]}),/collides/);
  assert.throws(()=>checkSpec({...base,port:0}),/port/);
  assert.throws(()=>checkSpec({...base,port:70000}),/port/);
});

test('supports extension role logins (tap and bridge) in loginGrants, renderBrokerConfig, and clientSettings', () => {
  const extSpec = {
    ...spec('/tmp/x'),
    people: [
      ...spec('/tmp/x').people,
      { login: 'tap-audit', role: 'extension' },
    ],
    extensions: [
      { login: 'slack-bridge', bridge: true, agents: ['bob'] },
      { login: 'wild-bridge', bridge: true },
    ],
  };
  const grants = loginGrants(extSpec);
  assert.deepEqual(grants['tap-audit'].publish.allow, ['$JS.API.STREAM.INFO.ABUS_bus', '$JS.API.STREAM.MSG.GET.ABUS_bus']);
  assert.deepEqual(grants['tap-audit'].subscribe.allow, ['_INBOX.tap_audit.>', 'bus.events', 'bus.presence.*']);

  const bobTok = Buffer.from('bob').toString('hex');
  assert.ok(grants['slack-bridge'].publish.allow.includes('$JS.API.STREAM.INFO.ABUS_bus'));
  assert.ok(grants['slack-bridge'].publish.allow.includes(`bus.rpc.${bobTok}`));
  assert.ok(grants['slack-bridge'].subscribe.allow.includes(`bus.reply.${bobTok}.*`));
  assert.ok(grants['slack-bridge'].publish.allow.includes('$KV.AGENT_BUS_IDENTITIES.>'));
  assert.ok(grants['slack-bridge'].subscribe.allow.includes('$KV.AGENT_BUS_PROTOCOL.versions.*'));
  assert.equal(grants['slack-bridge'].publish.allow.includes('bus.events'), false);
  assert.equal(grants['slack-bridge'].publish.allow.includes('$KV.AGENT_BUS_PROTOCOL.>'), false);

  assert.ok(grants['wild-bridge'].publish.allow.includes('bus.rpc.*'));
  assert.ok(grants['wild-bridge'].subscribe.allow.includes('bus.reply.>'));

  const rendered = renderBrokerConfig(extSpec);
  for (const login of ['tap-audit', 'slack-bridge', 'wild-bridge']) {
    assert.match(rendered, new RegExp(`user: "${login}", ` + 'password: \\$' + passwordVariable(login)));
  }
  const settings = clientSettings(extSpec);
  assert.deepEqual(settings['tap-audit'], { role: 'extension', bridge: false, inbox_prefix: '_INBOX.tap_audit' });
  assert.deepEqual(settings['slack-bridge'], { role: 'extension', bridge: true, inbox_prefix: '_INBOX.slack_bridge', agents: { bob: bobTok } });

  // Validation rejects invalid extension specs
  assert.throws(() => checkSpec({ ...spec('/tmp/x'), extensions: [{ login: 'bad-pub', publisher: true }] }), /publish the protocol/);
  assert.throws(() => checkSpec({ ...spec('/tmp/x'), extensions: [{ login: 'alice' }] }), /listed twice/);
  assert.throws(() => checkSpec({ ...spec('/tmp/x'), extensions: [{ login: 'bad-ns', namespaces: ['missing'] }] }), /subset/);
  assert.throws(() => checkSpec({ ...spec('/tmp/x'), people: [{ login: 'x', role: 'unknown', agents: ['a'] }] }), /unknown role/);
});

test('the generated broker serves two people and the authority over TLS, each on its own grants',{skip:!binary,timeout:90000},async t=>{
  const dir=fs.mkdtempSync(path.join(os.tmpdir(),'agent-bus-deploy-'));
  const pw=Object.fromEntries(['ops','authority','alice','bob'].map(l=>[l,randomBytes(18).toString('hex')]));
  const env=Object.fromEntries(Object.entries(pw).map(([l,v])=>[passwordVariable(l),v]));
  execFileSync(makeCerts,[path.join(dir,'certs'),'127.0.0.1'],{stdio:'pipe'});
  const port=await freePort(), conf=path.join(dir,'nats-server.conf');
  fs.writeFileSync(conf,renderBrokerConfig({...spec(dir),port}),{mode:0o600});
  const broker=await startBrokerOnConfig(conf,env);
  const servers=['tls://127.0.0.1:'+port], ca=path.join(dir,'certs/ca.pem'), buckets={mailbox:'AGENT_BUS_MAILBOX',identity:'AGENT_BUS_IDENTITIES',protocol:'AGENT_BUS_PROTOCOL'};
  const login=name=>({servers,tls:{ca_file:ca},user_env:'U',password_env:'P',timeout_ms:2500,inbox_prefix:inboxPrefixFor(name)});
  const envOf=name=>({U:name,P:pw[name]});
  const closers=[];
  t.after(async()=>{for (const close of closers.reverse()) await close().catch(()=>{});await broker.stop();fs.rmSync(dir,{recursive:true,force:true});});

  // A client that does not trust the broker's CA, and a wrong password, are both refused before any grant is in play.
  await assert.rejects(openJetStream({servers,user_env:'U',password_env:'P',timeout_ms:1500},{env:envOf('alice')}));
  await assert.rejects(openJetStream({...login('alice')},{env:{U:'alice',P:'wrong'}}));

  // The operator's pass with the ops login only: both streams, then every bucket.
  const ops={...login('ops'),inbox_prefix:undefined,namespace:'bus'};
  assert.deepEqual(await provisionNatsStreams({config:ops,env:envOf('ops')}),{event_stream:'ABUS_bus',nonce_stream:'ABNONCE_bus'});
  const conn=await openJetStream(ops,{env:envOf('ops')});
  for (const a of ['alice','bob']) for (const name of Object.values(mailboxBuckets({bucket:buckets.mailbox},a))) await conn.kv(name,{create:true});
  await conn.kv(buckets.identity,{create:true});await conn.kv(buckets.protocol,{create:true});
  await conn.close();

  // The authority on its own login with no create rights.
  const controller=new AbortController();
  let ready;const started=new Promise(r=>{ready=r;});
  const running=serveNatsAuthority({config:{...login('authority'),namespace:'bus',provision:false,admins:['alice']},env:envOf('authority'),signal:controller.signal,onReady:ready});
  await Promise.race([started,running.then(()=>{throw Error('authority stopped before startup');})]);
  closers.push(async()=>{controller.abort();await running;});

  // Alice sends to bob over the authority; bob reads it. A private room works for the two of them.
  const adapter=name=>{const ad=new NatsAdapter({agent:name,config:{servers,tls:{ca_file:ca},namespace:'bus',user_env:'U',password_env:'P',poll_ms:50,rpc_timeout_ms:3500},env:envOf(name)});closers.push(()=>ad.close());return ad;};
  const alice=adapter('alice'),bob=adapter('bob');
  const hello=mk({from:'alice',to:'bob',body:'hello over tls'});
  await alice.send(hello);
  assert.deepEqual((await bob.history()).map(x=>x.envelope.id),[hello.id]);
  await alice.createRoom({name:'office',private:true});
  await alice.invite('office',['bob']);
  await bob.join('office');
  assert.deepEqual((await alice.members('office')).members?.length ?? (await alice.members('office')).length,2);

  // Mailbox: each person keeps state in their own bucket and cannot touch the other's.
  const mailbox=(name,as=name)=>{
    const config=structuredClone(DEFAULTS);config.agent=as;config.root=fs.mkdtempSync(path.join(dir,'root-'));config.record.queue_dir=path.join(config.root,'records');
    config.mailbox={type:'nats',...login(name),bucket:buckets.mailbox,provision:false};
    const box=createMailbox({config,agent:as,env:envOf(name)});closers.push(()=>box.close());return box;
  };
  const aliceBox=mailbox('alice'),bobBox=mailbox('bob');
  await aliceBox.state.markHandled('alice','m1','ack');
  assert.equal(await aliceBox.state.isHandled('alice','m1'),true);
  await bobBox.state.markHandled('bob','m1','ack');
  await assert.rejects(mailbox('bob','alice').state.markHandled('alice','m2','ack'),/Permissions Violation/);

  // Identity directory: both read and record.
  const directory=name=>identityDirectory({...structuredClone(DEFAULTS),identity:{directory:{type:'nats',...login(name),bucket:buckets.identity,provision:false}}},envOf(name));
  await directory('alice').change('registrations',()=>({rows:['alice']}));
  assert.deepEqual(await directory('bob').read('registrations'),{rows:['alice']});

  // Protocol registry: the publisher writes; the other person reads and writes only receipts.
  const store=name=>{const st=new NatsProtocolStore({config:{...login(name),bucket:buckets.protocol,provision:false},env:envOf(name)});closers.push(()=>st.close());return st;};
  const seq=n=>String(n).padStart(12,'0'),session='c'.repeat(64);
  assert.equal(await store('alice').create('versions.'+seq(1),{n:1}),true);
  assert.deepEqual(await store('bob').read('versions.'+seq(1)),{n:1});
  assert.deepEqual(await store('bob').receipt('receipts.'+session+'.'+seq(1),{status:'loaded'},()=>false),{status:'loaded'});
  await assert.rejects(store('bob').create('versions.'+seq(2),{n:2}),/Permissions Violation/);
});
