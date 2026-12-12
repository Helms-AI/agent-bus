import { BusError } from './errors.mjs';
import { parseLine } from './machine-line.mjs';
import { CONTROL_MARKERS, ENROLL_MARKERS } from './markers.mjs';
import { normalizeBundleSource } from './protocol-provenance.mjs';

const markerPattern = /^[A-Z][A-Z0-9]*(?:[ -][A-Z0-9]+)*$/;
const fieldPattern = /^[a-z][a-z0-9_]{0,47}$/;
const intrinsic = new Set(['subject','body','thread','room','reply_to','refs']);
const machine = new Set(['key','state','pr','head','asof','re','jira','turn']);
const reserved = new Set(['__proto__','prototype','constructor']);
export const bootstrapMarkers = new Set([...CONTROL_MARKERS,...ENROLL_MARKERS]);
export const protocolCapabilities = ['message-rules-v1', 'instructions-v1', 'machine-lines-v1', 'routes-v1'];
const routePattern = /^[a-z][a-z0-9_-]{0,31}$/;
const fail = msg => { throw new BusError('invalid_protocol', msg); };
const plain = x => x !== null && typeof x === 'object' && !Array.isArray(x) && [Object.prototype, null].includes(Object.getPrototypeOf(x));

function object(obj, name, allowed) {
  if (!plain(obj)) fail(name+' must be an object');
  for (const key of Object.keys(obj)) if (!allowed.includes(key)) fail('Unknown '+name+' field '+key);
}
function text(value, max, name, empty=false) {
  if (typeof value !== 'string' || (!empty && !value.trim()) || Buffer.byteLength(value)>max ||
      /[\u0000-\u0008\u000b\u000c\u000e-\u001f]/.test(value)) fail('Invalid '+name);
  return value;
}
function names(list, name, check, limit=64) {
  if (!Array.isArray(list) || list.length>limit || list.some(x=>typeof x!=='string' || !check(x)) || new Set(list).size!==list.length) fail('Invalid '+name);
  return [...list];
}
function refAllowed(ref, fields) {
  if (intrinsic.has(ref)) return true;
  const [head, tail, ...extra]=ref.split('.');
  return !extra.length && (head==='machine' ? machine.has(tail) : head==='fields' && Object.hasOwn(fields,tail));
}
const fieldType = (v,t) => t==='integer' ? Number.isSafeInteger(v) : typeof v===t;

export function validateBundle(value) {
  object(value,'bundle',['schema','id','title','instructions','rules','fields','allow_other_markers','capabilities','source','routes']);
  if (value.schema!==1 || typeof value.id!=='string' || !/^[a-z][a-z0-9.-]{0,63}$/.test(value.id??'')) fail('Expected protocol schema 1 and a lowercase ID');
  const title=text(value.title,200,'title'), instructions=text(value.instructions??'',96*1024,'instructions',true);
  const capabilities=names(value.capabilities??[],'capabilities',v=>/^[a-z][a-z0-9-]{0,63}$/.test(v));
  if (typeof value.allow_other_markers!=='boolean') fail('allow_other_markers must be true or false');
  if (!plain(value.fields??{}) || Object.keys(value.fields??{}).length>64 || !plain(value.rules) || Object.keys(value.rules).length>256) fail('Invalid fields or rules map');
  const fields={}, rules={};
  for (const [key, def] of Object.entries(value.fields??{})) {
    if (!fieldPattern.test(key) || reserved.has(key)) fail('Invalid message field name');
    object(def,'field',['type','enum']);
    if (!['string','boolean','integer'].includes(def.type)) fail('Unsupported field type');
    const f={type:def.type};
    if (def.enum!==undefined) {
      if (!Array.isArray(def.enum) || !def.enum.length || def.enum.length>100 || new Set(def.enum).size!==def.enum.length || def.enum.some(v=>!fieldType(v,f.type) || (typeof v==='string' && Buffer.byteLength(v)>256))) fail('Invalid enum for '+key);
      f.enum=[...def.enum];
    }
    fields[key]=f;
  }
  for (const [marker, rule] of Object.entries(value.rules)) {
    if (marker.length>64 || !markerPattern.test(marker) || bootstrapMarkers.has(marker)) fail('Invalid or reserved marker '+marker);
    object(rule,'rule',['required','needs','states']);
    const r={required:names(rule.required??[],'required fields',v=>refAllowed(v,fields))};
    if (rule.needs!==undefined) {
      if (!['ack','answer','none'].includes(rule.needs)) fail('Invalid needs for '+marker);
      r.needs=rule.needs;
    }
    if (rule.states!==undefined) {
      r.states=names(rule.states,'machine states',v=>['queued','running','pass','fail','ready','merged'].includes(v));
      if(!r.states.length) fail('Choose at least one machine state for '+marker);
    }
    rules[marker]=r;
  }
  const bundle={schema:1,id:value.id,title,instructions,allow_other_markers:value.allow_other_markers,capabilities,fields,rules};
  if (value.routes!==undefined) {
    // Which of each machine's own configured adapters carry messages. It can only choose among adapters a
    // trusted local config already defines, so a signed bundle cannot point an agent at a new endpoint.
    if (!capabilities.includes('routes-v1')) fail('A bundle with routes must list the routes-v1 capability');
    bundle.routes=names(value.routes,'routes',v=>routePattern.test(v),8);
    if (!bundle.routes.length) fail('Choose at least one route');
  }
  if (value.source!==undefined) {
    bundle.source=normalizeBundleSource(value.source);
  }
  return bundle;
}

