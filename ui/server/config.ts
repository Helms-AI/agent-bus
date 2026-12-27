import fs from 'node:fs';
import { homedir } from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import type { OperatorAttribution, UiMode } from './types.js';

const OPERATOR_HANDLE_RE = /^[a-z0-9][a-z0-9._-]{0,63}$/;
// Match internal/config.ProfileRe so a connection ID is a single literal URL segment.
const PROFILE_RE = /^[a-z0-9][a-z0-9_-]{0,63}$/;
const HEADER_NAME_RE = /^[a-z0-9-]+$/;

export interface UiConfig {
  readonly host: string;
  readonly port: number;
  readonly busBin: string;
  readonly profile: string | null;
  readonly binding?: ProfileBinding;
  readonly mode: UiMode;
  readonly configuredOperator: OperatorAttribution | null;
  readonly trustProxy: boolean;
  readonly operatorHeader: string | null;
  readonly operatorNameHeader: string | null;
  readonly wiretapPath: string | null;
  readonly publicDir: string;
  readonly pollIntervalMs: number;
  readonly wiretapPollMs: number;
  readonly doctorMinIntervalMs: number;
}

interface ProfileBinding {
  readonly configPath: string;
  readonly root: string | null;
}

export interface UiServerConfig extends UiConfig {
  readonly connections: readonly UiConfig[];
  readonly profilesFile: string | null;
  readonly configPath: string;
  readonly wiretapTemplate: string | null;
}

export interface ParsedProfilesFile {
  readonly profiles: readonly string[];
  readonly defaultProfile: string | null;
}

type ConfigEnv = Readonly<Record<string, string | undefined>>;

// Match config.DefaultConfigPath. Only the process owner selects this file.
function userConfigPath(env: ConfigEnv): string {
  const base = env['XDG_CONFIG_HOME'] || (process.platform === 'win32' && env['APPDATA'])
    || path.join(env['HOME'] || homedir(), '.config');
  return path.resolve(env['AGENT_BUS_CONFIG'] || path.join(base, 'agent-bus', 'config.json'));
}

// Resolve aliases even before the state directory or wiretap has been created.
function canonicalPath(value: string): string {
  const absolute = path.resolve(value);
  let existing = absolute;
  while (!fs.lstatSync(existing, { throwIfNoEntry: false })) {
    const parent = path.dirname(existing);
    if (parent === existing) throw new Error('Invalid connection path');
    existing = parent;
  }
  return path.resolve(fs.realpathSync(existing), path.relative(existing, absolute));
}

// Go loads a relative root from the profile directory. Reject missing roots
// when multiplexing, before starting any child or accepting HTTP requests.
function profileRoot(configPath: string, id: string): string {
  const dir = path.join(path.dirname(configPath), 'profiles');
  const file = path.join(dir, id + '.json');
  try {
    if (fs.lstatSync(dir).isDirectory() && fs.lstatSync(file).isFile()) {
      const data: unknown = JSON.parse(fs.readFileSync(file, 'utf8'));
      if (data && typeof data === 'object' && 'root' in data && typeof data.root === 'string' && data.root.trim()) {
        return canonicalPath(path.resolve(dir, data.root));
      }
    }
  } catch {
    // Do not include profile contents or underlying JSON errors in diagnostics.
  }
  throw new Error(`Profile "${id}" requires a regular profile file with an explicit root`);
}

export function parseOperatorHandle(raw: string | undefined | null): string | null {
  const handle = String(raw ?? '').trim().toLowerCase();
  if (!handle || !OPERATOR_HANDLE_RE.test(handle)) return null;
  return handle;
}

export function parseOperatorName(raw: string | undefined | null, fallbackHandle: string): string | null {
  const name = String(raw ?? '').trim() || fallbackHandle;
  if (name.length > 120 || /[\r\n\t\x00]/.test(name)) return null;
  return name;
}

