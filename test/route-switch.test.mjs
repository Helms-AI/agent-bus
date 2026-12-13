import assert from 'node:assert/strict';
import {spawn,spawnSync} from 'node:child_process';
import {once} from 'node:events';
import {setTimeout as delay} from 'node:timers/promises';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {test} from 'node:test';
import {effectiveRoutes} from '../lib/routes.mjs';
import {validateBundle} from '../lib/protocol-bundle.mjs';
import {watchInbox} from '../lib/watch.mjs';

// A signed `protocol switch` moves every agent that follows the protocol to other routes, chosen from the adapters
// each machine already has configured. These tests run real CLI processes against a shared signed registry.

const plugin=path.resolve(import.meta.dirname,'..');
const cli=path.join(plugin,'scripts','agent-bus'), hook=path.join(plugin,'hooks','session-start.mjs');

function world(t,{readerRoutes=['local','standby']}={}) {
  const dir=fs.mkdtempSync(path.join(os.tmpdir(),'bus-switch-'));t.after(()=>fs.rmSync(dir,{recursive:true,force:true}));
  const shared=path.join(dir,'registry'),identities=path.join(dir,'identities'),workspace=path.join(dir,'work');
  for(const d of [shared,identities,workspace])fs.mkdirSync(d);
  const pub=path.join(dir,'public.pem'),transport={local:path.join(dir,'old-provider'),standby:path.join(dir,'new-provider')};
  const profiles={};
  for(const agent of ['admin','reader','legacy']) {
    const home=path.join(dir,agent);fs.mkdirSync(home);
    const adapters=agent==='legacy'?{local:{type:'local',root:transport.local}}:{local:{type:'local',root:transport.local},standby:{type:'local',root:transport.standby}};
    const config={agent,root:path.join(home,'state'),routes:['local'],adapters,
      identity:{directory:identities},registry:{agents:{admin:{may_send:'*'},reader:{may_send:'*'},legacy:{may_send:'*'}}},
      protocol:{registry:{type:'filesystem',directory:shared},publishers:['admin'],public_key_file:pub,signing_key_file:path.join(home,'signing.pem')}};
    const configFile=path.join(home,'config.json');
    const env={HOME:home,PATH:process.env.PATH,AGENT_BUS_CONFIG:configFile,AGENT_BUS_HOST:'codex',
      AGENT_BUS_SESSION_ID:agent+'-one',AGENT_BUS_CONNECTION_ID:agent+'-connection',AGENT_BUS_PLUGIN_ROOT:plugin};
    profiles[agent]={config,configFile,env};
  }
  const write=()=>{for(const p of Object.values(profiles))fs.writeFileSync(p.configFile,JSON.stringify(p.config));};
  write();
  const execute=(agent,args,input,entry=cli)=>{
    const child=spawnSync(process.execPath,[entry,...args],{env:profiles[agent].env,cwd:workspace,input:typeof input==='string'?input:input===undefined?undefined:JSON.stringify(input),encoding:'utf8',timeout:20000,maxBuffer:3*1024*1024});
    assert.ifError(child.error);
    return {code:child.status,out:child.stdout.trim(),err:child.stderr.trim()};
  };
  const cmd=(agent,args,input)=>{const r=execute(agent,['--json',...args],input);try{return {...r,value:JSON.parse(r.out)};}catch{return {...r,value:null};}};
  const ok=(agent,args,input)=>{const r=cmd(agent,args,input);assert.equal(r.code,0,r.err||r.out);assert.ok(r.value,r.out);return r.value;};
  const launched=agent=>{const r=execute(agent,['codex'],{session_id:agent+'-one',hook_event_name:'SessionStart',cwd:workspace},hook);assert.equal(r.code,0,r.err);};
  for(const agent of Object.keys(profiles)){
    const device=ok(agent,['identity','status']).device;
    for(const p of Object.values(profiles))p.config.registry.agents[agent].identity_devices=[device];
  }
  write();
  ok('admin',['protocol','init']);
  for(const agent of Object.keys(profiles))launched(agent);
  const address=agent=>ok(agent,['identity','status']).address;
  const files=root=>fs.existsSync(root)?fs.readdirSync(root,{recursive:true}).filter(f=>fs.statSync(path.join(root,f)).isFile()).length:0;
  return {cmd,ok,address,files,transport,shared,profiles,write};
}

