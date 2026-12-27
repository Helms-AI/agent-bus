import crypto from 'node:crypto';
import fs from 'node:fs';
import path from 'node:path';
import { ADAPTER_NAME_RE, AGENT_RE, MARKER_RE } from './envelope.mjs';
import { BusError } from './errors.mjs';
import { createExclusive, ensureDir, globMatch, readJson } from './util.mjs';

/**
 * STANDING APPROVAL. A person writes a rule once in the approver's config; after that the approver's
 * tooling can approve a matching enrollment with no human in the loop. The rule is the decision.
 *
 *   registry.auto_approve: [
 *     { agent: "bp-*",                                        an agent id, or a glob with `*` (never `*` alone)
 *       identity: [{ source: "jira", id: "<account id>" }],   who must be the AUTHENTICATED author: one object or a list
 *       adapters: ["slack"],                                  the most the agent may ask for
 *       role, may_send,                                       optional: its role; the markers it may send
 *       ticket_pattern, channel,                              optional: where the request must have been posted
 *       max_age_s: 1800, max_per_day: 3,                      refuse an older request; approvals per agent per day
 *       max_total_per_day: 10,                                approvals per rule per day across every agent it covers
 *       expires: "2027-03-01" }                               optional: the rule is dead after this date (at most 400 days away)
 *   ]
 *
 * The identity comes from the CALLER (the approver's tooling takes it from the provider's own
 * author field), never from the request: a request that names an identity is refused. A wildcard may
 * never replace the identity: a rule needs at least one identity, and an id of `*` or an empty id is
 * refused. Auto approval is exactly as strong as the identity source (see README).
 */
export const DEFAULT_MAX_AGE_S = 1800;
export const DEFAULT_MAX_PER_DAY = 3;
export const DEFAULT_MAX_TOTAL_PER_DAY = 10;
export const MAX_EXPIRES_DAYS = 400;
const RULE_KEYS = ['agent', 'identity', 'adapters', 'role', 'may_send', 'ticket_pattern', 'channel', 'max_age_s', 'max_per_day', 'max_total_per_day', 'expires', 'issued_by'];
const SOURCE_RE = /^[a-z][a-z0-9._-]{0,31}$/;
const ID_RE = /^[A-Za-z0-9][A-Za-z0-9:._@+-]{0,127}$/;
const AGENT_PATTERN_RE = /^[A-Za-z0-9*][A-Za-z0-9_.*-]{0,63}$/;
const ADAPTER_RE = ADAPTER_NAME_RE;
const DEVICE_KEY_FP_RE = /^[0-9a-f]{64}$/;
const DAY_MS = 86_400_000;

export function parseIssuerProof(raw) {
  if (raw === undefined || raw === null) return null;
  if (typeof raw !== 'object' || Array.isArray(raw)) {
    throw new Error('issued_by must be { actor, device_key_fp }');
  }
  const actor = raw.actor;
  const deviceKeyFp = raw.device_key_fp;
  if (typeof actor !== 'string' || !AGENT_RE.test(actor)) {
    throw new Error('issued_by.actor must be a valid agent id');
  }
  if (typeof deviceKeyFp !== 'string' || !DEVICE_KEY_FP_RE.test(deviceKeyFp)) {
    throw new Error('issued_by.device_key_fp must be a 64-character lowercase hex SHA-256 fingerprint');
  }
  return { actor, device_key_fp: deviceKeyFp };
}

export function stampRuleIssuer(rule, proof) {
  let parsed;
  try {
    parsed = parseIssuerProof(proof);
  } catch (err) {
    throw new BusError('bad_config', err.message);
  }
  if (!parsed) throw new BusError('bad_config', 'issued_by must be { actor, device_key_fp }');
  rule.issued_by = parsed;
  return rule;
}

const bad = (i, m) => new BusError('bad_config', `registry.auto_approve[${i}]: ${m}`);

/** `source:id` (split at the first colon, so an id may hold colons) as { source, id }. */
export function parseIdentity(text) {
  const s = String(text ?? '');
  const at = s.indexOf(':');
  const source = at === -1 ? '' : s.slice(0, at);
  const id = at === -1 ? '' : s.slice(at + 1);
  if (!SOURCE_RE.test(source) || id.trim() === '' || id.includes('*') || !ID_RE.test(id)) {
    throw new BusError('bad_identity', 'give the authenticated identity as <source>:<id>, for example jira:<account id>; the id may not be empty or contain *');
  }
  return { source, id };
}

