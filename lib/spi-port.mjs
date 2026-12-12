// Zero-dependency Harness SPI v0.2 IoC Consumer & Registration Port.
// Never hardcodes concrete discovery, voice, or guard plugins; honors
// HARNESS_SPI_HOME, XDG_CONFIG_HOME, HARNESS_SPI_BIND_* env overrides,
// workspace .harness-spi.json, user bindings.json, SemVer ranges, and permissions.
import { spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export const SPI_VERSION = "0.2";
export const CONTRACT_AGENT_MESSAGING = "agent-messaging@1";
export const CONTRACT_AGENT_MESSAGING_VERSION = "1.3.0";
export const CONTRACT_HARNESS_DISCOVERY = "harness-discovery@1";
export const CONTRACT_HARNESS_DISCOVERY_RANGE = "^1.0.0";
export const CONTRACT_VOICE_PROFILE = "voice-profile@0.1";
export const CONTRACT_VOICE_PROFILE_RANGE = "^0.1.0";
export const CONTRACT_CONTEXT_PROVIDER = "context-provider@1";
export const CONTRACT_CONTEXT_PROVIDER_VERSION = "1.0.0";
export const CONTRACT_POLICY_GUARD = "policy-guard@1";
export const CONTRACT_POLICY_GUARD_VERSION = "1.0.0";
export const CONTRACT_DLP_SANITIZER = "dlp-sanitizer@0.1";
export const CONTRACT_DLP_SANITIZER_VERSION = "0.1.0";

const CONTRACT_ID_RE =
  /^(?:(?:@[a-z0-9][a-z0-9-]{0,38}|local|[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)+)\/)?[a-z][a-z0-9-]{1,62}@(?:[1-9][0-9]*|0\.(?:0|[1-9][0-9]*))$/;
const PROVIDER_ID_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
const SEMVER_RE = /^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?$/;

export function isValidContractId(id) {
  return typeof id === "string" && CONTRACT_ID_RE.test(id);
}

export function isValidProviderId(id) {
  return typeof id === "string" && PROVIDER_ID_RE.test(id) && !id.includes("..");
}

export function parseSemver(raw) {
  const m = String(raw ?? "").trim().match(SEMVER_RE);
  if (!m) return null;
  return {
    major: Number(m[1]),
    minor: Number(m[2]),
    patch: Number(m[3]),
    pre: m[4] ? m[4].split(".") : [],
  };
}

export function compareSemver(a, b) {
  if (a.major !== b.major) return a.major - b.major;
  if (a.minor !== b.minor) return a.minor - b.minor;
  if (a.patch !== b.patch) return a.patch - b.patch;
  if (a.pre.length === 0 && b.pre.length === 0) return 0;
  if (a.pre.length === 0) return 1;
  if (b.pre.length === 0) return -1;
  for (let i = 0; i < Math.max(a.pre.length, b.pre.length); i += 1) {
    const ai = a.pre[i];
    const bi = b.pre[i];
    if (ai === undefined) return -1;
    if (bi === undefined) return 1;
    if (ai === bi) continue;
    const an = /^\d+$/.test(ai);
    const bn = /^\d+$/.test(bi);
    if (an && bn) return Number(ai) - Number(bi);
    if (an) return -1;
    if (bn) return 1;
    return ai < bi ? -1 : 1;
  }
  return 0;
}

function defaultContractVersion(contractId) {
  const epoch = String(contractId).slice(String(contractId).lastIndexOf("@") + 1);
  return epoch.startsWith("0.") ? `${epoch}.0` : `${epoch}.0.0`;
}

function matchesContractEpoch(contractId, sv) {
  const epoch = String(contractId).slice(String(contractId).lastIndexOf("@") + 1);
  if (epoch.startsWith("0.")) {
    return sv.major === 0 && sv.minor === Number(epoch.slice(2));
  }
  return sv.major === Number(epoch);
}

export function satisfiesSemverRange(version, range) {
  if (!range || range === "*") return true;
  const sv = typeof version === "string" ? parseSemver(version) : version;
  if (!sv) return false;
  for (const branch of String(range).split("||")) {
    const tokens = branch.trim().split(/\s+/).filter(Boolean);
    if (tokens.length === 0) continue;
    let ok = true;
    let preMatch = false;
    for (const tok of tokens) {
      if (tok === "*" || tok === "x" || tok === "X") continue;
      const m = tok.match(/^(<=|>=|<|>|=|\^|~)?(.+)$/);
      if (!m) {
        ok = false;
        break;
      }
      const op = m[1] || "=";
      const tv = parseSemver(m[2]);
      if (!tv) {
        ok = false;
        break;
      }
      if (tv.pre.length > 0 && tv.major === sv.major && tv.minor === sv.minor && tv.patch === sv.patch) {
        preMatch = true;
      }
      if (op === "^") {
        const upper =
          tv.major > 0
            ? { major: tv.major + 1, minor: 0, patch: 0, pre: [] }
            : tv.minor > 0
              ? { major: 0, minor: tv.minor + 1, patch: 0, pre: [] }
              : { major: 0, minor: 0, patch: tv.patch + 1, pre: [] };
        if (compareSemver(sv, tv) < 0 || compareSemver(sv, upper) >= 0) ok = false;
      } else if (op === "~") {
        const upper = { major: tv.major, minor: tv.minor + 1, patch: 0, pre: [] };
        if (compareSemver(sv, tv) < 0 || compareSemver(sv, upper) >= 0) ok = false;
      } else {
        const cmp = compareSemver(sv, tv);
        if (
          (op === "=" && cmp !== 0) ||
          (op === ">" && cmp <= 0) ||
          (op === ">=" && cmp < 0) ||
          (op === "<" && cmp >= 0) ||
          (op === "<=" && cmp > 0)
        ) {
          ok = false;
        }
      }
      if (!ok) break;
    }
    if (ok && (sv.pre.length === 0 || preMatch)) return true;
  }
  return false;
}

export function resolveHomeDir(env = process.env) {
  return path.resolve(env.HOME || env.USERPROFILE || os.homedir());
}

export function resolveSpiHome(env = process.env) {
  if (env.HARNESS_SPI_HOME && String(env.HARNESS_SPI_HOME).trim()) {
    return path.resolve(String(env.HARNESS_SPI_HOME).trim());
  }
  if (env.XDG_CONFIG_HOME && String(env.XDG_CONFIG_HOME).trim()) {
    return path.resolve(String(env.XDG_CONFIG_HOME).trim(), "harness-spi");
  }
  if (process.platform === "win32" && env.LOCALAPPDATA) {
    return path.resolve(env.LOCALAPPDATA, "harness-spi");
  }
  return path.join(resolveHomeDir(env), ".config", "harness-spi");
}

export function isIsolatedSpiEnv(env = process.env) {
  if (env.HARNESS_SPI_HOME && String(env.HARNESS_SPI_HOME).trim()) return true;
  if (env.XDG_CONFIG_HOME && String(env.XDG_CONFIG_HOME).trim()) return true;
  const realHome = path.resolve(os.homedir());
  if (env.HOME && path.resolve(env.HOME) !== realHome) return true;
  return false;
}

function isRunningUnderNodeTest() {
  return (
    process.execArgv.some((a) => a === "--test" || a.startsWith("--test")) ||
    process.argv.some((a) => a.includes(".test.")) ||
    Boolean(process.env.NODE_TEST_CONTEXT)
  );
}

export function canReadGlobalSpiRegistry(env = process.env) {
  if (isIsolatedSpiEnv(env)) return true;
  if (isRunningUnderNodeTest()) return false;
  return true;
}

export function canWriteGlobalSpiRegistry(env = process.env) {
  if (env.HARNESS_SPI_NO_REGISTER === "1") return false;
  if (isIsolatedSpiEnv(env)) return true;
  if (isRunningUnderNodeTest()) return false;
  return true;
}

export function contractSlug(contractId) {
  return String(contractId).replace(/\//g, "__");
}

export function contractToEnvVar(contractId) {
  const atIdx = contractId.lastIndexOf("@");
  const base = contractId.slice(0, atIdx);
  const epoch = contractId.slice(atIdx + 1).replace(/\./g, "_");
  const norm = base.replace(/[^a-z0-9]+/gi, "_").replace(/^_+|_+$/g, "").toUpperCase();
  return `HARNESS_SPI_BIND_${norm}_V${epoch}`;
}

export function contractProvidersDir(contractId, env = process.env) {
  return path.join(resolveSpiHome(env), "contracts", contractSlug(contractId), "providers");
}

export function spiSocketPath(env = process.env) {
  return path.join(resolveSpiHome(env), "run", "agent-bus-messaging.sock");
}

export function expandTilde(val, env = process.env) {
  if (typeof val !== "string") return val;
  const home = resolveHomeDir(env);
  if (val === "~") return home;
  if (val.startsWith("~/") || val.startsWith("~\\")) {
    return path.join(home, val.slice(2));
  }
  return val;
}

export function deepExpandTilde(obj, env = process.env) {
  if (typeof obj === "string") return expandTilde(obj, env);
  if (Array.isArray(obj)) return obj.map((item) => deepExpandTilde(item, env));
  if (obj && typeof obj === "object") {
    const out = {};
    for (const [k, v] of Object.entries(obj)) {
      out[k] = deepExpandTilde(v, env);
    }
    return out;
  }
  return obj;
}

function readJsonSafe(filePath, fallback = null) {
  try {
    if (!filePath || !fs.existsSync(filePath)) return fallback;
    return JSON.parse(fs.readFileSync(filePath, "utf8"));
  } catch {
    return fallback;
  }
}

function writeJsonAtomic(filePath, data) {
  const dir = path.dirname(filePath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  if (process.platform !== "win32") {
    try {
      fs.chmodSync(dir, 0o700);
    } catch {
      // ignore
    }
  }
  const tmp = `${filePath}.${process.pid}.${Date.now()}.tmp`;
  fs.writeFileSync(tmp, `${JSON.stringify(data, null, 2)}\n`, { encoding: "utf8", mode: 0o600 });
  fs.renameSync(tmp, filePath);
  if (process.platform !== "win32") {
    try {
      fs.chmodSync(filePath, 0o600);
    } catch {
      // ignore
    }
  }
  return filePath;
}

function checkDescriptorPermissions(filePath) {
  if (process.platform === "win32") return { ok: true };
  try {
    const st = fs.lstatSync(filePath);
    if (st.isSymbolicLink()) return { ok: false, reason: "invalid-permissions: symlink rejected" };
    if (typeof process.getuid === "function" && st.uid !== process.getuid()) {
      return { ok: false, reason: "invalid-permissions: uid mismatch" };
    }
    if ((st.mode & 0o022) !== 0) {
      return { ok: false, reason: "invalid-permissions: group/world writable" };
    }
    return { ok: true };
  } catch (err) {
    return { ok: false, reason: err?.message || String(err) };
  }
}

function getTransportConfig(desc, kind) {
  if (desc.transport === kind && desc[kind] !== undefined) return desc[kind];
  if (desc.transports && desc.transports[kind] !== undefined) return desc.transports[kind];
  return null;
}

function workspaceHash(repoRoot) {
  return crypto.createHash("sha256").update(path.resolve(repoRoot), "utf8").digest("hex").slice(0, 12);
}

/**
 * Discover and rank eligible SPI providers for `contractId` honoring
 * env overrides, workspace `.harness-spi.json`, user `bindings.json`,
 * SemVer ranges, descriptor permissions, and priority.
 */
export function resolveContractCandidates(
  contractId,
  {
    env = process.env,
    workspaceRoot = null,
    contractRange = null,
    requiredFeatures = [],
  } = {},
) {
  if (!isValidContractId(contractId)) {
    return { contract: contractId, tier: "fallback", directive: "invalid-contract", selected: [], candidates: [] };
  }
  if (!canReadGlobalSpiRegistry(env)) {
    return { contract: contractId, tier: "fallback", directive: "isolated-test-fallback", selected: [], candidates: [] };
  }

  const envVar = contractToEnvVar(contractId);
  const envVal = env[envVar] ? String(env[envVar]).trim() : "";
  const wsFile = workspaceRoot ? readJsonSafe(path.join(path.resolve(workspaceRoot), ".harness-spi.json"), null) : null;
  const wsBind = wsFile?.bindings?.[contractId] || null;
  const userBindings = readJsonSafe(path.join(resolveSpiHome(env), "bindings.json"), null);
  const userBind = userBindings?.contracts?.[contractId] || null;

  if (envVal === "disabled" || envVal === "builtin") {
    return { contract: contractId, tier: "env", directive: envVal, selected: [], candidates: [] };
  }
  if (wsBind?.provider === "disabled" || wsBind?.provider === "builtin") {
    return { contract: contractId, tier: "workspace", directive: wsBind.provider, selected: [], candidates: [] };
  }
  if (userBind?.provider === "disabled" || userBind?.provider === "builtin") {
    return { contract: contractId, tier: "user-binding", directive: userBind.provider, selected: [], candidates: [] };
  }

  const disabledSet = new Set([...(userBind?.disabled || []), ...(wsBind?.disabled || [])]);
  const activeRanges = [contractRange, wsBind?.contractRange, userBind?.contractRange].filter(Boolean);

  const dir = contractProvidersDir(contractId, env);
  const eligible = [];
  const candidates = [];

  if (fs.existsSync(dir)) {
    for (const ent of fs.readdirSync(dir, { withFileTypes: true }).sort((a, b) => a.name.localeCompare(b.name))) {
      if (!ent.isFile() || !ent.name.endsWith(".json")) continue;
      const file = path.join(dir, ent.name);
      const desc = readJsonSafe(file, null);
      if (!desc || !desc.id || desc.contract !== contractId) continue;

      const effVer = desc.contractVersion ? String(desc.contractVersion).trim() : defaultContractVersion(contractId);
      const sv = parseSemver(effVer);
      if (!sv || !matchesContractEpoch(contractId, sv)) {
        candidates.push({ id: desc.id, status: "skipped", reason: "invalid-contract-version", contractVersion: effVer });
        continue;
      }
      if (desc.enabled === false) {
        candidates.push({ id: desc.id, status: "skipped", reason: "disabled-in-descriptor", contractVersion: effVer });
        continue;
      }
      if (disabledSet.has(desc.id)) {
        candidates.push({ id: desc.id, status: "skipped", reason: "disabled-by-binding", contractVersion: effVer });
        continue;
      }
      if (activeRanges.some((r) => !satisfiesSemverRange(sv, r))) {
        candidates.push({ id: desc.id, status: "skipped", reason: "version-mismatch", contractVersion: effVer });
        continue;
      }
      if (["exec", "ipc", "hybrid"].includes(desc.transport)) {
        const perm = checkDescriptorPermissions(file);
        if (!perm.ok) {
          candidates.push({ id: desc.id, status: "skipped", reason: perm.reason, contractVersion: effVer });
          continue;
        }
      }
      if (requiredFeatures.length > 0 && Array.isArray(desc.features)) {
        const missing = requiredFeatures.filter((f) => !desc.features.includes(f));
        if (missing.length > 0) {
          candidates.push({ id: desc.id, status: "skipped", reason: "missing-feature", contractVersion: effVer });
          continue;
        }
      }
      candidates.push({ id: desc.id, status: "eligible", contractVersion: effVer, priority: Number(desc.priority ?? 100) });
      eligible.push({ descriptor: desc, file, contractVersion: effVer });
    }
  }

  if (eligible.length === 0) {
    return { contract: contractId, tier: "fallback", directive: "no-eligible-providers", selected: [], candidates };
  }

  eligible.sort((a, b) => {
    const pd = Number(b.descriptor.priority ?? 100) - Number(a.descriptor.priority ?? 100);
    return pd !== 0 ? pd : a.descriptor.id.localeCompare(b.descriptor.id);
  });

  if (envVal) {
    const hit = eligible.find((e) => e.descriptor.id === envVal);
    if (hit) return { contract: contractId, tier: "env", directive: envVal, selected: [hit], candidates };
  }

  const orderList = wsBind?.order?.length ? wsBind.order : userBind?.order;
  if (Array.isArray(orderList) && orderList.length > 0) {
    const rank = new Map(orderList.map((id, idx) => [id, idx]));
    eligible.sort((a, b) => {
      const ra = rank.has(a.descriptor.id) ? rank.get(a.descriptor.id) : Number.MAX_SAFE_INTEGER;
      const rb = rank.has(b.descriptor.id) ? rank.get(b.descriptor.id) : Number.MAX_SAFE_INTEGER;
      return ra - rb;
    });
  }

  if (wsBind?.provider && wsBind.provider !== "auto") {
    const hit = eligible.find((e) => e.descriptor.id === wsBind.provider);
    if (hit) return { contract: contractId, tier: "workspace", directive: wsBind.provider, selected: [hit], candidates };
  }
  for (const pref of wsBind?.preferred || []) {
    const hit = eligible.find((e) => e.descriptor.id === pref);
    if (hit) return { contract: contractId, tier: "workspace", directive: pref, selected: [hit], candidates };
  }
  if (userBind?.provider && userBind.provider !== "auto") {
    const hit = eligible.find((e) => e.descriptor.id === userBind.provider);
    if (hit) return { contract: contractId, tier: "user-binding", directive: userBind.provider, selected: [hit], candidates };
  }
  for (const pref of userBind?.preferred || []) {
    const hit = eligible.find((e) => e.descriptor.id === pref);
    if (hit) return { contract: contractId, tier: "user-binding", directive: pref, selected: [hit], candidates };
  }

  return { contract: contractId, tier: "auto-priority", directive: "auto", selected: eligible, candidates };
}

function invokeStaticTransport(entry, op, params, env) {
  const rawStatic = getTransportConfig(entry.descriptor, "static");
  if (!rawStatic || typeof rawStatic !== "object") {
    return { ok: false, error: { code: "UNAVAILABLE", message: "static transport not configured" } };
  }
  const expanded = deepExpandTilde(rawStatic, env);
  if (Object.prototype.hasOwnProperty.call(expanded, op)) {
    return { ok: true, result: expanded[op], transport: "static" };
  }
  if (entry.descriptor.contract === CONTRACT_HARNESS_DISCOVERY && expanded.detect?.harnesses) {
    if (op === "resolve-homes") {
      const homes = {};
      for (const [k, v] of Object.entries(expanded.detect.harnesses)) {
        if (v?.configDir) homes[k] = v.configDir;
      }
      return { ok: true, result: { homes, updatedAt: expanded.detect.updatedAt || null }, transport: "static" };
    }
    if (op === "get-harness") {
      return { ok: true, result: { harness: expanded.detect.harnesses[String(params?.id || "")] ?? null }, transport: "static" };
    }
  }
  return { ok: false, error: { code: "UNSUPPORTED_OP", message: `unsupported static op ${op}` } };
}

function invokeStateTransport(entry, op, params, env) {
  const cfg = getTransportConfig(entry.descriptor, "state");
  if (!cfg?.registryFile) {
    return { ok: false, error: { code: "UNAVAILABLE", message: "state transport not configured" } };
  }
  const regFile = expandTilde(cfg.registryFile, env);
  const reg = readJsonSafe(regFile, null);
  if (!reg) {
    return { ok: false, error: { code: "UNAVAILABLE", message: `missing state file: ${regFile}` } };
  }
  let stale = false;
  if (cfg.maxStalenessMs) {
    try {
      if (Date.now() - fs.statSync(regFile).mtimeMs > Number(cfg.maxStalenessMs)) stale = true;
    } catch {
      // ignore
    }
  }
  if (entry.descriptor.contract === CONTRACT_HARNESS_DISCOVERY) {
    const harnesses = deepExpandTilde(reg.harnesses || {}, env);
    if (op === "detect") {
      const detected = new Set(Array.isArray(reg.detectedIds) ? reg.detectedIds : []);
      if (params?.scope === "project" && typeof params?.repoRoot === "string" && cfg.workspacesDir) {
        const wsFile = path.join(expandTilde(cfg.workspacesDir, env), `${workspaceHash(params.repoRoot)}.json`);
        const ws = readJsonSafe(wsFile, null);
        if (ws && Array.isArray(ws.detectedIds)) {
          for (const id of ws.detectedIds) detected.add(id);
          for (const [k, v] of Object.entries(ws.harnesses || {})) {
            harnesses[k] = { ...(harnesses[k] || {}), ...deepExpandTilde(v, env) };
          }
        }
      }
      return {
        ok: true,
        transport: "state",
        stale,
        result: { detectedIds: [...detected], harnesses, updatedAt: reg.updatedAt || null },
      };
    }
    if (op === "resolve-homes") {
      const homes = {};
      for (const [id, h] of Object.entries(harnesses)) {
        if (typeof h?.configDir === "string") homes[id] = h.configDir;
      }
      return { ok: true, transport: "state", stale, result: { homes, updatedAt: reg.updatedAt || null } };
    }
  }
  if (Object.prototype.hasOwnProperty.call(reg, op)) {
    return { ok: true, transport: "state", stale, result: deepExpandTilde(reg[op], env) };
  }
  return { ok: false, error: { code: "UNSUPPORTED_OP", message: `unsupported state op ${op}` } };
}

function invokeExecTransport(entry, op, params, { env, workspaceRoot, caller, timeoutMs }) {
  const cfg = getTransportConfig(entry.descriptor, "exec");
  if (!cfg?.command) {
    return { ok: false, error: { code: "UNAVAILABLE", message: "exec transport not configured" } };
  }
  const effTimeout = Math.max(100, Number(cfg.timeoutMs) || timeoutMs || 3000);
  const req = {
    spi: SPI_VERSION,
    id: `req_${crypto.randomBytes(6).toString("hex")}`,
    contract: entry.descriptor.contract,
    contractVersion: entry.contractVersion,
    op,
    params: params || {},
    context: {
      caller: caller || "agent-bus",
      workspace: workspaceRoot ? path.resolve(workspaceRoot) : null,
      deadlineMs: effTimeout,
    },
  };
  const res = spawnSync(expandTilde(cfg.command, env), Array.isArray(cfg.args) ? cfg.args : [], {
    input: `${JSON.stringify(req)}\n`,
    encoding: "utf8",
    timeout: effTimeout,
    env: { ...env, ...(cfg.env || {}), HARNESS_SPI_VERSION: SPI_VERSION, HARNESS_SPI_SESSION_BINDING: undefined },
    stdio: ["pipe", "pipe", "pipe"],
  });
  if (res.error && !res.stdout) {
    return { ok: false, error: { code: "UNAVAILABLE", message: res.error.message, retryable: true } };
  }
  const lines = String(res.stdout || "").trim().split("\n").filter(Boolean);
  if (lines.length === 0) {
    return { ok: false, error: { code: "INTERNAL", message: "empty response from exec provider" } };
  }
  try {
    const parsed = JSON.parse(lines[lines.length - 1]);
    if (parsed.ok === true) {
      return { ok: true, transport: "exec", result: parsed.result };
    }
    return { ok: false, transport: "exec", error: parsed.error || { code: "INTERNAL", message: "exec error" } };
  } catch (err) {
    return { ok: false, error: { code: "SCHEMA_MISMATCH", message: err?.message || String(err) } };
  }
}

function invokeEntry(entry, op, params, opts) {
  const desc = entry.descriptor;
  const route =
    desc.transport === "hybrid"
      ? [...(desc.opRouting?.[op] || Object.keys(desc.transports || {}))]
      : [desc.transport];

  let lastErr = { code: "UNAVAILABLE", message: `no usable transport for ${op}` };
  for (const kind of route) {
    let out;
    if (kind === "static") out = invokeStaticTransport(entry, op, params, opts.env);
    else if (kind === "state") out = invokeStateTransport(entry, op, params, opts.env);
    else if (kind === "exec") out = invokeExecTransport(entry, op, params, opts);
    else out = { ok: false, error: { code: "UNAVAILABLE", message: `transport "${kind}" skipped in sync JS port` } };

    if (out.ok) {
      if (kind === "state" && out.stale && route.indexOf(kind) < route.length - 1) {
        continue;
      }
      return out;
    }
    lastErr = out.error || lastErr;
    if (lastErr.code === "INVALID_PARAMS" || (kind === "exec" && desc.contract === CONTRACT_AGENT_MESSAGING)) break;
  }
  return { ok: false, error: lastErr };
}

/**
 * Invoke a singleton SPI contract operation, returning `{ ok: false, tier: 'fallback' }`
 * when zero eligible providers exist.
 */
export function invokeSingleton(
  contractId,
  op,
  params = {},
  {
    env = process.env,
    workspaceRoot = null,
    contractRange = null,
    requiredFeatures = [],
    caller = "agent-bus",
    timeoutMs = 2500,
  } = {},
) {
  const plan = resolveContractCandidates(contractId, {
    env,
    workspaceRoot,
    contractRange,
    requiredFeatures,
  });
  if (plan.selected.length === 0) {
    return {
      ok: false,
      provider: null,
      tier: plan.tier,
      directive: plan.directive,
      result: null,
      error: { code: "UNAVAILABLE", message: `no eligible SPI provider for ${contractId}` },
    };
  }
  let lastErr = null;
  for (const entry of plan.selected) {
    const res = invokeEntry(entry, op, params, { env, workspaceRoot, caller, timeoutMs });
    if (res.ok) {
      return {
        ok: true,
        provider: entry.descriptor.id,
        contractVersion: entry.contractVersion,
        transport: res.transport,
        tier: plan.tier,
        directive: plan.directive,
        result: res.result,
      };
    }
    lastErr = res.error;
    if (contractId === CONTRACT_AGENT_MESSAGING) break;
  }
  return {
    ok: false,
    provider: null,
    tier: "fallback",
    directive: plan.directive,
    result: null,
    error: lastErr,
  };
}

/**
 * Consult harness-discovery@1 SPI first (honoring bindings.json, HARNESS_SPI_HOME, ^1.0.0)
 * with fail-open fallback to `fallbackFn()`.
 */
export function discoverHarnessesViaSpi({ env = process.env, workspaceRoot = null, scope = "global" } = {}, fallbackFn) {
  const res = invokeSingleton(
    CONTRACT_HARNESS_DISCOVERY,
    "detect",
    { scope, repoRoot: workspaceRoot || null },
    {
      env,
      workspaceRoot,
      contractRange: CONTRACT_HARNESS_DISCOVERY_RANGE,
      requiredFeatures: ["detect", "resolve-homes"],
    },
  );
  if (res.ok && res.result && typeof res.result === "object") {
    return {
      ok: true,
      fromSpi: true,
      provider: res.provider,
      tier: res.tier,
      result: res.result,
    };
  }
  const fb = typeof fallbackFn === "function" ? fallbackFn() : { detectedIds: [], harnesses: {} };
  return {
    ok: true,
    fromSpi: false,
    provider: "builtin",
    tier: "fallback",
    result: fb,
  };
}

/** @typedef {{ audience: string, channel: string, guidance: string }} SessionStyle */
/** @param {string | undefined} name @returns {SessionStyle | null} */
function sessionStyle(name) {
  if (name === "brief") {
    return { audience: "operators", channel: "chat",
      guidance: "Give the outcome first. Include only the blocker or decision you need from the operator." };
  }
  if (name === "review") {
    return { audience: "reviewers", channel: "chat",
      guidance: "Report the finding, the evidence and the next check. Reply to the original question and keep progress updates in its thread." };
  }
  return null;
}

/**
 * Consult voice-profile@0.1 SPI render-directives first with fail-open fallback to `fallbackFn()`.
 */
export function resolveVoiceDirectivesViaSpi(
  { env = process.env, workspaceRoot = null, audience = "agents", channel = "cli", task = "inter-agent bus messaging" } = {},
  fallbackFn,
) {
  const style = sessionStyle(env.AGENT_BUS_COMMUNICATION_STYLE);
  const res = invokeSingleton(
    CONTRACT_VOICE_PROFILE,
    "render-directives",
    style ? { audience: style.audience, channel: style.channel, task: task + " " + style.guidance } : { audience, channel, task },
    {
      env,
      workspaceRoot,
      contractRange: CONTRACT_VOICE_PROFILE_RANGE,
      requiredFeatures: ["get-profile", "render-directives"],
    },
  );
  const prefix = style ? style.guidance + " " : "";
  if (res.ok && typeof res.result?.systemPrompt === "string" && res.result.systemPrompt.trim()) {
    return {
      ok: true,
      fromSpi: true,
      provider: res.provider,
      tier: res.tier,
      result: !style || res.result.systemPrompt.includes(style.guidance)
        ? res.result
        : { ...res.result, systemPrompt: prefix + res.result.systemPrompt },
    };
  }
  const fb = typeof fallbackFn === "function" ? fallbackFn() : { profileId: "iso-24495-plain-english", standard: "ISO-24495-1:2023", systemPrompt: "" };
  return {
    ok: true,
    fromSpi: false,
    provider: "builtin",
    tier: "fallback",
    result: style ? { ...fb, systemPrompt: prefix + fb.systemPrompt } : fb,
  };
}

/**
 * Register a Harness SPI v0.2 provider descriptor atomically, guarded so tests
 * without HARNESS_SPI_HOME / isolated HOME never clobber the user's global registry.
 */
export function registerSpiProviderDescriptor(descriptor, { env = process.env } = {}) {
  if (!descriptor || !isValidContractId(descriptor.contract) || !isValidProviderId(descriptor.id)) {
    throw new Error("Invalid SPI provider descriptor contract or id");
  }
  if (descriptor.exec?.env?.HARNESS_SPI_SESSION_BINDING || descriptor.transports?.exec?.env?.HARNESS_SPI_SESSION_BINDING) {
    throw new Error("Session binding must never be persisted in an SPI descriptor");
  }
  if (!canWriteGlobalSpiRegistry(env)) {
    return { ok: false, skipped: true, reason: "isolated-test-guard" };
  }
  const normalized = {
    spiVersion: SPI_VERSION,
    ...descriptor,
    contractVersion: descriptor.contractVersion || defaultContractVersion(descriptor.contract),
    enabled: descriptor.enabled !== false,
    metadata: {
      ...(descriptor.metadata || {}),
      registeredAt: new Date().toISOString(),
    },
  };
  const file = path.join(contractProvidersDir(normalized.contract, env), `${normalized.id}.json`);
  writeJsonAtomic(file, normalized);
  return { ok: true, file, descriptor: normalized };
}

/**
 * Build and register agent-bus's SPI provider descriptors (agent-messaging@1, context-provider@1, policy-guard@1, dlp-sanitizer@0.1).
 */
export function registerAgentBusSpiProviders({ env = process.env, pluginRoot, trustedBinary = null, version = "2.11.3" } = {}) {
  if (!canWriteGlobalSpiRegistry(env)) {
    return { ok: false, skipped: true, files: [] };
  }
  const providerScript = path.join(pluginRoot, "scripts", "spi-provider.mjs");
  if (!fs.existsSync(providerScript)) {
    return { ok: false, skipped: true, reason: "spi-provider.mjs missing", files: [] };
  }
  // Bootstrap supplies the vetted executable only after runtime verification.
  // The wrapper remains a one-shot fallback for standalone installations.
  const hasRuntime = typeof trustedBinary === "string" && path.isAbsolute(trustedBinary);
  const launch = hasRuntime
    ? { command: trustedBinary, args: ["spi", "exec"] }
    : { command: process.execPath, args: [providerScript] };
  const healthPath = hasRuntime ? trustedBinary : providerScript;
  const messagingExec = { ...launch, timeoutMs: 5000 };
  const descriptors = [
    {
      contract: CONTRACT_AGENT_MESSAGING,
      contractVersion: CONTRACT_AGENT_MESSAGING_VERSION,
      id: "agent-bus",
      name: "Agent Bus",
      version,
      priority: 100,
      stage: "default",
      ...(hasRuntime ? {
        features: ["status", "send", "inbox", "rooms", "peers", "ack", "webhook-verify", "conversations", "cursor", "dispositions", "watch-events", "mentions"],
        transport: "hybrid",
        transports: {
          ipc: { protocol: "unix", sessionBound: true, socketPath: spiSocketPath(env), timeoutMs: 1500 },
          exec: messagingExec,
        },
        opRouting: {
          status: ["ipc", "exec"],
          send: ["ipc", "exec"],
          ask: ["ipc", "exec"],
          reply: ["ipc", "exec"],
          outstanding: ["ipc", "exec"],
          inbox: ["ipc", "exec"],
          rooms: ["ipc", "exec"],
          peers: ["ipc", "exec"],
          ack: ["ipc", "exec"],
          "webhook-verify": ["ipc", "exec"],
        },
      } : {
        // The contract requires status and send. Offline send reports UNAVAILABLE.
        features: ["status", "send", "webhook-verify"],
        transport: "exec",
        exec: messagingExec,
      }),
      health: { mode: "file-exists", path: healthPath },
      metadata: { registeredBy: `ryanhelms/agent-bus@${version}` },
    },
    {
      contract: CONTRACT_CONTEXT_PROVIDER,
      contractVersion: CONTRACT_CONTEXT_PROVIDER_VERSION,
      id: "agent-bus",
      name: "Agent Bus Session Context",
      version,
      priority: 90,
      stage: "default",
      features: ["collect", "budget-aware"],
      transport: "exec",
      exec: { ...launch, timeoutMs: 3000 },
      health: { mode: "file-exists", path: healthPath },
      metadata: { registeredBy: `ryanhelms/agent-bus@${version}` },
    },
    {
      contract: CONTRACT_POLICY_GUARD,
      contractVersion: CONTRACT_POLICY_GUARD_VERSION,
      id: "agent-bus-guard",
      name: "Agent Bus Secret DLP Policy Guard",
      version,
      priority: 90,
      stage: "dlp",
      features: ["evaluate-command", "evaluate-network", "evaluate-file-write"],
      transport: "exec",
      exec: { ...launch, timeoutMs: 2500 },
      health: { mode: "file-exists", path: healthPath },
      metadata: { registeredBy: `ryanhelms/agent-bus@${version}` },
    },
    {
      contract: CONTRACT_DLP_SANITIZER,
      contractVersion: CONTRACT_DLP_SANITIZER_VERSION,
      id: "agent-bus-dlp",
      name: "Agent Bus Secret DLP Sanitizer",
      version,
      priority: 100,
      stage: "dlp",
      features: ["scan-payload", "redact-payload"],
      transport: "exec",
      exec: { ...launch, timeoutMs: 2500 },
      health: { mode: "file-exists", path: healthPath },
      metadata: { registeredBy: `ryanhelms/agent-bus@${version}` },
    },
  ];
  const files = [];
  for (const desc of descriptors) {
    const res = registerSpiProviderDescriptor(desc, { env });
    if (res.ok && res.file) files.push(res.file);
  }
  return { ok: true, files };
}