test('a signed switch moves senders and readers to the standby route, refuses non-publishers, and can be cleared',t=>{
  const w=world(t);
  const reader=w.address('reader');
  const before=w.ok('admin',['send',reader,'QUESTION','first','before the switch']);
  assert.deepEqual(before.delivered.map(d=>d.adapter),['local']);
  assert.ok(w.files(w.transport.local)>0);assert.equal(w.files(w.transport.standby),0);
  assert.equal(w.ok('reader',['status']).route_source,'config');
  w.ok('admin',['room','create','work-proj-1','--public']);
  w.ok('admin',['room','invite','work-proj-1','reader']);
  w.ok('reader',['room','join','work-proj-1']);
  assert.deepEqual(w.ok('admin',['send','work-proj-1','STATUS','one','in the room']).delivered.map(d=>d.adapter),['local']);

  // Only the publisher may switch; the reader holds no signing key and an unknown route is refused.
  assert.equal(w.cmd('reader',['protocol','switch','standby']).value.code,'protocol_forbidden');
  assert.equal(w.cmd('admin',['protocol','switch','nowhere']).value.code,'usage');
  const head=w.ok('admin',['protocol','show']);
  const switched=w.ok('admin',['protocol','switch','standby']);
  assert.equal(switched.sequence,head.sequence+1);
  assert.deepEqual(switched.bundle.routes,['standby']);
  assert.ok(switched.bundle.capabilities.includes('routes-v1'));

  // The reader's next command, with no restart and no config change, uses the standby route.
  const status=w.ok('reader',['status']);
  assert.deepEqual(status.routes,['standby']);assert.equal(status.route_source,'protocol');assert.deepEqual(status.local_routes,['local']);
  const after=w.ok('admin',['send',reader,'QUESTION','second','after the switch']);
  assert.deepEqual(after.delivered.map(d=>d.adapter),['standby']);
  const inbox=w.ok('reader',['inbox']);
  assert.deepEqual(inbox.map(m=>[m.subject,m.adapter]),[['second','standby']],'a hard cut: what was unread on the old route stays there');
  assert.ok(w.files(w.transport.standby)>0);
  // The room was made on the old route only, so it cannot carry messages until it is made again on the new one.
  assert.equal(w.cmd('admin',['send','work-proj-1','STATUS','two','after the switch']).value.code,'room_route_inactive');

  // A machine that has no `standby` adapter keeps its local routes, and status says why.
  const legacy=w.ok('legacy',['status']);
  assert.deepEqual(legacy.routes,['local']);assert.deepEqual(legacy.route_missing,['standby']);assert.equal(legacy.route_unmet,true);

  // Clearing returns everyone to their own routes.
  w.ok('admin',['protocol','switch','--clear']);
  assert.deepEqual(w.ok('reader',['status']).routes,['local']);
  assert.equal(w.ok('reader',['status']).route_source,'config');
});

test('a bundle with routes must list the routes-v1 capability and plain route names',()=>{
  const base={schema:1,id:'x',title:'t',instructions:'',allow_other_markers:true,capabilities:['routes-v1'],fields:{},rules:{}};
  assert.deepEqual(validateBundle({...base,routes:['nats','slack']}).routes,['nats','slack']);
  assert.throws(()=>validateBundle({...base,capabilities:[],routes:['nats']}),/routes-v1/);
  assert.throws(()=>validateBundle({...base,routes:[]}),/at least one route/);
  assert.throws(()=>validateBundle({...base,routes:['https://elsewhere.example']}),/Invalid routes/);
  assert.throws(()=>validateBundle({...base,routes:['a','a']}),/Invalid routes/);
});