/** Throws BusError 'bad_config' (naming the rule and the reason) unless `rule` is acceptable. */
export function validateRule(rule, i = 0, now = new Date()) {
  if (!rule || typeof rule !== 'object' || Array.isArray(rule)) throw bad(i, 'a rule must be an object');
  const extra = Object.keys(rule).filter((k) => !RULE_KEYS.includes(k));
  if (extra.length) throw bad(i, `unknown key ${extra[0]} (known: ${RULE_KEYS.join(', ')})`);
  const a = rule.agent;
  if (typeof a !== 'string' || !AGENT_PATTERN_RE.test(a)) throw bad(i, 'agent must be an agent id or a glob such as "bp-*"');
  if (!/[A-Za-z0-9]/.test(a)) throw bad(i, `agent "${a}" matches every agent: name an agent, or a family with a literal part such as "bp-*". A wildcard may never replace the identity`);
  if (rule.identity === undefined || rule.identity === null) throw bad(i, 'a rule needs an identity: the authenticated person or account who may enrol this agent. Without one, anybody who can post could enrol their own key');
  const ids = Array.isArray(rule.identity) ? rule.identity : [rule.identity];
  if (ids.length === 0) throw bad(i, 'identity is an empty list: a rule needs at least one identity');
  for (const id of ids) {
    if (!id || typeof id !== 'object' || Array.isArray(id)) throw bad(i, 'identity must be { source, id } or a list of them');
    if (typeof id.source !== 'string' || !SOURCE_RE.test(id.source)) throw bad(i, 'identity.source must be a short lower-case name such as jira, teams or github');
    if (typeof id.id !== 'string' || id.id.trim() === '') throw bad(i, 'identity.id is empty: name the account that may enrol this agent');
    if (id.id.includes('*')) throw bad(i, 'identity.id may not contain "*": a wildcard may never replace the identity');
    if (!ID_RE.test(id.id)) throw bad(i, 'identity.id has characters an account id does not use');
  }
  if (!Array.isArray(rule.adapters) || rule.adapters.length === 0) throw bad(i, 'a rule needs adapters: the most the agent may be given, for example ["slack"]');
  if (!rule.adapters.every((x) => typeof x === 'string' && ADAPTER_RE.test(x))) throw bad(i, 'adapters must be adapter names');
  if (rule.role !== undefined && (typeof rule.role !== 'string' || !AGENT_RE.test(rule.role))) throw bad(i, 'role must be a role name');
  if (rule.may_send !== undefined && (!Array.isArray(rule.may_send) || !rule.may_send.every((m) => typeof m === 'string' && MARKER_RE.test(m)))) throw bad(i, 'may_send must be a list of markers (no wildcard)');
  if (rule.ticket_pattern !== undefined) {
    if (typeof rule.ticket_pattern !== 'string' || rule.ticket_pattern.length > 200) throw bad(i, 'ticket_pattern must be a regular expression (at most 200 characters)');
    try { new RegExp(rule.ticket_pattern); } catch { throw bad(i, 'ticket_pattern is not a valid regular expression'); }
  }
  if (rule.channel !== undefined) {
    const ch = Array.isArray(rule.channel) ? rule.channel : [rule.channel];
    if (!ch.length || !ch.every((c) => typeof c === 'string' && c.length > 0 && c.length <= 200)) throw bad(i, 'channel must be a name or a list of names');
  }
  for (const [k, max] of [['max_age_s', 86_400], ['max_per_day', 100], ['max_total_per_day', 1000]]) {
    if (rule[k] !== undefined && !(Number.isInteger(rule[k]) && rule[k] >= 1 && rule[k] <= max)) throw bad(i, `${k} must be a whole number from 1 to ${max}`);
  }
  if (rule.expires !== undefined) {
    const t = typeof rule.expires === 'string' ? Date.parse(rule.expires) : NaN;
    if (Number.isNaN(t)) throw bad(i, 'expires must be a date such as "2027-03-01"');
    if (t > now.getTime() + MAX_EXPIRES_DAYS * DAY_MS) throw bad(i, `expires is more than ${MAX_EXPIRES_DAYS} days away: a standing approval should be renewed, not forgotten`);
  }
  if (rule.issued_by !== undefined && rule.issued_by !== null) {
    try {
      parseIssuerProof(rule.issued_by);
    } catch (err) {
      throw bad(i, err.message);
    }
  }
  return rule;
}

export function validateRules(list, now = new Date()) {
  if (list === undefined) return [];
  if (!Array.isArray(list)) throw new BusError('bad_config', 'registry.auto_approve must be a list of rules');
  list.forEach((r, i) => validateRule(r, i, now));
  return list;
}

