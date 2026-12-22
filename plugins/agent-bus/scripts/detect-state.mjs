import { existsSync, readFileSync } from "node:fs";
import { homedir } from "node:os";
import { basename, delimiter, dirname, isAbsolute, join, resolve } from "node:path";
import {
  EXPECTED_WIRE_VERSION,
  MIN_BINARY_VERSION,
  isWorkspaceOrUnsafePath,
  resolveTrustedBinary,
} from "./locate-binary.mjs";
import { discoverHarnessesViaSpi, expandTilde } from "./spi-port.mjs";

export function isPidAlive(pid) {
  if (!Number.isInteger(pid) || pid <= 0) return false;
  try {
    process.kill(pid, 0);
    return true;
  } catch (err) {
    return err?.code === "EPERM";
  }
}

export function mapPlatformArch(platform = process.platform, arch = process.arch) {
  const goosMap = {
    darwin: "darwin",
    linux: "linux",
    win32: "windows",
  };
  const goarchMap = {
    x64: "amd64",
    arm64: "arm64",
  };
  return {
    goos: goosMap[platform] || platform,
    goarch: goarchMap[arch] || arch,
  };
}

export function isTruthyEnv(val) {
  const s = String(val ?? "").trim().toLowerCase();
  return s !== "" && s !== "0" && s !== "false" && s !== "no";
}

export function isAutoSetupDisabled(env = process.env) {
  if (isTruthyEnv(env.AGENT_BUS_NO_AUTO_SETUP)) {
    return true;
  }
  if (isTruthyEnv(env.AGENT_BUS_AUTO_SETUP)) {
    return false;
  }
  for (const key of ["CI", "GITHUB_ACTIONS", "BUILDKITE", "GITLAB_CI"]) {
    if (isTruthyEnv(env[key])) {
      return true;
    }
  }
  return false;
}

export function resolveHome(env = process.env) {
  return env.HOME || env.USERPROFILE || homedir();
}

export function defaultConfigPath(env = process.env, profile = "") {
  const home = resolveHome(env);
  let base;
  if (env.AGENT_BUS_CONFIG) {
    base = env.AGENT_BUS_CONFIG;
  } else if (env.XDG_CONFIG_HOME) {
    base = join(env.XDG_CONFIG_HOME, "agent-bus", "config.json");
  } else if (process.platform === "win32" && env.APPDATA) {
    base = join(env.APPDATA, "agent-bus", "config.json");
  } else {
    base = join(home, ".config", "agent-bus", "config.json");
  }
  if (profile) {
    return join(dirname(base), "profiles", `${profile}.json`);
  }
  return base;
}

/**
 * A profile can hold only an `env` block that selects another trusted config.
 * Follow it once, as the runtime does, so a session profile is not mistaken for
 * a machine that still needs setup.
 */
export function selectedConfigPath(env = process.env, profile = "") {
  const path = defaultConfigPath(env, profile);
  if (!profile) return path;
  const target = readJSONSafe(path)?.env?.AGENT_BUS_CONFIG;
  if (typeof target !== "string" || !target) return path;
  return isAbsolute(target) ? target : join(dirname(path), target);
}

export function defaultStateRoot(env = process.env) {
  const home = resolveHome(env);
  if (env.XDG_STATE_HOME) {
    return join(env.XDG_STATE_HOME, "agent-bus");
  }
  if (process.platform === "win32") {
    const localApp = env.LOCALAPPDATA || join(home, "AppData", "Local");
    return join(localApp, "agent-bus");
  }
  return join(home, ".local", "state", "agent-bus");
}

export function defaultInstallDir(env = process.env, cwd = process.cwd()) {
  if (env.AGENT_BUS_INSTALL_DIR && isAbsolute(env.AGENT_BUS_INSTALL_DIR)) {
    return env.AGENT_BUS_INSTALL_DIR;
  }
  const home = resolveHome(env);
  if (process.platform === "win32") {
    const localApp = env.LOCALAPPDATA || join(home, "AppData", "Local");
    return join(localApp, "agent-bus", "bin");
  }
  const candidate = join(home, ".local", "bin");
  const checkTarget = existsSync(candidate) ? candidate : existsSync(home) ? home : null;
  if (!checkTarget || !isWorkspaceOrUnsafePath(checkTarget, cwd, env)) {
    return candidate;
  }
  return join(home, ".local", "share", "agent-bus", "bin");
}