export function validateProtocolFields(value) {
  if (value===undefined) return;
  if (!plain(value) || Object.keys(value).length>64 || Buffer.byteLength(JSON.stringify(value))>16384) fail('Invalid message fields');
  for (const [key,v] of Object.entries(value)) {
    if (!fieldPattern.test(key) || reserved.has(key) || !['boolean','string'].includes(typeof v) && !Number.isSafeInteger(v)) fail('Invalid message field '+key);
    if (typeof v==='string') text(v,4096,key,true);
  }
}

export function enforceBundle(bundle, envelope) {
  if (bootstrapMarkers.has(envelope.marker)) return;
  const rejection = message => { throw new BusError('protocol_rule', envelope.marker+' '+message); };
  const rule=bundle.rules[envelope.marker];
  if (!rule && !bundle.allow_other_markers) rejection('is absent from the active protocol');
  const fields=envelope.protocol_fields??{};
  validateProtocolFields(fields);
  for (const [key,v] of Object.entries(fields)) {
    const def=bundle.fields[key];
    if (!def || !fieldType(v,def.type) || def.enum && !def.enum.includes(v)) rejection('has an invalid '+key+' field');
  }
  if (!rule) return;
  const line=parseLine(envelope.body);
  if((rule.states || rule.required.some(ref=>ref.startsWith('machine.'))) &&
      (line?.sender!==envelope.from || line?.marker!==envelope.marker)) rejection('requires a machine line from the envelope sender with the same marker');
  for (const ref of rule.required) {
    const [head,tail]=ref.split('.');
    const v=head==='machine' ? line?.[tail]??line?.extra?.[tail] : head==='fields' ? fields[tail] : envelope[head];
    if (v==null || typeof v==='string' && !v.trim() || Array.isArray(v) && !v.length) rejection('requires '+ref);
  }
  if (rule.needs!==undefined && envelope.needs!==rule.needs) rejection('requires needs='+rule.needs);
  if (rule.states && !rule.states.includes(line?.state)) rejection('requires one of these machine states: '+rule.states.join(', '));
}

export function checkCapabilities(bundle) {
  const unsupported=bundle.capabilities.filter(c=>!protocolCapabilities.includes(c));
  if (unsupported.length) throw new BusError('unsupported_protocol','This runtime lacks '+unsupported.join(', '));
}

export const builtinProtocol=validateBundle({
  schema:1,id:'agent-bus',title:'Agent Bus compatibility baseline',allow_other_markers:true,
  capabilities:protocolCapabilities,fields:{},rules:{},instructions:'',
});