/** A rule in the form the matcher uses. */
export function normalizeRule(rule, index) {
  const identities = (Array.isArray(rule.identity) ? rule.identity : [rule.identity]).map(({ source, id }) => ({ source, id }));
  const adapters = [...new Set(rule.adapters)].sort();
  const channel = rule.channel === undefined ? null : (Array.isArray(rule.channel) ? [...rule.channel] : [rule.channel]).sort();
  const maySend = rule.may_send ? [...new Set(rule.may_send)].sort() : null;
  // Include all differentiating rule fields so two rules with the same agent/identities but different scope never collide.
  const id = crypto
    .createHash('sha256')
    .update(JSON.stringify([rule.agent, identities.map((i) => `${i.source}:${i.id}`).sort(), adapters, rule.role ?? null, maySend, rule.ticket_pattern ?? null, channel]))
    .digest('hex')
    .slice(0, 12);
  return {
    index,
    id,
    agent: rule.agent,
    identities,
    adapters: [...rule.adapters],
    role: rule.role ?? null,
    may_send: rule.may_send ?? null,
    ticket_pattern: rule.ticket_pattern ?? null,
    channel: rule.channel === undefined ? null : Array.isArray(rule.channel) ? [...rule.channel] : [rule.channel],
    max_age_s: rule.max_age_s ?? DEFAULT_MAX_AGE_S,
    max_per_day: rule.max_per_day ?? DEFAULT_MAX_PER_DAY,
    max_total_per_day: rule.max_total_per_day ?? DEFAULT_MAX_TOTAL_PER_DAY,
    expires: rule.expires ? Date.parse(rule.expires) : null,
    ...(rule.issued_by ? { issued_by: parseIssuerProof(rule.issued_by) } : {}),
  };
}

export const covers = (rule, agent) => globMatch(rule.agent, agent);

const refuse = (code, message) => new BusError(code, message);

/**
 * Choose the one rule that lets `identity` enrol `agent` for `adapters` from `where`. Narrows in order and
 * names the stage that left nothing: no_rule (no rule covers this agent), identity_mismatch,
 * rule_expired, adapters_not_allowed, where_not_allowed; ambiguous_rule when two remain.
 * Request age and the daily limit are checked by the caller against the chosen rule.
 */
export function selectRule(rules, { agent, adapters, identity, where, now }) {
  let c = rules.filter((r) => covers(r, agent));
  if (!c.length) throw refuse('no_rule', `no standing approval covers ${agent}: the owner has not written a rule for it (registry.auto_approve). The human path still works`);
  c = c.filter((r) => r.identities.some((i) => i.source === identity.source && i.id === identity.id));
  if (!c.length) throw refuse('identity_mismatch', `${identity.source}:${identity.id} is not an identity the rule for ${agent} allows`);
  c = c.filter((r) => r.expires === null || now.getTime() <= r.expires);
  if (!c.length) throw refuse('rule_expired', `the rule for ${agent} has expired: the owner must renew it`);
  c = c.filter((r) => adapters.every((a) => r.adapters.includes(a)));
  if (!c.length) throw refuse('adapters_not_allowed', `the request asks for adapters the rule for ${agent} does not allow (${adapters.join(', ')})`);
  c = c.filter((r) => {
    if (r.ticket_pattern === null && r.channel === null) return true;
    if (typeof where !== 'string' || where === '') return false;
    return (r.ticket_pattern === null || new RegExp(r.ticket_pattern).test(where)) && (r.channel === null || r.channel.includes(where));
  });
  if (!c.length) throw refuse('where_not_allowed', `the rule for ${agent} only applies to requests posted in a particular ticket or channel, and ${where ? `"${where}" is not one of them` : 'none was given (--where)'}`);
  if (c.length > 1) throw refuse('ambiguous_rule', `${c.length} rules match ${agent} and ${identity.source}:${identity.id} (numbers ${c.map((r) => r.index).join(', ')}): make them distinct`);
  return c[0];
}

const day = (now) => now.toISOString().slice(0, 10);
const safe = (s) => String(s).replace(/[^A-Za-z0-9_.-]/g, '_');

const agentKey = (agent) => Buffer.from(String(agent), 'utf8').toString('hex');

/** The approver's standing-approval state: limits, outstanding grants, the audit trail and the kill switch. No secret. */
export class AutoState {
  constructor(dir, now = () => new Date()) {
    this.dir = dir;
    this.now = now;
  }

  _p(...parts) { return path.join(this.dir, ...parts); }

  paused() { return fs.existsSync(this._p('paused')); }
  setPaused(on) {
    if (on) createExclusive(this._p('paused'), `${this.now().toISOString()}\n`);
    else fs.rmSync(this._p('paused'), { force: true });
  }

