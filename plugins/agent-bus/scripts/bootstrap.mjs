#!/usr/bin/env node
import { createHash, createPublicKey, verify as cryptoVerify } from "node:crypto";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import {
  chmodSync,
  existsSync,
  mkdirSync,
  readFileSync,
  renameSync,
  rmSync,
  statSync,
  unlinkSync,
  writeFileSync,
} from "node:fs";
import { dirname, join, basename } from "node:path";
import { gunzipSync, inflateRawSync } from "node:zlib";
import { fileURLToPath } from "node:url";
import { registerAgentBusSpiProviders } from "./spi-port.mjs";
import {
  EXPECTED_WIRE_VERSION,
  MIN_BINARY_VERSION,
  compareSemver,
  isWorkspaceOrUnsafePath,
  probeBinaryVersion,
} from "./locate-binary.mjs";
import { defaultConfigPath, detectState, isPidAlive, mapPlatformArch } from "./detect-state.mjs";

export const DEFAULT_RELEASE_REPO = "ryanhelms/agent-bus";

// Mirrors internal/updater/keys.go DefaultReleasePublicKeyPEM.
export const DEFAULT_RELEASE_PUBLIC_KEY_PEM = `-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAt9sgr3jR63X+eQRyjKBRCo+WuJ00eKG3Ty1Tj1ZoE40=
-----END PUBLIC KEY-----
`;

const execFileAsync = promisify(execFile);

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

/**
 * Cross-process setup lock so concurrent SessionStart + mcp-launch.mjs invocations
 * never race on binary downloads or service installation.
 */
export async function withSetupLock(stateRoot, fn, { timeoutMs = 90000, staleMs = 120000, log = () => {} } = {}) {
  mkdirSync(stateRoot, { recursive: true, mode: 0o700 });
  const lockDir = join(stateRoot, "setup.lock");
  const ownerFile = join(lockDir, "owner.json");
  const deadline = Date.now() + timeoutMs;
  let waited = false;

  while (true) {
    try {
      mkdirSync(lockDir, { mode: 0o700 });
      writeFileSync(
        ownerFile,
        JSON.stringify({ pid: process.pid, startedAt: Date.now() }) + "\n",
        { mode: 0o600 },
      );
      break;
    } catch (err) {
      if (err?.code !== "EEXIST") throw err;
      let stale = false;
      try {
        const info = JSON.parse(readFileSync(ownerFile, "utf8"));
        const age = Date.now() - Number(info.startedAt || 0);
        if (age > staleMs || (info.pid && !isPidAlive(info.pid))) {
          stale = true;
        }
      } catch {
        try {
          const st = statSync(lockDir);
          if (Date.now() - st.mtimeMs > staleMs) stale = true;
        } catch {
          stale = true;
        }
      }
      if (stale) {
        rmSync(lockDir, { recursive: true, force: true });
        continue;
      }
      if (!waited) {
        waited = true;
        log("[agent-bus] Another session is running first-run setup; waiting for completion...");
      }
      if (Date.now() > deadline) {
        throw new Error("timed out waiting for concurrent agent-bus setup lock");
      }
      await sleep(150);
    }
  }

  try {
    return await fn({ waited });
  } finally {
    rmSync(lockDir, { recursive: true, force: true });
  }
}

function validateDownloadUrl(rawUrl, allowLocalHttp) {
  const u = new URL(rawUrl);
  if (u.protocol === "file:") return u;
  if (u.protocol === "https:") return u;
  if (
    allowLocalHttp &&
    u.protocol === "http:" &&
    (u.hostname === "127.0.0.1" || u.hostname === "localhost" || u.hostname === "::1")
  ) {
    return u;
  }
  throw new Error(`refusing non-HTTPS release download URL: ${rawUrl}`);
}

/**
 * Download raw bytes using OS curl (or local file:// read) without Node network imports,
 * preserving repo hygiene while keeping all cryptographic verification fail-closed in JS.
 */
