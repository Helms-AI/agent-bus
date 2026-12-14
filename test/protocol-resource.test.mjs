import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {spawn,spawnSync} from 'node:child_process';
import {once} from 'node:events';
import {createInterface} from 'node:readline';
import {it} from 'node:test';
import {activeResource,protocolSubscription} from '../lib/protocol-resource.mjs';
import {inboxResource} from '../lib/inbox-resource.mjs';
import {builtinProtocol} from '../lib/protocol-bundle.mjs';

it('notifies live MCP subscribers and returns the newly signed instructions through its CLI', {timeout:20000}, async()=>{
  const dir=fs.mkdtempSync(path.join(os.tmpdir(),'bus-resource-'));
  const cli=path.resolve(import.meta.dirname,'../scripts/agent-bus');
  const env={PATH:process.env.PATH,HOME:dir,AGENT_BUS_ROOT:path.join(dir,'bus'),AGENT_BUS_CONFIG:path.join(dir,'config.json'),AGENT_BUS_HOST:'cli',AGENT_BUS_AGENT:'owner'};
  fs.writeFileSync(env.AGENT_BUS_CONFIG,JSON.stringify({agent:'owner'}));
  const coverageDirectory = process.env.NODE_V8_COVERAGE;
  const childEnv = coverageDirectory ? { ...env, NODE_V8_COVERAGE: coverageDirectory } : env;
  const child=spawn(process.execPath,[cli,'mcp'],{cwd:dir,env:childEnv,stdio:['pipe','pipe','pipe']});
  const ended=once(child,'close'), lines=createInterface({input:child.stdout});
  let serial=0;
  const waiting=new Map(), early=[];
  const receive=data=>{
    const key=data.id??data.method, receiver=waiting.get(key);
    if(receiver){waiting.delete(key);receiver(data);}
    else early.push(data);
  };
  lines.on('line',s=>receive(JSON.parse(s)));
  function next(key) {
    const index=early.findIndex(x=>(x.id??x.method)===key);
    if(index!==-1)return Promise.resolve(early.splice(index,1)[0]);
    return new Promise((resolve,reject)=>{
      const timer=setTimeout(()=>{waiting.delete(key);reject(Error('MCP response timed out for '+key));},6000);
      waiting.set(key,v=>{clearTimeout(timer);resolve(v);});
    });
  }
  function request(method,params={}) {
    const id=++serial,response=next(id);
    child.stdin.write(JSON.stringify({jsonrpc:'2.0',id,method,params})+'\n');
    return response;
  }
  function run(args,bundle) {
    const result=spawnSync(process.execPath,[cli,'--json','protocol',...args],{env,cwd:dir,input:bundle && JSON.stringify(bundle),encoding:'utf8'});
    assert.equal(result.status,0,result.stderr||result.stdout);
    return JSON.parse(result.stdout);
  }
  try {
    run(['init']);
    const advertised=await request('initialize',{protocolVersion:'2025-11-25'});
    assert.equal(advertised.result.capabilities.resources.subscribe,true);
    const catalog=await request('resources/list');
    assert.deepEqual(catalog.result.resources,[activeResource,inboxResource]);
    assert.equal((await request('resources/read',{uri:'file:///ignored'})).error.code,-32002);
    const params={uri:activeResource.uri};
    const current=await request('resources/read',params);
    const old=JSON.parse(current.result.contents[0].text);
    assert.deepEqual((await request('resources/subscribe',params)).result,{});
    const notification=next('notifications/resources/updated');
    const active=run(['publish','--expected',old.revision,'--in','-'],{...builtinProtocol,title:'Resource subscription fixture',instructions:'Report the evidence in your reply.'});
    assert.deepEqual((await notification).params,params);
    const read=JSON.parse((await request('resources/read',params)).result.contents[0].text);
    assert.equal(read.revision,active.revision);
    assert.match(read.bundle.instructions,/evidence/);
    const state=run(['status','--agents']);
    assert.ok(state.agents.some(a=>a.revision===active.revision && a.status==='delivered'));
    assert.deepEqual((await request('resources/unsubscribe',params)).result,{});
  }finally {
    child.stdin.end();
    try {
      await ended;
    } finally {
      fs.rmSync(dir,{recursive:true,force:true});
    }
  }
});

it('rebinds protocolSubscription cleanly when subscribed under a new environment', { timeout: 20000 }, async () => {
  const base = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-resource-rebind-'));
  const cli = path.resolve(import.meta.dirname, '../scripts/agent-bus');
  const makeBusEnv = (label) => {
    const d = path.join(base, label);
    fs.mkdirSync(d, { recursive: true });
    const cfg = path.join(d, 'config.json');
    fs.writeFileSync(cfg, JSON.stringify({ agent: 'owner' }));
    const e = {
      PATH: process.env.PATH,
      HOME: d,
      AGENT_BUS_ROOT: path.join(d, 'bus'),
      AGENT_BUS_CONFIG: cfg,
      AGENT_BUS_HOST: 'cli',
      AGENT_BUS_AGENT: 'owner',
    };
    const init = spawnSync(process.execPath, [cli, '--json', 'protocol', 'init'], { env: e, cwd: d, encoding: 'utf8' });
    assert.equal(init.status, 0, init.stderr || init.stdout);
    const show = spawnSync(process.execPath, [cli, '--json', 'protocol', 'show'], { env: e, cwd: d, encoding: 'utf8' });
    assert.equal(show.status, 0, show.stderr || show.stdout);
    return { dir: d, env: e, genesis: JSON.parse(show.stdout) };
  };
  const publish = (bus, expected, title) => {
    const res = spawnSync(process.execPath, [cli, '--json', 'protocol', 'publish', '--expected', expected, '--in', '-'], {
      env: bus.env,
      cwd: bus.dir,
      input: JSON.stringify({ ...builtinProtocol, title, instructions: `Instructions for ${title}` }),
      encoding: 'utf8',
    });
    assert.equal(res.status, 0, res.stderr || res.stdout);
    return JSON.parse(res.stdout);
  };

  let notifications = 0;
  let notifyResolve = null;
  const waitNotify = () => new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error('timed out waiting for protocol notification')), 6000);
    notifyResolve = () => {
      clearTimeout(timer);
      resolve();
    };
  });
  const errors = [];
  const sub = protocolSubscription(
    cli,
    () => {
      notifications++;
      const r = notifyResolve;
      notifyResolve = null;
      r?.();
    },
    { onError: (err) => errors.push(err) },
  );

  try {
    const bus1 = makeBusEnv('one');
    const bus2 = makeBusEnv('two');

    await sub.subscribe(bus1.env);
    await sub.subscribe(bus1.env); // idempotent for identical env

    const firstWait = waitNotify();
    const rev1 = publish(bus1, bus1.genesis.revision, 'Bus 1 v1');
    await firstWait;
    assert.equal(notifications, 1);

    // Rebind to bus2 env -> kills bus1 watcher without spurious errors and watches bus2.
    await sub.subscribe(bus2.env);
    assert.deepEqual(errors, []);

    // Publishing on bus1 must not trigger notifications on bus2's watcher.
    publish(bus1, rev1.revision, 'Bus 1 v2 ignored');
    await new Promise((r) => setTimeout(r, 250));
    assert.equal(notifications, 1);

    // Publishing on bus2 triggers notification cleanly.
    const secondWait = waitNotify();
    publish(bus2, bus2.genesis.revision, 'Bus 2 v1');
    await secondWait;
    assert.equal(notifications, 2);
    assert.deepEqual(errors, []);
  } finally {
    sub.close();
    fs.rmSync(base, { recursive: true, force: true });
  }
});