export function isDirOnPath(dir, env = process.env) {
  const target = resolve(dir);
  const entries = String(env.PATH || "").split(delimiter);
  return entries.some((entry) => entry && isAbsolute(entry) && resolve(entry) === target);
}

function readJSONSafe(filePath) {
  try {
    if (!filePath || !existsSync(filePath)) return null;
    return JSON.parse(readFileSync(filePath, "utf8"));
  } catch {
    return null;
  }
}

function readTextSafe(filePath) {
  try {
    if (!filePath || !existsSync(filePath)) return "";
    return readFileSync(filePath, "utf8");
  } catch {
    return "";
  }
}

function hasMcpServerEntry(doc, name = "agent-bus") {
  if (!doc || typeof doc !== "object") return false;
  if (
    doc.mcpServers &&
    typeof doc.mcpServers === "object" &&
    Object.prototype.hasOwnProperty.call(doc.mcpServers, name)
  ) {
    return true;
  }
  if (
    doc.mcp &&
    typeof doc.mcp === "object" &&
    Object.prototype.hasOwnProperty.call(doc.mcp, name)
  ) {
    return true;
  }
  return false;
}

/**
 * Consult harness-discovery@1 SPI first (honoring bindings.json, HARNESS_SPI_HOME, ^1.0.0)
 * and fail open to built-in directory inspection when zero SPI providers exist.
 * Reports which AI harnesses are installed and whether agent-bus is wired into them.
 */
export function detectHarnesses(env = process.env) {
  const spi = discoverHarnessesViaSpi(
    { env, scope: "global" },
    () => null,
  );
  if (spi.fromSpi && spi.result && typeof spi.result === "object") {
    return detectHarnessesFromSpi(env, spi.result);
  }
  return detectHarnessesBuiltin(env);
}

function detectHarnessesFromSpi(env, spiResult) {
  const detectedIds = new Set(
    Array.isArray(spiResult.detectedIds) ? spiResult.detectedIds.map((x) => String(x).toLowerCase()) : [],
  );
  const spiHarnesses = spiResult.harnesses && typeof spiResult.harnesses === "object" ? spiResult.harnesses : {};

  // Build env overrides from SPI-discovered configDir values when present
  const spiEnv = { ...env };
  const dirOverrides = {
    claude: "CLAUDE_CONFIG_DIR",
    codex: "CODEX_HOME",
    cursor: "CURSOR_CONFIG_DIR",
    opencode: "OPENCODE_CONFIG_DIR",
    antigravity: "GEMINI_CONFIG_DIR",
  };
  for (const [id, envKey] of Object.entries(dirOverrides)) {
    const entry = spiHarnesses[id];
    if (entry && typeof entry.configDir === "string" && entry.configDir.trim() && !spiEnv[envKey]) {
      spiEnv[envKey] = expandTilde(entry.configDir.trim(), env);
    }
  }

  const out = detectHarnessesBuiltin(spiEnv);
  for (const [id, info] of Object.entries(out)) {
    if (detectedIds.has(id) || spiHarnesses[id]?.detected === true) {
      info.installed = true;
      if (spiHarnesses[id]?.configDir) {
        const exp = expandTilde(String(spiHarnesses[id].configDir), env);
        if (!info.configPath) info.configPath = exp;
      }
    }
  }

  // Surface any additional harnesses contributed by a swapped/custom harness-discovery@1 provider
  for (const id of new Set([...detectedIds, ...Object.keys(spiHarnesses)])) {
    const norm = String(id).toLowerCase();
    if (!norm || Object.prototype.hasOwnProperty.call(out, norm)) continue;
    const entry = spiHarnesses[id] || spiHarnesses[norm] || {};
    if (!detectedIds.has(norm) && entry.detected !== true) continue;
    const cfgDir = typeof entry.configDir === "string" ? expandTilde(entry.configDir, env) : "";
    const configured = cfgDir ? hasMcpServerEntry(readJSONSafe(join(cfgDir, "mcp.json")), "agent-bus") : false;
    out[norm] = {
      installed: true,
      configured,
      configPath: cfgDir,
    };
  }
  return out;
}