async function downloadBytes(rawUrl, { allowLocalHttp = false, headers = {}, timeoutSec = 30 } = {}) {
  const u = validateDownloadUrl(rawUrl, allowLocalHttp);
  if (u.protocol === "file:") {
    return readFileSync(fileURLToPath(u));
  }
  const curlBin = process.platform === "win32" ? "curl.exe" : "curl";
  const args = ["-fsSL", "--max-time", String(timeoutSec)];
  for (const [k, v] of Object.entries(headers)) {
    args.push("-H", `${k}: ${v}`);
  }
  args.push(rawUrl);
  try {
    const { stdout } = await execFileAsync(curlBin, args, {
      encoding: "buffer",
      maxBuffer: 128 * 1024 * 1024,
    });
    return Buffer.isBuffer(stdout) ? stdout : Buffer.from(stdout);
  } catch (err) {
    const stderr = err?.stderr ? String(err.stderr).trim() : err?.message || String(err);
    throw new Error(`failed to fetch ${rawUrl}: ${stderr}`);
  }
}

export function decodeSignatureBytes(sigBuf) {
  if (sigBuf.length === 64) return sigBuf;
  const trimmed = sigBuf.toString("utf8").trim();
  if (/^[0-9a-fA-F]{128}$/.test(trimmed)) {
    return Buffer.from(trimmed, "hex");
  }
  const b64 = Buffer.from(trimmed, "base64");
  if (b64.length === 64) return b64;
  throw new Error("malformed or empty Ed25519 signature");
}

export function verifyDetachedEd25519(messageBuf, sigBuf, publicKeyPEM = DEFAULT_RELEASE_PUBLIC_KEY_PEM) {
  const rawSig = decodeSignatureBytes(sigBuf);
  const pubKey = createPublicKey(publicKeyPEM);
  const ok = cryptoVerify(null, messageBuf, pubKey, rawSig);
  if (!ok) {
    throw new Error("Ed25519 signature verification failed for checksums.txt");
  }
}

export function parseChecksums(rawText) {
  const out = new Map();
  for (const line of String(rawText).split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed) continue;
    const m = trimmed.match(/^([0-9a-fA-F]{64})\s+\*?(.+)$/);
    if (!m) continue;
    out.set(m[2].trim(), m[1].toLowerCase());
  }
  return out;
}

function sha256Hex(buf) {
  return createHash("sha256").update(buf).digest("hex").toLowerCase();
}

function isSafeArchiveMember(name) {
  if (!name || name.startsWith("/") || name.startsWith("\\") || /^[A-Za-z]:/.test(name)) {
    return false;
  }
  const parts = name.split(/[/\\]+/);
  return !parts.some((p) => p === "..");
}

export function extractBinaryFromTarGz(tgzBuf, exeName) {
  const tar = gunzipSync(tgzBuf);
  let offset = 0;
  while (offset + 512 <= tar.length) {
    const header = tar.subarray(offset, offset + 512);
    if (header.every((b) => b === 0)) break;
    const nameRaw = header.subarray(0, 100).toString("utf8").replace(/\0.*$/, "");
    const prefixRaw = header.subarray(345, 500).toString("utf8").replace(/\0.*$/, "");
    const fullName = prefixRaw ? `${prefixRaw}/${nameRaw}` : nameRaw;
    const sizeOctal = header.subarray(124, 136).toString("utf8").replace(/\0.*$/, "").trim();
    const size = Number.parseInt(sizeOctal || "0", 8);
    const typeFlag = header[156];
    offset += 512;
    if (!Number.isFinite(size) || size < 0 || offset + size > tar.length) {
      throw new Error("corrupt tar archive entry size");
    }
    const content = tar.subarray(offset, offset + size);
    offset += Math.ceil(size / 512) * 512;

    const isRegular = typeFlag === 0 || typeFlag === 48; // \0 or '0'
    if (isRegular && isSafeArchiveMember(fullName) && basename(fullName) === exeName) {
      return Buffer.from(content);
    }
  }
  throw new Error(`archive did not contain expected binary ${exeName}`);
}

