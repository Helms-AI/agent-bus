import assert from 'node:assert/strict';
import fs from 'node:fs';
import path from 'node:path';
import {randomUUID} from 'node:crypto';
import {test} from 'node:test';
import {createContext} from '../lib/context.mjs';
import {DEFAULTS} from '../lib/config.mjs';
import {createEnvelope} from '../lib/envelope.mjs';
import {ensureIdentity} from '../lib/identity.mjs';
import {protocolRuntime} from '../lib/protocol-runtime.mjs';
import {builtinProtocol} from '../lib/protocol-bundle.mjs';
import {initProtocolKeys} from '../lib/protocol-registry.mjs';
import {protocolBarrier} from '../lib/adapters/nats-authority.mjs';
import {agentToken} from '../lib/adapters/nats-subjects.mjs';
import {createCurve} from '../lib/vendor/nats-sdk.mjs';
import {binary,natsFixture} from './helpers/nats-server.mjs';

const message=(extra={})=>createEnvelope({from:'agent-a',to:'agent-b',marker:'PROGRESS',subject:'Review',body:'update',...extra});
const configFor=(f,home)=>({...structuredClone(DEFAULTS),root:path.join(f.root,home),routes:['nats'],adapters:{nats:{...f.configs,type:'nats'}},
  record:{...DEFAULTS.record,queue_dir:path.join(f.root,home,'records')},protocol:{publishers:['agent-d']}});

