import { accessSync, constants as fsConstants, existsSync, realpathSync, statSync } from "node:fs";
import { execFileSync } from "node:child_process";
import { homedir } from "node:os";
import { delimiter, dirname, isAbsolute, join, resolve } from "node:path";

export const EXPECTED_WIRE_VERSION = "1.4.0";
export const MIN_BINARY_VERSION = "2.15.0";

export function parseSemver(raw) {
  const clean = String(raw || "").trim().replace(/^v/, "").split(/[+-]/)[0];
  const parts = clean.split(".").map((n) => Number.parseInt(n, 10));
  if (parts.length !== 3 || parts.some((n) => !Number.isFinite(n) || n < 0)) {
    return null;
  }
  return parts;
}

export function compareSemver(a, b) {
  const pa = parseSemver(a);
  const pb = parseSemver(b);
  if (!pa || !pb) return null;
  for (let i = 0; i < 3; i += 1) {
    if (pa[i] !== pb[i]) return pa[i] > pb[i] ? 1 : -1;
  }
  return 0;
}

function safeRealpath(p) {
  try {
    return realpathSync(p);
  } catch {
    return null;
  }
}

function isInsideDir(candidatePath, parentDir) {
  if (!candidatePath || !parentDir) return false;
  const rel = resolve(candidatePath);
  const base = resolve(parentDir);
  if (rel === base) return true;
  const prefix = base.endsWith("/") || base.endsWith("\\") ? base : `${base}${process.platform === "win32" ? "\\" : "/"}`;
  return rel.startsWith(prefix);
}

function findGitRepoRoot(startDir) {
  let cur = safeRealpath(startDir);
  while (cur) {
    if (existsSync(join(cur, ".git"))) {
      return cur;
    }
    const parent = dirname(cur);
    if (parent === cur) break;
    cur = parent;
  }
  return null;
}

function isWorldWritable(filePath) {
  if (process.platform === "win32") return false;
  try {
    const st = statSync(filePath);
    return (st.mode & 0o002) !== 0;
  } catch {
    return true;
  }
}

function isExecutableFile(filePath) {
  try {
    const st = statSync(filePath);
    if (!st.isFile()) return false;
    if (process.platform !== "win32") {
      accessSync(filePath, fsConstants.X_OK);
    }
    return true;
  } catch {
    return false;
  }
}

function standardUserInstallDirs(env = process.env) {
  const home = env.HOME || env.USERPROFILE || homedir();
  const dirs = [];
  if (home) {
    dirs.push(join(home, ".local", "bin"));
    dirs.push(join(home, "bin"));
    dirs.push(join(home, ".local", "share", "agent-bus", "bin"));
    if (process.platform === "win32") {
      const localApp = env.LOCALAPPDATA || join(home, "AppData", "Local");
      dirs.push(join(localApp, "agent-bus", "bin"));
    }
  }
  if (process.platform !== "win32") {
    dirs.push("/opt/homebrew/bin", "/usr/local/bin", "/usr/bin");
  }
  return dirs;
}

function isStandardTrustedInstallPath(realCand, env = process.env) {
  for (const dir of standardUserInstallDirs(env)) {
    const realDir = safeRealpath(dir);
    if (realDir && isInsideDir(realCand, realDir)) {
      return true;
    }
  }
  return false;
}

/**
 * Determine whether `candidate` resides in a workspace or git working tree.
 * Workspace/repo binaries MUST never be trusted by plugin locators.
 * Standard user/system install dirs (e.g. ~/.local/bin) remain trusted when
 * a user launches their harness from $HOME or / (provided they are not in a git repo).
 */
export function isWorkspaceOrUnsafePath(candidate, cwd = process.cwd(), env = process.env) {
  if (!candidate || !isAbsolute(candidate)) return true;
  const realCand = safeRealpath(candidate);
  if (!realCand) return true;
  if (isWorldWritable(realCand) || isWorldWritable(dirname(realCand))) {
    return true;
  }
  const candRepo = findGitRepoRoot(dirname(realCand));
  if (candRepo) {
    return true;
  }
  const realCwd = safeRealpath(cwd);
  const cwdRepo = realCwd ? findGitRepoRoot(realCwd) : null;
  if (cwdRepo && isInsideDir(realCand, cwdRepo)) {
    return true;
  }
  if (realCwd && isInsideDir(realCand, realCwd)) {
    const home = env.HOME || env.USERPROFILE || homedir();
    const realHome = home ? safeRealpath(home) : null;
    const isHomeOrRootCwd = realCwd === realHome || dirname(realCwd) === realCwd;
    if (!(isHomeOrRootCwd && isStandardTrustedInstallPath(realCand, env))) {
      return true;
    }
  }
  return false;
}