export function extractBinaryFromZip(zipBuf, exeName) {
  let eocdOffset = -1;
  for (let i = zipBuf.length - 22; i >= Math.max(0, zipBuf.length - 65557); i -= 1) {
    if (zipBuf.readUInt32LE(i) === 0x06054b50) {
      eocdOffset = i;
      break;
    }
  }
  if (eocdOffset < 0) throw new Error("invalid zip archive: EOCD not found");
  const cdEntries = zipBuf.readUInt16LE(eocdOffset + 10);
  let cdOffset = zipBuf.readUInt32LE(eocdOffset + 16);

  for (let i = 0; i < cdEntries; i += 1) {
    if (zipBuf.readUInt32LE(cdOffset) !== 0x02014b50) {
      throw new Error("corrupt zip central directory");
    }
    const method = zipBuf.readUInt16LE(cdOffset + 10);
    const compSize = zipBuf.readUInt32LE(cdOffset + 20);
    const nameLen = zipBuf.readUInt16LE(cdOffset + 28);
    const extraLen = zipBuf.readUInt16LE(cdOffset + 30);
    const commentLen = zipBuf.readUInt16LE(cdOffset + 32);
    const localOff = zipBuf.readUInt32LE(cdOffset + 42);
    const name = zipBuf.subarray(cdOffset + 46, cdOffset + 46 + nameLen).toString("utf8");
    cdOffset += 46 + nameLen + extraLen + commentLen;

    if (!isSafeArchiveMember(name) || basename(name) !== exeName) continue;
    if (zipBuf.readUInt32LE(localOff) !== 0x04034b50) {
      throw new Error("corrupt zip local header");
    }
    const lNameLen = zipBuf.readUInt16LE(localOff + 26);
    const lExtraLen = zipBuf.readUInt16LE(localOff + 28);
    const dataStart = localOff + 30 + lNameLen + lExtraLen;
    const compData = zipBuf.subarray(dataStart, dataStart + compSize);
    if (method === 0) return Buffer.from(compData);
    if (method === 8) return inflateRawSync(compData);
    throw new Error(`unsupported zip compression method ${method}`);
  }
  throw new Error(`zip archive did not contain expected binary ${exeName}`);
}

function readTrustedReleaseSource(env = process.env) {
  try {
    const cfgDir = dirname(defaultConfigPath(env));
    const srcPath = join(cfgDir, "release-source.json");
    if (!existsSync(srcPath)) return null;
    const doc = JSON.parse(readFileSync(srcPath, "utf8"));
    return doc && typeof doc === "object" ? doc : null;
  } catch {
    return null;
  }
}

/**
 * Download, verify (Ed25519 + SHA-256 fail-closed), stage, preflight, and atomically
 * install the signed Go agent-bus binary into a trusted user directory.
 */