test('NATS fences an already-checked enqueue, rejects stale room controls and recovers a staged activation and original receipts', {skip:!binary,timeout:30000},async()=>{
  const f=await natsFixture();
  const directory=path.join(f.root,'identities');
  fs.mkdirSync(directory,{mode:0o700});
  const config=configFor(f,'admin');
  config.agent='agent-d';
  config.identity={directory,collision_policy:'name'};
  const env=f.envFor('agent-d');
  const makeSession=async (actor,home)=>{
    const cfg=configFor(f,home);
    cfg.agent=actor;cfg.identity=config.identity;
    const actorEnv={...f.envFor(actor),HOME:cfg.root,AGENT_BUS_CONNECTION_ID:home};
    const identity=await ensureIdentity({config:cfg,principal:actor,host:'codex',session:home,title:home,cwd:f.root,env:actorEnv});
    return {cfg,identity,env:actorEnv};
  };
  const sa=await makeSession('agent-a','sess-a');
  const sb=await makeSession('agent-b','sess-b');
  const sd=await makeSession('agent-d','sess-d');
  const registry={
    agents:{
      'agent-a':{may_send:'*',identity_devices:[sa.identity.device]},
      'agent-b':{may_send:'*',identity_devices:[sb.identity.device]},
      'agent-d':{may_send:'*',identity_devices:[sd.identity.device]},
    },
    roles:{},
  };
  config.registry=registry;
  for(const s of [sa,sb,sd]){s.cfg.registry=registry;await s.identity.refresh();}
  const {NatsAdapter}=await import('../lib/adapters/nats.mjs');
  const a=new NatsAdapter({agent:sa.identity.mailbox,principal:'agent-a',identity:sa.identity,config:f.configs,env:sa.env});
  const b=new NatsAdapter({agent:sb.identity.mailbox,principal:'agent-b',identity:sb.identity,config:f.configs,env:sb.env});
  const gate=Promise.withResolvers(), seen=Promise.withResolvers();
  let guard=false, runtime, publisher;
  try {
    const rawLegacy=message({id:'before-protocol'});
    await f.adapters.a.send(rawLegacy);
    initProtocolKeys({config});
    runtime=await protocolRuntime({config,env,identity:sd.identity});
    publisher=await protocolRuntime({config,env,identity:sd.identity,beforeActivate:async stage=>{
      await protocolBarrier(config,sd.env,sd.identity)(stage);
      throw Error('simulated publisher restart after journal fence');
    }});
    const first=await runtime.registry.current();
    const snapshot=await runtime.prepare(message({id:'original'}));
    const inFlight=await runtime.prepare(message({id:'racing'}));
    await f.stopAuthority();
    await f.startAuthority(config,{registry:{
      async current(){
        const head=await runtime.registry.current();
        if(guard){guard=false;seen.resolve();await gate.promise;}
        return head;
      },
      get:rev=>runtime.registry.get(rev),
    }});
    // Unsigned RPCs are strictly refused when the authority runs with busConfig.
    const unsigned=f.make('agent-a');
    await assert.rejects(unsigned.rpc('health'),{code:'identity'});
    a.setProtocol(runtime);
    await a.send(snapshot);
    await a.createRoom({name:'current',private:false});
    const unversioned=message({id:'new-unversioned'});
    await assert.rejects(a.send(unversioned),{code:'protocol_stale'});
    guard=true;
    const pending=a.send(inFlight);
    const staleRejected=assert.rejects(pending,{code:'protocol_staged'});
    await seen.promise;
    const bundle={...builtinProtocol,id:'review-v1',fields:{checked:{type:'boolean'}},rules:{'REVIEW-COMPLETE':{required:['fields.checked']}}};
    await assert.rejects(publisher.registry.publish(bundle,{actor:'agent-d',expectedRevision:first.revision}),/simulated publisher restart/);
    gate.resolve();
    await staleRejected;
    assert.equal((await runtime.registry.current()).sequence,0);
    await assert.rejects(a.createRoom({name:'during-cutover'}),{code:'protocol_staged'});
    assert.equal((await a.send(snapshot)).duplicate,true);
    // An unauthorized agent cannot install a protocol barrier via RPC.
    const stagedProof=await runtime.registry.stagedProof();
    const stagedMeta=await runtime.registry.staged();
    const proposed = { ...stagedMeta, bundle: stagedProof.activation.bundle };
    await assert.rejects(a.rpc('protocol_barrier', { previous: first, next: proposed, staged: stagedProof }), {
      code: 'protocol_forbidden',
    });
    const admin = new NatsAdapter({
      agent: sd.identity.mailbox, principal: 'agent-d', identity: sd.identity, config: f.configs, env: sd.env,
    });
    try {
      await assert.rejects(admin.rpc('protocol_barrier', { previous: first, next: proposed, staged: null }), {
        code: 'protocol_invalid', message: /invalid staged/i,
      });
      await assert.rejects(admin.rpc('protocol_barrier', {
        previous: first, next: proposed, staged: { ...stagedProof, signature: Buffer.alloc(64).toString('base64') },
      }), { code: 'protocol_invalid', message: /signature failed verification/ });
      await assert.rejects(admin.rpc('protocol_barrier', {
        previous: first, next: { ...proposed, sequence: proposed.sequence + 1 }, staged: stagedProof,
      }), { code: 'protocol_invalid', message: /invalid staged/i });
      assert.equal((await runtime.registry.current()).revision, first.revision);
    } finally {
      await admin.close();
    }
    const next=await runtime.registry.resume({actor:'agent-d',expectedRevision:first.revision});
    assert.equal(next.sequence,1);
    await f.addReplica(config);
    const duplicate=await a.send(snapshot);
    assert.equal(duplicate.duplicate,true);
    await assert.rejects(a.send(snapshot,{recipients:['agent-c']}),{code:'protocol_stale'});
    await assert.rejects(a.send({...snapshot,body:'different'}),{code:'submission_conflict'});
    const raw=new NatsAdapter({agent:sa.identity.mailbox,principal:'agent-a',identity:sa.identity,config:f.configs,env:sa.env});
    try {
      await assert.rejects(raw.rpc('create',{name:'stale-room',subject:null,purpose:'',private:false,protocol:snapshot.protocol}),{code:'protocol_stale'});
      await assert.rejects(raw.rpc('join',{name:'current'}),{code:'protocol_stale'});
      const revised=await runtime.prepare(message({marker:'REVIEW-COMPLETE',protocol_fields:{checked:false}}));
      await assert.rejects(raw.send(createEnvelope({...revised,id:'invalid',protocol_fields:{}})),{code:'protocol_rule'});
      await a.send(revised);
      assert.equal((await a.createRoom({name:'after-cutover'})).created,true);
      const inbox=await b.history();
      assert.deepEqual(inbox.map(x=>x.envelope.id),[rawLegacy.id,snapshot.id,revised.id]);
      assert.equal(b.verifiedLegacy(inbox[0].raw),true);
      assert.equal(b.verifiedLegacy(inbox[2].raw),false);
    } finally {await raw.close();}
    await f.stopAuthority();
    await f.startAuthority();
    await assert.rejects(f.adapters.a.createRoom({ name: 'without-trusted-registry' }), {
      code: 'protocol_revision', message: /trusted protocol registry/,
    });
  } finally {gate.resolve();await a.close();await b.close();await publisher?.close();await runtime?.close();await f.cleanup();}
});