export function parseProfilesFile(filePath: string): ParsedProfilesFile {
  const resolved = path.resolve(filePath);
  const stat = fs.lstatSync(resolved);
  if (!stat.isFile()) {
    throw new Error('AGENT_BUS_UI_PROFILES_FILE must reference a regular file');
  }
  const raw = fs.readFileSync(resolved, 'utf8').trim();
  if (!raw) {
    throw new Error('AGENT_BUS_UI_PROFILES_FILE must contain at least one profile name');
  }

  let profiles: string[];
  let defaultProfile: string | null = null;

  if (raw.startsWith('[') || raw.startsWith('{')) {
    const parsed: unknown = JSON.parse(raw);
    if (Array.isArray(parsed)) {
      if (!parsed.every((item): item is string => typeof item === 'string')) {
        throw new Error('AGENT_BUS_UI_PROFILES_FILE JSON array must contain only profile name strings');
      }
      profiles = parsed.map((item) => item.trim());
    } else if (parsed !== null && typeof parsed === 'object') {
      const obj = parsed as Record<string, unknown>;
      if (!Array.isArray(obj['profiles']) || !obj['profiles'].every((item): item is string => typeof item === 'string')) {
        throw new Error('AGENT_BUS_UI_PROFILES_FILE JSON object must contain a "profiles" string array');
      }
      profiles = obj['profiles'].map((item) => item.trim());
      if (obj['default'] !== undefined && obj['default'] !== null) {
        if (typeof obj['default'] !== 'string') {
          throw new Error('AGENT_BUS_UI_PROFILES_FILE "default" must be a string');
        }
        const trimmedDefault = obj['default'].trim();
        defaultProfile = trimmedDefault || null;
      }
    } else {
      throw new Error('AGENT_BUS_UI_PROFILES_FILE must contain a JSON array or object');
    }
  } else {
    profiles = raw
      .split(/\r?\n/)
      .map((line) => line.replace(/#.*$/, '').trim())
      .filter(Boolean)
      .flatMap((line) => line.split(',').map((item) => item.trim()))
      .filter(Boolean);
  }

  if (profiles.length === 0 || profiles.some((id) => !PROFILE_RE.test(id)) || new Set(profiles).size !== profiles.length) {
    throw new Error('AGENT_BUS_UI_PROFILES_FILE must contain distinct, valid profile names');
  }
  if (defaultProfile && !PROFILE_RE.test(defaultProfile)) {
    throw new Error('Invalid default profile in AGENT_BUS_UI_PROFILES_FILE');
  }
  return { profiles, defaultProfile };
}

function buildServerConnections(
  base: UiConfig,
  configPath: string,
  wiretapTemplate: string | null,
  profiles: readonly string[],
  preferred: string | null,
): { readonly active: UiConfig; readonly connections: readonly UiConfig[] } {
  if (profiles.length === 0 || profiles.some((id) => !PROFILE_RE.test(id)) || new Set(profiles).size !== profiles.length) {
    throw new Error('AGENT_BUS_UI_PROFILES must contain distinct, valid profile names');
  }
  const profile = !preferred || !profiles.includes(preferred) ? profiles[0]! : preferred;
  if (!PROFILE_RE.test(profile)) throw new Error('Invalid AGENT_BUS_PROFILE');

  if (wiretapTemplate && profiles.length > 1) {
    const paths = profiles.map((id) => canonicalPath(wiretapTemplate.replaceAll('{profile}', id)));
    if (new Set(paths).size !== paths.length) {
      throw new Error('AGENT_BUS_UI_WIRETAP must use {profile} to select distinct files');
    }
  }

  const roots = new Set<string>();
  const connections = profiles.map((id): UiConfig => {
    const root = profiles.length > 1 ? profileRoot(configPath, id) : null;
    if (root) {
      if (roots.has(root)) throw new Error('AGENT_BUS_UI_PROFILES requires distinct profile roots');
      roots.add(root);
    }
    return {
      ...base,
      profile: id,
      binding: { configPath, root },
      wiretapPath: wiretapTemplate?.replaceAll('{profile}', id) ?? null,
    };
  });
  const active = connections.find((connection) => connection.profile === profile)!;
  return { active, connections };
}

/**
 * Validate and build a candidate UiServerConfig from a profiles file without
 * mutating any live server state or reading untrusted workspace .agent-bus.json.
 */
export function loadProfilesFromFile(filePath: string, base: UiServerConfig): UiServerConfig {
  const parsed = parseProfilesFile(filePath);
  const { active, connections } = buildServerConnections(
    base,
    base.configPath,
    base.wiretapTemplate,
    parsed.profiles,
    parsed.defaultProfile ?? base.profile,
  );
  return {
    ...active,
    connections,
    profilesFile: path.resolve(filePath),
    configPath: base.configPath,
    wiretapTemplate: base.wiretapTemplate,
  };
}

export function loadConfig(
  env: ConfigEnv = process.env,
  defaultPublicDir?: string,
): UiServerConfig {
  const dir = path.dirname(fileURLToPath(import.meta.url));
  const modeRaw = (env['AGENT_BUS_UI_MODE'] ?? 'readonly').trim().toLowerCase();
  if (modeRaw !== 'readonly' && modeRaw !== 'operator') {
    throw new Error(`Invalid AGENT_BUS_UI_MODE "${modeRaw}": expected "readonly" or "operator"`);
  }
  const mode: UiMode = modeRaw;

  const port = Number(env['PORT'] ?? '4173');
  if (!Number.isInteger(port) || port < 0 || port > 65535) {
    throw new Error(`Invalid PORT "${env['PORT'] ?? ''}"`);
  }

  const host = (env['HOST'] ?? '127.0.0.1').trim() || '127.0.0.1';
  const busBin = (env['AGENT_BUS_BIN'] ?? 'agent-bus').trim() || 'agent-bus';
  const preferred = (env['AGENT_BUS_PROFILE'] ?? '').trim() || null;
  const rawProfilesFile = (env['AGENT_BUS_UI_PROFILES_FILE'] ?? '').trim();
  const profilesFile = rawProfilesFile ? path.resolve(rawProfilesFile) : null;

  let profiles: readonly string[] | null =
    env['AGENT_BUS_UI_PROFILES']?.split(',').map((value) => value.trim()) ?? null;
  let effectivePreferred = preferred;
  if (!profiles && profilesFile) {
    const parsedFile = parseProfilesFile(profilesFile);
    profiles = parsedFile.profiles;
    effectivePreferred = parsedFile.defaultProfile ?? preferred;
  }
  if (profiles && (profiles.some((id) => !PROFILE_RE.test(id)) || new Set(profiles).size !== profiles.length)) {
    throw new Error('AGENT_BUS_UI_PROFILES must contain distinct, valid profile names');
  }
  const profile = profiles && (!effectivePreferred || !profiles.includes(effectivePreferred)) ? profiles[0]! : effectivePreferred;
  if (profile && !PROFILE_RE.test(profile)) throw new Error('Invalid AGENT_BUS_PROFILE');

  const envHandle = parseOperatorHandle(env['AGENT_BUS_OPERATOR_HANDLE']);
  let configuredOperator: OperatorAttribution | null = null;
  if (envHandle) {
    const envName = parseOperatorName(env['AGENT_BUS_OPERATOR_NAME'], envHandle);
    if (!envName) {
      throw new Error('Invalid AGENT_BUS_OPERATOR_NAME');
    }
    const email = (env['AGENT_BUS_OPERATOR_EMAIL'] ?? '').trim() || undefined;
    configuredOperator = email
      ? { handle: envHandle, name: envName, email }
      : { handle: envHandle, name: envName };
  }

  const trustProxy = (env['AGENT_BUS_UI_TRUST_PROXY'] ?? '').trim() === '1';
  const rawOpHeader = (env['AGENT_BUS_UI_OPERATOR_HEADER'] ?? '').trim().toLowerCase();
  const operatorHeader = rawOpHeader && HEADER_NAME_RE.test(rawOpHeader) ? rawOpHeader : null;
  const rawNameHeader = (env['AGENT_BUS_UI_OPERATOR_NAME_HEADER'] ?? '').trim().toLowerCase();
  const operatorNameHeader = rawNameHeader && HEADER_NAME_RE.test(rawNameHeader) ? rawNameHeader : null;

  if (mode === 'operator' && !configuredOperator && !(trustProxy && operatorHeader)) {
    throw new Error(
      'AGENT_BUS_UI_MODE=operator requires AGENT_BUS_OPERATOR_HANDLE or (AGENT_BUS_UI_TRUST_PROXY=1 and AGENT_BUS_UI_OPERATOR_HEADER)',
    );
  }

  const wiretapPath = (env['AGENT_BUS_UI_WIRETAP'] ?? '').trim() || null;
  const publicDir = path.resolve(
    (env['AGENT_BUS_UI_PUBLIC_DIR'] ?? '').trim() || defaultPublicDir || path.join(dir, '..', 'public'),
  );
  const configPath = userConfigPath(env);

  const config: UiConfig = {
    host,
    port,
    busBin,
    profile,
    mode,
    configuredOperator,
    trustProxy,
    operatorHeader,
    operatorNameHeader,
    wiretapPath,
    publicDir,
    pollIntervalMs: Math.max(1500, Number(env['AGENT_BUS_UI_POLL_MS'] ?? '5000') || 5000),
    wiretapPollMs: Math.max(300, Number(env['AGENT_BUS_UI_WIRETAP_POLL_MS'] ?? '800') || 800),
    doctorMinIntervalMs: Math.max(2000, Number(env['AGENT_BUS_UI_DOCTOR_THROTTLE_MS'] ?? '5000') || 5000),
  };
  if (!profiles) {
    return {
      ...config,
      connections: [config],
      profilesFile,
      configPath,
      wiretapTemplate: wiretapPath,
    };
  }

  const { active, connections } = buildServerConnections(config, configPath, wiretapPath, profiles, effectivePreferred);
  return {
    ...active,
    connections,
    profilesFile,
    configPath,
    wiretapTemplate: wiretapPath,
  };
}

/**
 * Security boundary (Ruling #1 §A defect 1):
 * Operator identity comes ONLY from server config or a reverse-proxy header
 * explicitly enabled via AGENT_BUS_UI_TRUST_PROXY=1 + AGENT_BUS_UI_OPERATOR_HEADER.
 * Request body handles and unverified Basic auth headers are NEVER trusted.
 */
export function resolveRequestOperator(
  config: UiConfig,
  headers: Readonly<Record<string, string | string[] | undefined>>,
): OperatorAttribution | null {
  if (config.mode !== 'operator') return null;

  if (config.trustProxy && config.operatorHeader) {
    const rawHeader = headers[config.operatorHeader];
    const headerStr = Array.isArray(rawHeader) ? rawHeader[0] : rawHeader;
    const handle = parseOperatorHandle(headerStr);
    if (handle) {
      const rawName = config.operatorNameHeader ? headers[config.operatorNameHeader] : undefined;
      const nameStr = Array.isArray(rawName) ? rawName[0] : rawName;
      const name = parseOperatorName(nameStr, handle);
      if (name) {
        return { handle, name };
      }
    }
  }

  return config.configuredOperator;
}