export async function installSignedBinary({
  env = process.env,
  cwd = process.cwd(),
  installDir,
  stateRoot,
  goos,
  goarch,
  log = () => {},
} = {}) {
  const mapped = mapPlatformArch();
  const targetOS = goos || mapped.goos;
  const targetArch = goarch || mapped.goarch;
  const exeName = targetOS === "windows" ? "agent-bus.exe" : "agent-bus";
  const targetPath = join(installDir, exeName);

  mkdirSync(installDir, { recursive: true, mode: 0o755 });
  if (isWorkspaceOrUnsafePath(installDir, cwd, env)) {
    throw new Error(`refusing to install agent-bus into untrusted workspace/writable dir: ${installDir}`);
  }

  const releaseSrc = readTrustedReleaseSource(env);
  const repo = env.AGENT_BUS_RELEASE_REPO || releaseSrc?.repo || DEFAULT_RELEASE_REPO;
  const apiOverride = env.AGENT_BUS_RELEASE_API_URL || releaseSrc?.api_url || "";
  const apiBase = (apiOverride || "https://api.github.com").replace(/\/+$/, "");
  const allowLocalHttp = Boolean(apiOverride);
  const pubKeyPEM =
    env.AGENT_BUS_RELEASE_PUBLIC_KEY_PEM ||
    releaseSrc?.public_key_pem ||
    DEFAULT_RELEASE_PUBLIC_KEY_PEM;

  const headers = {
    Accept: "application/vnd.github+json",
    "User-Agent": `agent-bus-plugin-bootstrap/${MIN_BINARY_VERSION}`,
  };
  if (env.GITHUB_TOKEN) {
    headers.Authorization = `Bearer ${env.GITHUB_TOKEN}`;
  }

  const releaseUrl = `${apiBase}/repos/${repo}/releases/latest`;
  log(`[agent-bus] Fetching latest signed release metadata for ${targetOS}/${targetArch}...`);
  const relRaw = await downloadBytes(releaseUrl, { allowLocalHttp, headers });
  const rel = JSON.parse(relRaw.toString("utf8"));
  const assets = Array.isArray(rel.assets) ? rel.assets : [];
  const findAsset = (name) => assets.find((a) => a && a.name === name && a.browser_download_url);

  const manifestAsset = findAsset("release-manifest.json");
  const checksumsAsset = findAsset("checksums.txt");
  const sigAsset = findAsset("checksums.txt.sig");
  if (!manifestAsset || !checksumsAsset || !sigAsset) {
    throw new Error("release is missing required signed artifacts (release-manifest.json, checksums.txt, checksums.txt.sig)");
  }

  log("[agent-bus] Verifying Ed25519 signature (checksums.txt.sig) and manifest checksum...");
  const checksumsBuf = await downloadBytes(checksumsAsset.browser_download_url, { allowLocalHttp, headers });
  const sigBuf = await downloadBytes(sigAsset.browser_download_url, { allowLocalHttp, headers });
  verifyDetachedEd25519(checksumsBuf, sigBuf, pubKeyPEM);

  const sums = parseChecksums(checksumsBuf.toString("utf8"));
  const manifestBuf = await downloadBytes(manifestAsset.browser_download_url, { allowLocalHttp, headers });
  const expectedManifestSum = sums.get("release-manifest.json");
  if (!expectedManifestSum || sha256Hex(manifestBuf) !== expectedManifestSum) {
    throw new Error("release-manifest.json SHA-256 verification failed against signed checksums.txt");
  }

  const manifest = JSON.parse(manifestBuf.toString("utf8"));
  const ver = String(manifest.version || "").replace(/^v/, "").trim();
  const wireVer = String(manifest.wire_version || "").trim();
  if (wireVer !== EXPECTED_WIRE_VERSION) {
    throw new Error(`release wire_version ${wireVer} != required ${EXPECTED_WIRE_VERSION}`);
  }
  const cmp = compareSemver(ver, MIN_BINARY_VERSION);
  if (cmp === null || cmp < 0) {
    throw new Error(`release version ${ver} < required minimum ${MIN_BINARY_VERSION}`);
  }

  const ext = targetOS === "windows" ? "zip" : "tar.gz";
  const archiveName = `agent-bus_${ver}_${targetOS}_${targetArch}.${ext}`;
  const archiveAsset = findAsset(archiveName);
  if (!archiveAsset) {
    throw new Error(`release v${ver} does not provide asset ${archiveName}`);
  }
  const expectedArchiveSum = sums.get(archiveName);
  if (!expectedArchiveSum) {
    throw new Error(`signed checksums.txt missing SHA-256 entry for ${archiveName}`);
  }

  log(`[agent-bus] Downloading ${archiveName} and checking SHA-256 digest...`);
  const archiveBuf = await downloadBytes(archiveAsset.browser_download_url, { allowLocalHttp, headers, timeoutSec: 90 });
  if (sha256Hex(archiveBuf) !== expectedArchiveSum) {
    throw new Error(`SHA-256 mismatch for ${archiveName}; refusing tampered binary`);
  }

  const binBuf =
    ext === "zip"
      ? extractBinaryFromZip(archiveBuf, exeName)
      : extractBinaryFromTarGz(archiveBuf, exeName);

  const stageDir = join(stateRoot, "staging");
  mkdirSync(stageDir, { recursive: true, mode: 0o700 });
  const stageFile = join(stageDir, `${exeName}.tmp.${process.pid}.${Date.now()}`);
  try {
    writeFileSync(stageFile, binBuf, { mode: 0o755 });
    if (process.platform !== "win32") chmodSync(stageFile, 0o755);

    log("[agent-bus] Running binary preflight verification...");
    const probe = probeBinaryVersion(stageFile);
    if (!probe.ok) {
      throw new Error(`staged binary preflight failed: ${probe.reason}`);
    }

    const tempTarget = join(installDir, `.${exeName}.swap.${process.pid}.${Date.now()}`);
    writeFileSync(tempTarget, binBuf, { mode: 0o755 });
    if (process.platform !== "win32") chmodSync(tempTarget, 0o755);
    if (process.platform === "win32" && existsSync(targetPath)) {
      const oldPath = `${targetPath}.old.${Date.now()}`;
      try {
        renameSync(targetPath, oldPath);
        renameSync(tempTarget, targetPath);
        try { unlinkSync(oldPath); } catch {}
      } catch (swapErr) {
        try { renameSync(oldPath, targetPath); } catch {}
        try { unlinkSync(tempTarget); } catch {}
        throw swapErr;
      }
    } else {
      renameSync(tempTarget, targetPath);
    }

    log(`[agent-bus] Installed verified agent-bus v${probe.version} to ${targetPath}`);
    return {
      ok: true,
      binPath: targetPath,
      version: probe.version,
      wireVersion: probe.wireVersion,
      archiveName,
    };
  } finally {
    rmSync(stageFile, { force: true });
  }
}