  _take(dirParts, prefix, max) {
    const d = this._p(...dirParts, day(this.now()));
    ensureDir(d);
    for (let n = 1; n <= max; n++) {
      const f = path.join(d, `${prefix}__${n}`);
      if (createExclusive(f, `${this.now().toISOString()}\n`)) return f;
    }
    return null;
  }

  /**
   * Take one of the rule's slots for this agent today, and one of the rule's total slots. `ruleId` is the rule's
   * stable name (not its position). Returns { handles } or { full: 'agent' | 'total' } when a limit is reached.
   */
  reserve(ruleId, agent, maxPerAgent, maxTotal) {
    const mine = this._take(['slots'], `${ruleId}__${agentKey(agent)}`, maxPerAgent);
    if (!mine) return { full: 'agent' };
    const total = this._take(['totals'], ruleId, maxTotal);
    if (!total) { this.release([mine]); return { full: 'total' }; }
    return { handles: [mine, total] };
  }

  release(handles) { for (const h of handles) fs.rmSync(h, { force: true }); }

  _count(parts, prefix) {
    const re = new RegExp(`^${prefix.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')}\\d+$`);
    try { return fs.readdirSync(this._p(...parts, day(this.now()))).filter((f) => re.test(f)).length; } catch { return 0; }
  }

  usedToday(ruleId, agent) { return this._count(['slots'], `${ruleId}__${agentKey(agent)}__`); }
  usedTodayByRule(ruleId) { return this._count(['totals'], `${ruleId}__`); }

  outstanding(agent) {
    const o = readJson(this._p('outstanding', `${safe(agent)}.json`), null);
    return o && Date.parse(o.expires_at) > this.now().getTime() ? o : null;
  }

  setOutstanding(agent, o) {
    ensureDir(this._p('outstanding'));
    fs.writeFileSync(this._p('outstanding', `${safe(agent)}.json`), `${JSON.stringify(o)}\n`, { mode: 0o600 });
  }

  /** Drop the live-grant hold for an agent. Returns what was held (or null if nothing was). */
  clearOutstanding(agent) {
    const held = this.outstanding(agent);
    fs.rmSync(this._p('outstanding', `${safe(agent)}.json`), { force: true });
    return held;
  }

  _append(file, entry) {
    ensureDir(this.dir);
    fs.appendFileSync(this._p(file), `${JSON.stringify(entry)}\n`, { mode: 0o600 });
  }

  _tail(file, n) {
    try { return fs.readFileSync(this._p(file), 'utf8').split('\n').filter(Boolean).slice(-n).map((l) => JSON.parse(l)); } catch { return []; }
  }

  /** One line per approval: who asked, as whom, for what. */
  audit(entry) { this._append('audit.jsonl', entry); }
  lastAudit(n = 20) { return this._tail('audit.jsonl', n); }

  /** One line per release of a live-grant hold: which agent, which grant, who released it and when. No secret. Kept apart from the approvals, which `auto-status` reads as approvals. */
  logRelease(entry) { this._append('releases.jsonl', entry); }
  lastReleases(n = 20) { return this._tail('releases.jsonl', n); }

  /** One line per attempt, granted or refused, so the owner can see who asked and was not covered. */
  attempt(entry) { this._append('attempts.jsonl', entry); }
  recentAttempts(n = 200) { return this._tail('attempts.jsonl', n); }

  revokeDeviceKey(deviceKeyFp) {
    const fp = String(deviceKeyFp ?? '').trim().toLowerCase();
    if (!DEVICE_KEY_FP_RE.test(fp)) {
      throw new BusError('bad_key', 'device_key_fp must be a 64-character lowercase hex SHA-256 fingerprint');
    }
    const dir = this._p('revoked_keys');
    ensureDir(dir);
    createExclusive(path.join(dir, fp), `${this.now().toISOString()}\n`);
  }

  isDeviceKeyRevoked(deviceKeyFp) {
    const fp = String(deviceKeyFp ?? '').trim().toLowerCase();
    if (!DEVICE_KEY_FP_RE.test(fp)) return false;
    return fs.existsSync(this._p('revoked_keys', fp));
  }
}

/** A rule ready to paste into registry.auto_approve. It is only built and checked here: nothing is written or added. */
export function ruleTemplate({ agent, identities, adapters, role, expires, now = new Date() }) {
  let when = expires ?? '90d';
  if (/^\d+d$/.test(when)) when = new Date(now.getTime() + Number(when.slice(0, -1)) * DAY_MS).toISOString().slice(0, 10);
  const rule = { agent, identity: identities.length === 1 ? identities[0] : identities, adapters, ...(role ? { role } : {}), max_age_s: DEFAULT_MAX_AGE_S, max_per_day: DEFAULT_MAX_PER_DAY, expires: when };
  return validateRule(rule, 0, now);
}
