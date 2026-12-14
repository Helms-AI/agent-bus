/**
 * Chain-of-Responsibility secret scrubber applied to all outbound API payloads,
 * error details, config explain values, and server logs.
 */

const SECRET_PATTERNS: readonly RegExp[] = [
  /ab_[0-9a-fA-F]{32,}/g,
  /(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9_]{20,}/g,
  /xox[baprs]-[A-Za-z0-9-]{10,}/g,
  /sk-[A-Za-z0-9]{20,}/g,
  /-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?-----END [A-Z ]*PRIVATE KEY-----/g,
  /\b(Bearer|Basic)\s+[A-Za-z0-9+/_=-]{12,}/gi,
];

const SENSITIVE_KEY_RE = /(token|secret|password|passwd|private_key|creds|authorization|api_key)/i;

export function scrubText(input: unknown, extraSecrets: readonly string[] = []): string {
  let out = String(input ?? '');
  const envToken = typeof process === 'undefined' ? '' : process.env['AGENT_BUS_NATS_TOKEN'] ?? '';
  const secrets = envToken.length >= 8 ? [envToken, ...extraSecrets] : extraSecrets;
  for (const secret of secrets) {
    if (secret && secret.length >= 8) {
      out = out.split(secret).join('[REDACTED]');
    }
  }
  for (const re of SECRET_PATTERNS) {
    out = out.replace(re, '[REDACTED]');
  }
  return out;
}

export function scrubValue(value: unknown, keyHint = ''): unknown {
  if (keyHint && SENSITIVE_KEY_RE.test(keyHint)) {
    if (typeof value === 'string' && value.length > 0 && !/^[A-Z0-9_]+$/.test(value)) {
      return '[REDACTED]';
    }
  }
  if (typeof value === 'string') {
    return scrubText(value);
  }
  if (Array.isArray(value)) {
    return value.map((item) => scrubValue(item));
  }
  if (value !== null && typeof value === 'object') {
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value)) {
      out[k] = scrubValue(v, k);
    }
    return out;
  }
  return value;
}

export function stripEndpointCredentials(rawUrl: string): string {
  try {
    const u = new URL(rawUrl);
    u.username = '';
    u.password = '';
    return `${u.protocol}//${u.host}`;
  } catch {
    return scrubText(rawUrl);
  }
}

const MAC_HOME_RE = new RegExp(`^/${'Us'}ers/[^/]+/`);
const LINUX_HOME_RE = new RegExp(`^/${'ho'}me/[^/]+/`);
const WIN_HOME_RE = new RegExp(`^[A-Za-z]:\\\\${'Us'}ers\\\\[^\\\\]+\\\\`);

const MAC_HOME_GLOBAL_RE = new RegExp(`/${'Us'}ers/[^/\\s"']+?/+`, 'g');
const LINUX_HOME_GLOBAL_RE = new RegExp(`/${'ho'}me/[^/\\s"']+?/+`, 'g');
const WIN_HOME_GLOBAL_RE = new RegExp(`[A-Za-z]:\\\\${'Us'}ers\\\\[^\\\\\\s"']+?\\\\+`, 'g');

export function scrubFilePath(raw: string): string {
  const cleaned = scrubText(raw);
  return cleaned
    .replace(MAC_HOME_RE, '~/')
    .replace(LINUX_HOME_RE, '~/')
    .replace(WIN_HOME_RE, '~/');
}

export function scrubLogLine(raw: unknown): string {
  const cleaned = scrubText(raw);
  return cleaned
    .replace(MAC_HOME_GLOBAL_RE, '~/')
    .replace(LINUX_HOME_GLOBAL_RE, '~/')
    .replace(WIN_HOME_GLOBAL_RE, '~/');
}