function resolveActiveNatsUrl(detected) {
  return (
    (detected?.service?.healthy ? detected.service.natsUrl : null) ||
    detected?.config?.natsUrl ||
    null
  );
}

function resolveReadyMode(detected) {
  const activeNatsUrl = resolveActiveNatsUrl(detected);
  if (detected?.config?.isExternalNats) return "external";
  if (detected?.config?.hasSlack && !activeNatsUrl) return "slack";
  if (detected?.service?.healthy) return "service";
  if (detected?.config?.hasSlack) return "slack";
  return detected?.onboarding?.mode || "local";
}

export function formatReadyBanner({ version, mode, natsUrl, routes, identity }) {
  const parts = [];
  if (version) parts.push(`v${version}`);
  const effectiveMode =
    !natsUrl && Array.isArray(routes) && routes.includes("slack") && (!mode || mode === "local")
      ? "slack"
      : mode;
  if (effectiveMode) parts.push(`mode=${effectiveMode}`);
  if (natsUrl) {
    parts.push(`nats=${natsUrl}`);
  } else if (Array.isArray(routes) && routes.length > 0) {
    parts.push(`routes=${routes.join(",")}`);
  }
  if (identity) parts.push(`identity=${identity}`);
  const detail = parts.length > 0 ? ` (${parts.join(", ")})` : "";
  return `agent-bus is ready and connected${detail}`;
}

async function queryRuntimeStatus(binPath, env) {
  try {
    const { stdout } = await execFileAsync(binPath, ["status", "--json"], {
      encoding: "utf8",
      env,
      timeout: 5000,
    });
    return JSON.parse(stdout);
  } catch {
    return null;
  }
}

const ENV_VAR_NAME_RE = /^[A-Za-z_][A-Za-z0-9_]*$/;

function assertEnvVarName(flag, val) {
  const trimmed = String(val || "").trim();
  if (!trimmed) return "";
  if (!ENV_VAR_NAME_RE.test(trimmed)) {
    throw new Error(`${flag} must be an environment variable name (e.g. AGENT_BUS_NATS_TOKEN), never a literal secret`);
  }
  return trimmed;
}

function assertNoUrlCredentials(raw) {
  for (const part of String(raw || "").split(",")) {
    const trimmed = part.trim();
    if (!trimmed) continue;
    let parsed;
    try {
      parsed = new URL(trimmed);
    } catch {
      continue;
    }
    if (parsed.username || parsed.password) {
      throw new Error(
        "external-nats URL must not embed credentials; pass --token-env, --user-env/--password-env, or --creds-file instead",
      );
    }
  }
}

export function buildSetupArgs({
  mode = "auto",
  externalNats = "",
  profile = "",
  caFile = "",
  tokenEnv = "",
  userEnv = "",
  passwordEnv = "",
  credsFile = "",
} = {}) {
  const args = ["setup", "--mode", mode, "--non-interactive", "--json"];
  if (profile) args.push("--profile", String(profile).trim());
  if (externalNats) {
    assertNoUrlCredentials(externalNats);
    args.push("--external-nats", String(externalNats).trim());
  }
  if (caFile) args.push("--ca-file", String(caFile).trim());
  if (tokenEnv) args.push("--token-env", assertEnvVarName("--token-env", tokenEnv));
  if (userEnv) args.push("--user-env", assertEnvVarName("--user-env", userEnv));
  if (passwordEnv) args.push("--password-env", assertEnvVarName("--password-env", passwordEnv));
  if (credsFile) args.push("--creds-file", String(credsFile).trim());
  return args;
}