export function detectHarnessesBuiltin(env = process.env) {
  const home = resolveHome(env);

  // Claude Code
  const claudeDir = env.CLAUDE_CONFIG_DIR || join(home, ".claude");
  const claudeInstalled = existsSync(claudeDir);
  const claudeSettingsPath = join(claudeDir, "settings.json");
  const claudeInstalledPluginsPath = join(claudeDir, "plugins", "installed_plugins.json");
  let claudeConfigured = false;
  if (claudeInstalled) {
    const settingsDoc = readJSONSafe(claudeSettingsPath);
    const enabledInSettings =
      settingsDoc?.enabledPlugins && typeof settingsDoc.enabledPlugins === "object"
        ? Object.entries(settingsDoc.enabledPlugins).some(
            ([k, v]) => (k === "agent-bus" || k.startsWith("agent-bus@")) && Boolean(v),
          )
        : false;
    const mcpInSettings = hasMcpServerEntry(settingsDoc, "agent-bus");
    const installedDoc = readJSONSafe(claudeInstalledPluginsPath);
    const pluginsMap =
      installedDoc?.plugins && typeof installedDoc.plugins === "object" ? installedDoc.plugins : null;
    const inInstalledPlugins = pluginsMap
      ? Object.entries(pluginsMap).some(([k, v]) => {
          if (k !== "agent-bus" && !k.startsWith("agent-bus@")) return false;
          if (Array.isArray(v)) return v.length > 0;
          return Boolean(v && typeof v === "object");
        })
      : false;
    claudeConfigured = enabledInSettings || mcpInSettings || inInstalledPlugins;
  }

  // Codex
  const codexDir = env.CODEX_HOME || join(home, ".codex");
  const codexInstalled = existsSync(codexDir);
  const codexConfigPath = join(codexDir, "config.toml");
  let codexConfigured = false;
  if (codexInstalled) {
    const toml = readTextSafe(codexConfigPath);
    const inToml = toml.split(/\r?\n/).some((line) => {
      const trimmed = line.trim();
      return trimmed !== "" && !trimmed.startsWith("#") && trimmed.includes("agent-bus");
    });
    codexConfigured = inToml || existsSync(join(codexDir, "plugins", "agent-bus"));
  }

  // Antigravity
  let geminiRoot = join(home, ".gemini");
  let agDir = join(geminiRoot, "antigravity");
  let geminiConfigDir = join(geminiRoot, "config");
  if (env.GEMINI_CONFIG_DIR) {
    const base = basename(env.GEMINI_CONFIG_DIR);
    if (base === "config") {
      geminiConfigDir = env.GEMINI_CONFIG_DIR;
      geminiRoot = dirname(env.GEMINI_CONFIG_DIR);
      agDir = join(geminiRoot, "antigravity");
    } else if (base === "antigravity") {
      agDir = env.GEMINI_CONFIG_DIR;
      geminiRoot = dirname(env.GEMINI_CONFIG_DIR);
      geminiConfigDir = join(geminiRoot, "config");
    } else {
      geminiRoot = env.GEMINI_CONFIG_DIR;
      agDir = join(geminiRoot, "antigravity");
      geminiConfigDir = join(geminiRoot, "config");
    }
  }
  const agInstalled = existsSync(agDir) || existsSync(geminiConfigDir);
  const agConfigPath = join(agDir, "mcp_config.json");
  let agConfigured = false;
  if (agInstalled) {
    const agMcpDoc = readJSONSafe(agConfigPath);
    const inMcpConfig = Boolean(
      agMcpDoc?.mcpServers &&
        typeof agMcpDoc.mcpServers === "object" &&
        Object.prototype.hasOwnProperty.call(agMcpDoc.mcpServers, "agent-bus"),
    );
    const inGeminiPlugin =
      existsSync(join(geminiConfigDir, "plugins", "agent-bus", "scripts", "mcp-launch.mjs")) ||
      existsSync(join(agDir, "plugins", "agent-bus", "scripts", "mcp-launch.mjs"));
    agConfigured = inMcpConfig || inGeminiPlugin;
  }

  // Cursor
  const cursorDir = env.CURSOR_CONFIG_DIR || join(home, ".cursor");
  const cursorInstalled = existsSync(cursorDir);
  const cursorConfigPath = join(cursorDir, "mcp.json");
  const cursorConfigured = cursorInstalled && hasMcpServerEntry(readJSONSafe(cursorConfigPath), "agent-bus");

  // OpenCode
  const opencodeDir = env.OPENCODE_CONFIG_DIR || join(home, ".opencode");
  const opencodeInstalled = existsSync(opencodeDir);
  const opencodeJsonPath = join(opencodeDir, "opencode.json");
  const opencodeMcpPath = join(opencodeDir, "mcp.json");
  const opencodeConfigured =
    opencodeInstalled &&
    (hasMcpServerEntry(readJSONSafe(opencodeJsonPath), "agent-bus") ||
      hasMcpServerEntry(readJSONSafe(opencodeMcpPath), "agent-bus"));
  const opencodeConfigPath = existsSync(opencodeJsonPath)
    ? opencodeJsonPath
    : existsSync(opencodeMcpPath)
      ? opencodeMcpPath
      : opencodeJsonPath;

  return {
    claude: {
      installed: claudeInstalled,
      configured: claudeConfigured,
      configPath: claudeSettingsPath,
    },
    codex: {
      installed: codexInstalled,
      configured: codexConfigured,
      configPath: codexConfigPath,
    },
    antigravity: {
      installed: agInstalled,
      configured: agConfigured,
      configPath: agConfigPath,
    },
    cursor: {
      installed: cursorInstalled,
      configured: cursorConfigured,
      configPath: cursorConfigPath,
    },
    opencode: {
      installed: opencodeInstalled,
      configured: opencodeConfigured,
      configPath: opencodeConfigPath,
    },
  };
}