test('effective routes: the protocol chooses only among locally configured adapters',()=>{
  const config={routes:['local'],adapters:{local:{},nats:{},slack:{}}};
  assert.deepEqual(effectiveRoutes(config,null),{routes:['local'],source:'config',missing:[],unmet:false});
  assert.deepEqual(effectiveRoutes(config,['nats','teams']),{routes:['nats'],source:'protocol',missing:['teams'],unmet:false});
  assert.deepEqual(effectiveRoutes(config,['teams']),{routes:['local'],source:'config',missing:['teams'],unmet:true});
});

test('a running watcher drops the old route and listens on the new one when the protocol changes',async()=>{
  const subs=[];
  const adapter=name=>({name,subscribe:async(_f,nudge)=>{const sub={name,closed:false,nudge,close(){sub.closed=true;}};subs.push(sub);return sub;}});
  let routes=['old'],protocolChange;
  const router={
    config:{routes:['old']},adapters:new Map([['old',adapter('old')],['new',adapter('new')]]),self:'me',
    state:{isPaused:async()=>false},addressFor:()=>'me',activeRoutes:async()=>routes,
    protocol:{watch:async onChange=>{protocolChange=onChange;return {close(){}};}},
    nextAnnouncements:async()=>({messages:[],rejected:[],errors:[],next_wake:null}),
  };
  const controller = new AbortController();
  const active = [];
  const errors = [];
  await watchInbox(router, {
    signal: controller.signal,
    deadline: Date.now() + 10_000,
    onError: (error) => errors.push(error),
    onReady() {
      routes = ['new'];
      void protocolChange({ revision: 'r2' });
    },
    onRead() {
      // Capture live subscriptions before shutdown closes the remaining route.
      active.push(subs.filter((sub) => !sub.closed).map((sub) => sub.name));
      if (active.length === 2) controller.abort();
    },
  });
  assert.deepEqual(errors, []);
  assert.deepEqual(active, [['old'], ['new']]);
  assert.deepEqual(subs.map((sub) => sub.name), ['old', 'new']);
  assert.ok(subs.every((sub) => sub.closed));
});

test('over a real JetStream registry, a switch published by one device reaches another device and moves it',{skip:!process.env.AGENT_BUS_NATS_SERVER,timeout:60000},async t=>{
  const w=world(t);
  const dir=path.dirname(w.shared), server=path.join(dir,'nats');
  fs.mkdirSync(server);
  const p=spawn(process.env.AGENT_BUS_NATS_SERVER,['-js','-a','127.0.0.1','-p','-1','--ports_file_dir',server,'-sd',path.join(server,'data')],{stdio:'ignore'});
  const exited=once(p,'exit');t.after(async()=>{if(p.exitCode===null){p.kill('SIGTERM');await exited;}});
  let portFile;
  for(let i=0;i<150&&!portFile;i++){portFile=fs.readdirSync(server).find(f=>f.endsWith('_'+p.pid+'.ports'));if(!portFile)await delay(20);}
  assert.ok(portFile,'broker did not publish its test address');
  const servers=[JSON.parse(fs.readFileSync(path.join(server,portFile))).nats[0]];
  // Each device keeps its own files. Only the broker (the registry and identity directory) and the public key are shared.
  for(const [id,profile] of Object.entries(w.profiles)){
    profile.config.protocol.registry={type:'nats',bucket:'SWITCH',servers,provision:id==='admin'};
    profile.config.identity.directory={type:'nats',bucket:'SWITCH_IDENTITIES',servers,provision:id==='admin'};
    profile.config.protocol.public_key_file=path.join(profile.env.HOME,'public.pem');
  }
  w.write();
  w.ok('admin',['protocol','init']);
  for(const id of ['reader','legacy']) fs.copyFileSync(w.profiles.admin.config.protocol.public_key_file,w.profiles[id].config.protocol.public_key_file);
  assert.equal(w.ok('reader',['status']).route_source,'config');
  w.ok('admin',['protocol','switch','standby']);
  const status=w.ok('reader',['status']);
  assert.deepEqual(status.routes,['standby']);assert.equal(status.route_source,'protocol');
  assert.equal(w.cmd('reader',['protocol','switch','local']).value.code,'protocol_forbidden','the reader holds only the public key');
  w.ok('admin',['protocol','switch','--clear']);
  assert.deepEqual(w.ok('reader',['status']).routes,['local']);
});