async function runGoSetup(
  binPath,
  {
    mode = "auto",
    externalNats = "",
    profile = "",
    caFile = "",
    tokenEnv = "",
    userEnv = "",
    passwordEnv = "",
    credsFile = "",
    env = process.env,
    cwd = process.cwd(),
  },
) {
  const args = buildSetupArgs({
    mode,
    externalNats,
    profile,
    caFile,
    tokenEnv,
    userEnv,
    passwordEnv,
    credsFile,
  });

  const childEnv = { ...env };
  try {
    const { stdout } = await execFileAsync(binPath, args, {
      cwd,
      encoding: "utf8",
      env: childEnv,
      timeout: 45000,
    });
    return JSON.parse(stdout);
  } catch (err) {
    const detail = err?.stderr ? String(err.stderr).trim() : err?.message || String(err);
    throw new Error(`agent-bus setup failed: ${detail}`);
  }
}

/**
 * Automatically inspect local state and perform whatever first-run steps are needed
 * (binary install, OS service + TLS + profile setup, connectivity verification),
 * emitting transparent progress lines and returning the final ready-and-connected summary.
 */
function ensureSpiRegistered(env, version, trustedBinary) {
  try {
    const pluginRoot = dirname(dirname(fileURLToPath(import.meta.url)));
    registerAgentBusSpiProviders({ env, pluginRoot, trustedBinary, version: version || MIN_BINARY_VERSION });
  } catch {
    // fail-open: SPI registration never blocks bootstrap readiness
  }
}