function trustedInstallDirs(env = process.env) {
  const dirs = [];
  if (env.AGENT_BUS_INSTALL_DIR && isAbsolute(env.AGENT_BUS_INSTALL_DIR)) {
    dirs.push(env.AGENT_BUS_INSTALL_DIR);
  }
  dirs.push(...standardUserInstallDirs(env));
  const pathRaw = env.PATH || "";
  for (const entry of pathRaw.split(delimiter)) {
    if (!entry || entry === "." || entry === ".." || !isAbsolute(entry)) {
      continue;
    }
    dirs.push(entry);
  }
  return [...new Set(dirs)];
}

/**
 * Inspect `<bin> --version --json` and enforce version + wire compatibility gates.
 */
export function probeBinaryVersion(binPath, {
  expectedWireVersion = EXPECTED_WIRE_VERSION,
  minVersion = MIN_BINARY_VERSION,
} = {}) {
  let stdout = "";
  try {
    stdout = execFileSync(binPath, ["--version", "--json"], {
      encoding: "utf8",
      timeout: 5000,
      stdio: ["ignore", "pipe", "pipe"],
    });
  } catch (err) {
    return {
      ok: false,
      binPath,
      reason: `failed to execute ${binPath} --version --json: ${err?.message || err}`,
    };
  }
  let desc;
  try {
    desc = JSON.parse(stdout);
  } catch {
    return {
      ok: false,
      binPath,
      reason: `malformed --version --json output from ${binPath}`,
    };
  }
  const version = String(desc?.version || "").replace(/^v/, "").trim();
  const wireVersion = String(desc?.wire_version || "").trim();
  if (wireVersion !== expectedWireVersion) {
    return {
      ok: false,
      binPath,
      version,
      wireVersion,
      reason: `wire_version mismatch: got ${wireVersion || "<empty>"}, require ${expectedWireVersion}`,
    };
  }
  const cmp = compareSemver(version, minVersion);
  if (cmp === null || cmp < 0) {
    return {
      ok: false,
      binPath,
      version,
      wireVersion,
      reason: `binary version ${version || "<empty>"} < required min ${minVersion}`,
    };
  }
  return { ok: true, binPath, version, wireVersion, descriptor: desc };
}

/**
 * Locate the trusted `agent-bus` binary outside any workspace/git directory,
 * verify semver >= MIN_BINARY_VERSION and wire_version == EXPECTED_WIRE_VERSION.
 */
export function resolveTrustedBinary({
  env = process.env,
  cwd = process.cwd(),
  expectedWireVersion = EXPECTED_WIRE_VERSION,
  minVersion = MIN_BINARY_VERSION,
} = {}) {
  const exeName = process.platform === "win32" ? "agent-bus.exe" : "agent-bus";
  const candidates = [];

  if (env.AGENT_BUS_BIN) {
    candidates.push(env.AGENT_BUS_BIN);
  }
  for (const dir of trustedInstallDirs(env)) {
    candidates.push(join(dir, exeName));
  }

  const rejected = [];
  const seenReal = new Set();

  for (const raw of candidates) {
    if (!existsSync(raw) || !isExecutableFile(raw)) {
      continue;
    }
    const real = safeRealpath(raw);
    if (!real || seenReal.has(real)) {
      continue;
    }
    seenReal.add(real);

    if (isWorkspaceOrUnsafePath(raw, cwd, env)) {
      rejected.push({ path: raw, reason: "rejected untrusted workspace or writable path" });
      continue;
    }

    const probe = probeBinaryVersion(real, { expectedWireVersion, minVersion });
    if (!probe.ok) {
      rejected.push({ path: raw, reason: probe.reason });
      continue;
    }
    return { ok: true, ...probe, rejected };
  }

  return {
    ok: false,
    binPath: null,
    rejected,
    reason: rejected.length > 0
      ? `no compatible trusted agent-bus binary found (${rejected.map((r) => `${r.path}: ${r.reason}`).join("; ")})`
      : "agent-bus binary not found in trusted user or system install paths (~/.local/bin, /opt/homebrew/bin, /usr/local/bin, non-workspace PATH)",
  };
}