function firstNatsUrl(cfg) {
  if (!cfg || typeof cfg !== "object") return "";
  const adapters = cfg.adapters && typeof cfg.adapters === "object" ? cfg.adapters : {};
  for (const [name, ad] of Object.entries(adapters)) {
    if (!ad || typeof ad !== "object") continue;
    const tp = ad.type || name;
    if (tp !== "nats") continue;
    if (typeof ad.server === "string" && ad.server.trim()) return ad.server.trim();
    if (Array.isArray(ad.servers)) {
      const hit = ad.servers.find((s) => typeof s === "string" && s.trim());
      if (hit) return hit.trim();
    }
  }
  return "";
}

function isLoopbackUrl(raw) {
  if (!raw) return true;
  try {
    const u = new URL(raw);
    const host = (u.hostname || "").toLowerCase();
    return host === "" || host === "127.0.0.1" || host === "localhost" || host === "::1" || host === "[::1]";
  } catch {
    return true;
  }
}

/**
 * Inspect local machine state (<150ms, offline, zero writes) to decide whether
 * Agent Bus is already ready or which first-run setup actions are required.
 */
export function detectState({
  env = process.env,
  cwd = process.cwd(),
  profile = env.AGENT_BUS_PROFILE || "",
  expectedWireVersion = EXPECTED_WIRE_VERSION,
  minVersion = MIN_BINARY_VERSION,
} = {}) {
  const { goos, goarch } = mapPlatformArch();
  const installDir = defaultInstallDir(env, cwd);
  const configPath = selectedConfigPath(env, profile);
  const cfgDoc = readJSONSafe(configPath);
  const stateRoot =
    (cfgDoc && typeof cfgDoc.root === "string" && cfgDoc.root.trim()) ||
    defaultStateRoot(env);

  const onboardingPath = join(stateRoot, "onboarding.json");
  const onboardingDoc = readJSONSafe(onboardingPath);
  const servicePath = join(stateRoot, "service.json");
  const serviceDoc = readJSONSafe(servicePath);

  const binary = resolveTrustedBinary({ env, cwd, expectedWireVersion, minVersion });
  const routes = Array.isArray(cfgDoc?.routes) ? cfgDoc.routes.map(String) : [];
  const hasSlack = routes.includes("slack");
  const hasCustomRoutes = routes.some((r) => r !== "local" && r !== "nats");
  const natsUrl = firstNatsUrl(cfgDoc);
  const isExternalNats = Boolean(natsUrl && !isLoopbackUrl(natsUrl));
  const servicePid =
    Number.isInteger(serviceDoc?.pid) && serviceDoc.pid > 0 ? serviceDoc.pid : null;
  const pidStale =
    servicePid !== null &&
    (serviceDoc?.running === true || serviceDoc?.healthy === true) &&
    !isPidAlive(servicePid);
  const stalePid = pidStale ? servicePid : null;
  const serviceHealthy = Boolean(
    serviceDoc &&
      serviceDoc.running === true &&
      serviceDoc.healthy === true &&
      serviceDoc.draining !== true &&
      !pidStale,
  );
  const harnesses = detectHarnesses(env);
  const unconfiguredHarnesses = Object.entries(harnesses)
    .filter(([, info]) => info.installed && !info.configured)
    .map(([name]) => name);

  let state = "ready";
  const recommendedActions = [];

  if (!binary.ok) {
    const incompatible = (binary.rejected || []).some(
      (r) =>
        String(r.reason || "").includes("wire_version") ||
        String(r.reason || "").includes("< required min"),
    );
    state = incompatible ? "incompatible_binary" : "missing_binary";
    recommendedActions.push(
      `Install signed agent-bus (>= ${minVersion}, wire ${expectedWireVersion}) into ${installDir}`,
    );
    if (!(hasSlack || hasCustomRoutes || isExternalNats || serviceHealthy)) {
      recommendedActions.push("Run agent-bus setup --mode auto");
    }
  } else if (cfgDoc && routes.includes("nats")) {
    if (isExternalNats || serviceHealthy) {
      state = "ready";
    } else {
      state = "service_stopped";
      recommendedActions.push(
        stalePid
          ? `Start local Agent Bus service via agent-bus setup --mode service (previous service PID ${stalePid} is no longer running)`
          : "Start local Agent Bus service via agent-bus setup --mode service",
      );
    }
  } else if (
    (cfgDoc && routes.length > 0) ||
    (onboardingDoc && onboardingDoc.mode === "local")
  ) {
    state = "ready";
  } else if (serviceHealthy) {
    state = "ready";
  } else {
    state = "unconfigured";
    recommendedActions.push("Run agent-bus setup --mode auto to provision local NATS service or local fallback");
  }

  return {
    state,
    ready: state === "ready",
    platform: process.platform,
    arch: process.arch,
    goos,
    goarch,
    autoSetupDisabled: isAutoSetupDisabled(env),
    installDir,
    onPath: isDirOnPath(installDir, env),
    configPath,
    stateRoot,
    onboardingPath,
    servicePath,
    binary: {
      ok: binary.ok,
      binPath: binary.binPath || null,
      version: binary.version || null,
      wireVersion: binary.wireVersion || null,
      reason: binary.reason || null,
      rejected: binary.rejected || [],
    },
    config: {
      exists: Boolean(cfgDoc),
      routes,
      natsUrl: natsUrl || null,
      isExternalNats,
      hasSlack,
      hasCustomRoutes,
    },
    onboarding: {
      exists: Boolean(onboardingDoc),
      mode: onboardingDoc?.mode || null,
      version: onboardingDoc?.version || null,
      completedAt: onboardingDoc?.completed_at || null,
      fallbackReason: onboardingDoc?.fallback_reason || null,
    },
    service: {
      exists: Boolean(serviceDoc),
      running: Boolean(serviceDoc?.running) && !pidStale,
      healthy: serviceHealthy,
      draining: Boolean(serviceDoc?.draining),
      pid: servicePid,
      stalePid,
      mode: serviceDoc?.mode || null,
      natsUrl: serviceDoc?.nats_url || null,
      lastError: serviceDoc?.last_error || null,
    },
    harnesses,
    unconfiguredHarnesses,
    recommendedActions,
  };
}