export async function ensureReady({
  mode = "",
  externalNats = "",
  profile = process.env.AGENT_BUS_PROFILE || "",
  caFile = "",
  tokenEnv = "",
  userEnv = "",
  passwordEnv = "",
  credsFile = "",
  env = process.env,
  cwd = process.cwd(),
  force = false,
  skipStatusQuery = false,
  log = (line) => process.stderr.write(`${line}\n`),
} = {}) {
  const initial = detectState({ env, cwd, profile });
  if (initial.ready && !force) {
    ensureSpiRegistered(env, initial.binary.version, initial.binary.binPath);
    const st = skipStatusQuery ? null : await queryRuntimeStatus(initial.binary.binPath, env);
    const readyMode = resolveReadyMode(initial);
    const activeNatsUrl = resolveActiveNatsUrl(initial);
    const readyMessage = formatReadyBanner({
      version: initial.binary.version,
      wireVersion: initial.binary.wireVersion,
      mode: readyMode,
      natsUrl: activeNatsUrl,
      routes: st?.routes || initial.config.routes,
      identity: st?.mailbox || st?.agent || null,
    });
    return {
      ok: true,
      alreadyReady: true,
      performedSetup: false,
      state: "ready",
      binPath: initial.binary.binPath,
      version: initial.binary.version,
      wireVersion: initial.binary.wireVersion,
      mode: readyMode,
      onPath: initial.onPath,
      installDir: initial.installDir,
      readyMessage,
      steps: [],
      detected: initial,
    };
  }

  if (initial.autoSetupDisabled && !force) {
    return {
      ok: false,
      skipped: true,
      performedSetup: false,
      state: initial.state,
      reason: "automatic setup is disabled (CI or AGENT_BUS_NO_AUTO_SETUP)",
      detected: initial,
      steps: [],
    };
  }

  const steps = [];
  const emit = (line) => {
    steps.push(line);
    log(line);
  };

  return withSetupLock(
    initial.stateRoot,
    async () => {
      const current = detectState({ env, cwd, profile });
      if (current.ready && !force) {
        ensureSpiRegistered(env, current.binary.version, current.binary.binPath);
        const st = skipStatusQuery ? null : await queryRuntimeStatus(current.binary.binPath, env);
        const readyMode = resolveReadyMode(current);
        const activeNatsUrl = resolveActiveNatsUrl(current);
        const readyMessage = formatReadyBanner({
          version: current.binary.version,
          wireVersion: current.binary.wireVersion,
          mode: readyMode,
          natsUrl: activeNatsUrl,
          routes: st?.routes || current.config.routes,
          identity: st?.mailbox || st?.agent || null,
        });
        return {
          ok: true,
          alreadyReady: true,
          performedSetup: false,
          state: "ready",
          binPath: current.binary.binPath,
          version: current.binary.version,
          wireVersion: current.binary.wireVersion,
          mode: readyMode,
          onPath: current.onPath,
          installDir: current.installDir,
          readyMessage,
          steps,
          detected: current,
        };
      }

      let binPath = current.binary.binPath;
      let binVersion = current.binary.version;
      let wireVersion = current.binary.wireVersion;
      let installedBinary = false;

      if (current.state === "missing_binary" || current.state === "incompatible_binary") {
        emit(
          `[agent-bus] First-run setup (${current.state}): installing signed Go binary for ${current.goos}/${current.goarch}...`,
        );
        const installed = await installSignedBinary({
          env,
          cwd,
          installDir: current.installDir,
          stateRoot: current.stateRoot,
          goos: current.goos,
          goarch: current.goarch,
          log: emit,
        });
        binPath = installed.binPath;
        binVersion = installed.version;
        wireVersion = installed.wireVersion;
        installedBinary = true;
      }

      const explicitSetupRequested = Boolean(
        force ||
          mode ||
          externalNats ||
          caFile ||
          tokenEnv ||
          userEnv ||
          passwordEnv ||
          credsFile,
      );
      if (installedBinary && !explicitSetupRequested) {
        const postInstall = detectState({ env, cwd, profile });
        if (postInstall.ready) {
          ensureSpiRegistered(env, postInstall.binary.version || binVersion, binPath);
          const st = skipStatusQuery ? null : await queryRuntimeStatus(binPath, env);
          const readyMode = resolveReadyMode(postInstall);
          const activeNatsUrl = resolveActiveNatsUrl(postInstall);
          const readyMessage = formatReadyBanner({
            version: postInstall.binary.version || binVersion,
            wireVersion: postInstall.binary.wireVersion || wireVersion,
            mode: readyMode,
            natsUrl: activeNatsUrl,
            routes: st?.routes || postInstall.config.routes,
            identity: st?.mailbox || st?.agent || null,
          });
          emit(
            `[agent-bus] Preserved existing Agent Bus configuration (mode=${readyMode}); skipped re-running setup.`,
          );
          emit(`[agent-bus] ${readyMessage}`);
          return {
            ok: true,
            alreadyReady: false,
            performedSetup: true,
            binaryUpgradedOnly: true,
            state: "ready",
            binPath,
            version: postInstall.binary.version || binVersion,
            wireVersion: postInstall.binary.wireVersion || wireVersion,
            mode: readyMode,
            onPath: postInstall.onPath,
            installDir: postInstall.installDir,
            readyMessage,
            steps,
            detected: postInstall,
          };
        }
      }

      const setupMode = externalNats ? "external" : mode || env.AGENT_BUS_SETUP_MODE || "auto";
      emit(`[agent-bus] Configuring Agent Bus runtime (mode=${setupMode}) and verifying connectivity...`);
      const setupRes = await runGoSetup(binPath, {
        mode: setupMode,
        externalNats,
        profile,
        caFile,
        tokenEnv,
        userEnv,
        passwordEnv,
        credsFile,
        env,
        cwd,
      });

      if (Array.isArray(setupRes?.steps)) {
        for (const s of setupRes.steps) {
          if (!String(s).startsWith("agent-bus is ready and connected")) {
            emit(`[agent-bus] ${s}`);
          }
        }
      }

      const post = detectState({ env, cwd, profile });
      const activeNatsUrl = setupRes?.nats_url || resolveActiveNatsUrl(post);
      const readyMode =
        post.config.hasSlack && !activeNatsUrl
          ? "slack"
          : setupRes?.mode || resolveReadyMode(post);
      const readyMessage = formatReadyBanner({
        version: setupRes?.version || binVersion,
        wireVersion: setupRes?.wire_version || wireVersion,
        mode: readyMode,
        natsUrl: activeNatsUrl,
        routes: setupRes?.routes || post.config.routes,
        identity: setupRes?.identity,
      });
      emit(`[agent-bus] ${readyMessage}`);
      ensureSpiRegistered(env, setupRes?.version || binVersion, binPath);

      return {
        ok: true,
        alreadyReady: false,
        performedSetup: true,
        state: "ready",
        binPath,
        version: setupRes?.version || binVersion,
        wireVersion: setupRes?.wire_version || wireVersion,
        mode: readyMode,
        fallbackReason: setupRes?.fallback_reason || null,
        onPath: post.onPath,
        installDir: post.installDir,
        readyMessage,
        setupResult: setupRes,
        steps,
        detected: post,
      };
    },
    { log: emit },
  );
}