test('two named sessions share their enrolled login while separate rooms, sealed history and one-time RPC proofs survive multiple authorities', {skip:!binary,timeout:30000},async()=>{
  const f=await natsFixture();
  const clients=[];
  try {
    const directory=path.join(f.root,'identities');
    fs.mkdirSync(directory,{mode:0o700});
    const service=configFor(f,'service');
    service.identity={directory,collision_policy:'separate'};
    const makeIdentity=async (actor,title,host) => {
      const config=configFor(f,title);
      config.agent=actor;config.identity=service.identity;
      const env={...f.envFor(actor),HOME:config.root,AGENT_BUS_CONNECTION_ID:title};
      const identity=await ensureIdentity({config,principal:actor,host,session:title,title,cwd:f.root,env});
      return {config,identity,env};
    };
    const alpha=await makeIdentity('agent-a','alpha','codex'), sibling=await makeIdentity('agent-a','other-alpha','claude'), beta=await makeIdentity('agent-b','beta','claude');
    const agents={'agent-a':{may_send:'*',identity_devices:[alpha.identity.device,sibling.identity.device]},'agent-b':{may_send:'*',identity_devices:[beta.identity.device]}};
    service.registry={agents,roles:{}};
    for(const binding of [alpha,sibling,beta]){
      binding.config.registry=service.registry;
      await binding.identity.refresh();
      const ctx=createContext(binding);
      clients.push(ctx);
    }
    const [a,s,b]=clients.map(c=>c.router);
    const ad=clients[0].adapters.get('nats'), other=clients[1].adapters.get('nats');
    await f.stopAuthority();await f.startAuthority(service);await f.addReplica(service);
    const room=await a.createRoom({name:'review-team',private:true});
    assert.equal(room.room.owner,alpha.identity.mailbox);
    const invitation=await a.invite(room.room.name,['beta']);
    assert.equal(invitation[0].invite_sent,true);
    assert.equal((await b.listRooms())[0].name,room.room.name);
    await b.join(room.room.name);
    assert.deepEqual(await s.listRooms(),[]);
    const mailed=await b.send({to:'alpha',marker:'PROGRESS',subject:'Private work',body:'separate private history'});
    const nc=(await other.connect()).nc, prefix=ad.paths.reply+agentToken('agent-a')+'.';
    const spy=nc.subscribe(prefix+'*',{max:1});
    await nc.flush();
    assert.deepEqual((await ad.history()).filter(m=>m.envelope.marker==='PROGRESS').map(m=>m.envelope.id),[mailed.envelope.id]);
    const intercepted=JSON.parse(Buffer.from((await spy[Symbol.asyncIterator]().next()).value.data).toString());
    const wrong=createCurve();
    assert.ok(intercepted.sealed && !JSON.stringify(intercepted).includes('separate private history'));
    assert.equal(wrong.open(Buffer.from(intercepted.sealed,'base64'),intercepted.response_key),null);
    assert.equal((await other.history()).length,0);
    const reply=prefix+randomUUID().replaceAll('-',''), input={};
    const response_key=wrong.getPublicKey(), op='list';
    const proof=alpha.identity.signBusOperation('agent-a',op,{input,reply,response_key});
    const req={v:1,op,input,response_key,endpoint:alpha.identity.mailbox,proof};
    const call=async payload=>{
      const sub=nc.subscribe(reply,{max:1});
      nc.publish(ad.paths.rpc+agentToken('agent-a'),Buffer.from(JSON.stringify(payload)),{reply});
      return JSON.parse(Buffer.from((await sub[Symbol.asyncIterator]().next()).value.data).toString());
    };
    assert.equal((await call({...req,endpoint:sibling.identity.mailbox})).error.code,'identity');
    assert.ok((await call(req)).sealed);
    assert.equal((await call(req)).error.code,'operation_replayed');
    wrong.clear();
    assert.equal((await a.members(room.room.name)).length,2);
    await b.leave(room.room.name);assert.deepEqual(await b.listRooms(),[]);
    assert.equal((await a.archive(room.room.name)).state,'archived');
  } finally {await Promise.all(clients.map(c=>c.close()));await f.cleanup();}
});