// Direct CLI entrypoint: `node bootstrap.mjs [--mode auto|service|local|external] [--external-nats URL] [--ca-file PATH] [--token-env VAR] [--user-env VAR] [--password-env VAR] [--creds-file PATH] [--profile NAME] [--force] [--json]`
const isDirect = process.argv[1] && fileURLToPath(import.meta.url) === process.argv[1];
if (isDirect) {
  const args = process.argv.slice(2);
  let mode = "";
  let externalNats = "";
  let profile = process.env.AGENT_BUS_PROFILE || "";
  let caFile = "";
  let tokenEnv = "";
  let userEnv = "";
  let passwordEnv = "";
  let credsFile = "";
  let force = false;
  let asJson = false;
  let cliError = "";
  const forbiddenSecretFlags = ["--token", "--password", "--passwd", "--secret"];
  for (let i = 0; i < args.length; i += 1) {
    const a = args[i];
    if (forbiddenSecretFlags.some((f) => a === f || a.startsWith(`${f}=`))) {
      cliError = `refusing literal secret flag ${a.split("=")[0]}; use --token-env, --user-env/--password-env, or --creds-file instead`;
      break;
    }
    if (a === "--json") asJson = true;
    else if (a === "--force") force = true;
    else if (a === "--mode" && args[i + 1]) mode = args[++i];
    else if (a.startsWith("--mode=")) mode = a.slice("--mode=".length);
    else if (a === "--external-nats" && args[i + 1]) externalNats = args[++i];
    else if (a.startsWith("--external-nats=")) externalNats = a.slice("--external-nats=".length);
    else if (a === "--profile" && args[i + 1]) profile = args[++i];
    else if (a.startsWith("--profile=")) profile = a.slice("--profile=".length);
    else if (a === "--ca-file" && args[i + 1]) caFile = args[++i];
    else if (a.startsWith("--ca-file=")) caFile = a.slice("--ca-file=".length);
    else if (a === "--token-env" && args[i + 1]) tokenEnv = args[++i];
    else if (a.startsWith("--token-env=")) tokenEnv = a.slice("--token-env=".length);
    else if (a === "--user-env" && args[i + 1]) userEnv = args[++i];
    else if (a.startsWith("--user-env=")) userEnv = a.slice("--user-env=".length);
    else if (a === "--password-env" && args[i + 1]) passwordEnv = args[++i];
    else if (a.startsWith("--password-env=")) passwordEnv = a.slice("--password-env=".length);
    else if (a === "--creds-file" && args[i + 1]) credsFile = args[++i];
    else if (a.startsWith("--creds-file=")) credsFile = a.slice("--creds-file=".length);
  }
  try {
    if (cliError) throw new Error(cliError);
    const res = await ensureReady({
      mode,
      externalNats,
      profile,
      caFile,
      tokenEnv,
      userEnv,
      passwordEnv,
      credsFile,
      force,
      log: (line) => process.stderr.write(`${line}\n`),
    });
    if (asJson) {
      process.stdout.write(`${JSON.stringify(res, null, 2)}\n`);
    } else if (res.ok) {
      process.stdout.write(`${res.readyMessage}\n`);
    } else {
      process.stderr.write(`[agent-bus] setup did not complete: ${res.reason}\n`);
      process.exitCode = 1;
    }
  } catch (err) {
    const msg = err?.message || String(err);
    if (asJson) {
      process.stdout.write(`${JSON.stringify({ ok: false, error: msg }, null, 2)}\n`);
    } else {
      process.stderr.write(`[agent-bus] setup failed: ${msg}\n`);
    }
    process.exitCode = 1;
  }
}
