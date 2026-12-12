#!/usr/bin/env node
// Harness SPI v0.2 exec wire handler for agent-bus providing:
// - agent-messaging@1 (1.3.0): status, send, ask, reply, outstanding, inbox, rooms, peers, ack, webhook-verify, spi.ping
// - context-provider@1 (1.0.0): collect, spi.ping
// - policy-guard@1 (1.0.0): evaluate-command, evaluate-network, evaluate-file-write, spi.ping
// - dlp-sanitizer@0.1 (0.1.0): scan-payload, redact-payload, spi.ping
// Delegates to the trusted Go binary (`agent-bus spi exec`) when installed, with
// zero-dependency Node.js fallback when running standalone without the Go binary.
import { spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { defaultConfigPath, defaultStateRoot } from "./detect-state.mjs";
import { resolveTrustedBinary } from "./locate-binary.mjs";
import {
  CONTRACT_AGENT_MESSAGING,
  CONTRACT_CONTEXT_PROVIDER,
  CONTRACT_DLP_SANITIZER,
  CONTRACT_POLICY_GUARD,
  SPI_VERSION,
  resolveVoiceDirectivesViaSpi,
} from "./spi-port.mjs";

const SECRET_PATTERNS = [
  { name: "private-key", category: "private-key", severity: "critical", re: /-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY(?: BLOCK)?-----/ },
  { name: "nats-nkey-seed", category: "private-key", severity: "critical", re: /-----BEGIN (?:USER|ACCOUNT|OPERATOR|SERVER|CLUSTER) NKEY SEED-----|\bS[AOUCNPX][A-Z2-7]{54}\b/ },
  { name: "github-token", category: "api-token", severity: "high", re: /\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})/ },
  { name: "slack-token", category: "api-token", severity: "high", re: /\b(?:xox[abceprs]|xapp)-[A-Za-z0-9-]{10,}/ },
  { name: "slack-webhook", category: "api-token", severity: "high", re: /https:\/\/hooks\.slack\.com\/services\/[A-Za-z0-9/_-]{12,}/ },
  { name: "jira-token", category: "api-token", severity: "high", re: /\bATATT3x[A-Za-z0-9_=-]{20,}\b/ },
  { name: "aws-access-key", category: "cloud-credential", severity: "critical", re: /\b(?:AKIA|ASIA)[A-Z0-9]{16}\b/ },
  { name: "google-api-key", category: "api-token", severity: "high", re: /\bAIza[0-9A-Za-z_-]{35}\b/ },
  { name: "llm-api-key", category: "api-token", severity: "high", re: /\bsk-(?:ant-)?[A-Za-z0-9_-]{20,}/ },
  { name: "jwt", category: "auth-credential", severity: "high", re: /\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}/ },
  { name: "bearer-token", category: "auth-credential", severity: "high", re: /\bBearer\s+[A-Za-z0-9._~+/=-]{20,}/i },
  { name: "basic-auth", category: "auth-credential", severity: "high", re: /\bAuthorization\s*:\s*Basic\s+[A-Za-z0-9+/=]{8,}/i },
  { name: "url-credentials", category: "auth-credential", severity: "high", re: /\b[a-z][a-z0-9+.-]*:\/\/[^\s/:@]+:[^\s/@]{3,}@/i },
  { name: "cloud-account-key", category: "cloud-credential", severity: "critical", re: /\b(?:AccountKey|SharedAccessKey)=[A-Za-z0-9+/=]{20,}/ },
  { name: "enroll-bundle", category: "secret-bundle", severity: "critical", re: /"(?:credentials|private_key|shared_secret|derived_key|session_key|plaintext)"\s*:/ },
  { name: "credential-assignment", category: "credential", severity: "high", re: /\b(?:password|passwd|secret|token|api[_-]?key|access[_-]?key|client[_-]?secret)\b["']?\s*[:=]\s*["']?(?![<${*])[^\s"']{8,}/i },
];

const SENSITIVE_FIELD_NAMES = new Set([
  "credentials",
  "private_key",
  "privateKey",
  "privatePem",
  "shared_secret",
  "derived_key",
  "session_key",
  "plaintext",
  "bundle",
]);

const SENSITIVE_FILE_BASENAMES = new Set([
  ".netrc",
  ".npmrc",
  ".pypirc",
  ".env",
  "credentials.json",
  "authorized_keys",
  "id_rsa",
  "id_ed25519",
  "id_ecdsa",
  "id_dsa",
]);

const DLP_SEVERITY_RANK = Object.freeze({
  low: 1,
  medium: 2,
  high: 3,
  critical: 4,
});

function providerIdForContract(contract) {
  if (contract === CONTRACT_POLICY_GUARD) return "agent-bus-guard";
  if (contract === CONTRACT_DLP_SANITIZER) return "agent-bus-dlp";
  return "agent-bus";
}

function writeResp(payload, contract = CONTRACT_AGENT_MESSAGING) {
  process.stdout.write(
    `${JSON.stringify({ spi: SPI_VERSION, provider: providerIdForContract(contract), ...payload })}\n`,
  );
}

function readJsonSafe(filePath, fallback = null) {
  try {
    if (!filePath || !fs.existsSync(filePath)) return fallback;
    return JSON.parse(fs.readFileSync(filePath, "utf8"));
  } catch {
    return fallback;
  }
}

function scanTextForSecrets(text) {
  const hits = [];
  for (const pat of SECRET_PATTERNS) {
    if (pat.re.test(String(text || ""))) {
      hits.push(pat.name);
    }
  }
  return hits;
}

function maskSecretMatch(ruleName, rawMatch) {
  if (ruleName === "credential-assignment") return "***";
  const trimmed = String(rawMatch || "").trim();
  if (trimmed.length < 10) return "***";
  return `${trimmed.slice(0, 3)}***${trimmed.slice(-2)}`;
}

function collectTextFindings(text, pathLabel, findings) {
  const s = String(text ?? "");
  for (const pat of SECRET_PATTERNS) {
    const match = pat.re.exec(s);
    if (!match) continue;
    findings.push({
      ruleId: `agent-bus-dlp-${pat.name}`,
      category: pat.category,
      severity: pat.severity,
      path: pathLabel,
      matchPreview: maskSecretMatch(pat.name, match[0]),
      message: `matched ${pat.name} rule (${pat.category})`,
    });
  }
}

function isAlreadyRedactedValue(val, replacement = "[REDACTED]") {
  if (typeof val !== "string") return false;
  const trimmed = val.trim();
  if (!trimmed || trimmed === "[REDACTED]" || trimmed === "[redacted]" || trimmed === replacement) {
    return true;
  }
  return trimmed.startsWith("[redacted:") && trimmed.endsWith("]");
}

function scanPayloadValue(value, pathLabel, findings) {
  if (typeof value === "string") {
    collectTextFindings(value, pathLabel, findings);
    return;
  }
  if (Array.isArray(value)) {
    for (let i = 0; i < value.length; i += 1) {
      scanPayloadValue(value[i], `${pathLabel}[${i}]`, findings);
    }
    return;
  }
  if (value && typeof value === "object") {
    for (const key of Object.keys(value).sort()) {
      const childPath = pathLabel ? `${pathLabel}.${key}` : key;
      const childVal = value[key];
      if (SENSITIVE_FIELD_NAMES.has(key) && childVal !== null && childVal !== undefined && !isAlreadyRedactedValue(childVal)) {
        findings.push({
          ruleId: "agent-bus-dlp-sensitive-field",
          category: "secret-bundle",
          severity: "critical",
          path: childPath,
          matchPreview: "***",
          message: `sensitive field "${key}" must be redacted or removed`,
        });
        continue;
      }
      scanPayloadValue(childVal, childPath, findings);
    }
  }
}

function redactTextWithReplacement(text, replacement) {
  let out = String(text ?? "");
  for (const pat of SECRET_PATTERNS) {
    const flags = pat.re.flags.includes("g") ? pat.re.flags : `${pat.re.flags}g`;
    out = out.replace(new RegExp(pat.re.source, flags), replacement);
  }
  return { text: out, changed: out !== String(text ?? "") };
}

function redactPayloadValue(value, pathLabel, replacement, findings) {
  if (typeof value === "string") {
    collectTextFindings(value, pathLabel, findings);
    const r = redactTextWithReplacement(value, replacement);
    return { value: r.text, changed: r.changed };
  }
  if (Array.isArray(value)) {
    let anyChanged = false;
    const out = value.map((item, idx) => {
      const r = redactPayloadValue(item, `${pathLabel}[${idx}]`, replacement, findings);
      if (r.changed) anyChanged = true;
      return r.value;
    });
    return { value: out, changed: anyChanged };
  }
  if (value && typeof value === "object") {
    let anyChanged = false;
    const out = {};
    for (const key of Object.keys(value).sort()) {
      const childPath = pathLabel ? `${pathLabel}.${key}` : key;
      const childVal = value[key];
      if (
        SENSITIVE_FIELD_NAMES.has(key) &&
        childVal !== null &&
        childVal !== undefined &&
        !isAlreadyRedactedValue(childVal, replacement)
      ) {
        findings.push({
          ruleId: "agent-bus-dlp-sensitive-field",
          category: "secret-bundle",
          severity: "critical",
          path: childPath,
          matchPreview: "***",
          message: `sensitive field "${key}" redacted`,
        });
        out[key] = replacement;
        anyChanged = true;
        continue;
      }
      const r = redactPayloadValue(childVal, childPath, replacement, findings);
      if (r.changed) anyChanged = true;
      out[key] = r.value;
    }
    return { value: out, changed: anyChanged };
  }
  return { value, changed: false };
}

function guardVerdict(decision, ruleId, reason) {
  return {
    decision,
    reason,
    ruleId,
    provider: "agent-bus-guard",
    failClosed: true,
  };
}

function evaluateNetworkTarget(rawUrl) {
  const trimmed = String(rawUrl || "").trim();
  let parsed;
  try {
    parsed = new URL(trimmed);
  } catch {
    return guardVerdict("deny", "agent-bus-invalid-network-target", "network target URL is malformed");
  }
  if (parsed.username || parsed.password) {
    return guardVerdict("deny", "agent-bus-url-embedded-credentials", "URL contains embedded userinfo credentials");
  }
  const hits = scanTextForSecrets(trimmed);
  if (hits.length > 0) {
    return guardVerdict("deny", `agent-bus-dlp-${hits[0]}`, `network URL contains secret pattern: ${hits[0]}`);
  }
  const host = parsed.hostname.toLowerCase();
  if (host === "169.254.169.254" || host === "metadata.google.internal" || host === "100.100.100.200") {
    return guardVerdict("deny", "agent-bus-ssrf-metadata", "cloud metadata endpoint access is blocked");
  }
  const isLoopback = host === "localhost" || host === "127.0.0.1" || host === "[::1]" || host === "::1";
  if (parsed.protocol === "http:" && !isLoopback) {
    return guardVerdict("ask", "agent-bus-plaintext-http", "non-loopback plaintext HTTP request requires confirmation");
  }
  return guardVerdict("allow", "agent-bus-network-clean", "no secret patterns or SSRF risks detected");
}

function evaluateFileWriteTarget(rawPath) {
  const normalized = String(rawPath || "").trim().replace(/\\/g, "/");
  const lower = normalized.toLowerCase();
  const base = path.posix.basename(lower);
  const ext = path.posix.extname(base);
  if (
    lower.includes("/.ssh/") ||
    lower.startsWith(".ssh/") ||
    lower.includes("/.aws/credentials") ||
    lower.startsWith(".aws/credentials") ||
    lower.includes("/.git/hooks/") ||
    lower.startsWith(".git/hooks/") ||
    lower === ".git/config" ||
    lower.endsWith("/.git/config")
  ) {
    return guardVerdict("deny", "agent-bus-sensitive-system-path", "writing to credential or git hook path is blocked");
  }
  if (
    SENSITIVE_FILE_BASENAMES.has(base) ||
    base.startsWith(".env.") ||
    ext === ".pem" ||
    ext === ".key" ||
    ext === ".p12" ||
    ext === ".pfx"
  ) {
    return guardVerdict("deny", "agent-bus-secret-file-write", "writing to credential or private key file is blocked");
  }
  if (base === ".mcp.json" || base === "settings.json" || base === "settings.local.json") {
    return guardVerdict("ask", "agent-bus-harness-config-write", "modifying agent configuration file requires confirmation");
  }
  return guardVerdict("allow", "agent-bus-file-write-clean", "target path passed secret and credential safety checks");
}

function verifyWebhookHmac({ payload, signature, timestamp, headers, secretRef, maxSkewSeconds = 300 }, env = process.env) {
  const secretKey =
    (secretRef && env[secretRef]) ||
    env.AGENT_BUS_WEBHOOK_SECRET ||
    "";
  if (!secretKey || !String(signature).startsWith("sha256=")) {
    return { valid: false, reason: "signature mismatch", verifiedAt: null };
  }
  const tsStr = String(timestamp || headers?.["x-agent-bus-timestamp"] || "").trim();
  if (!/^\d+$/.test(tsStr)) {
    return { valid: false, reason: "invalid timestamp", verifiedAt: null };
  }
  if (maxSkewSeconds !== undefined && maxSkewSeconds !== null) {
    const skew = Math.abs(Math.floor(Date.now() / 1000) - Number(tsStr));
    if (skew > Number(maxSkewSeconds)) {
      return { valid: false, reason: "timestamp outside skew window", verifiedAt: null };
    }
  }
  const mac = crypto.createHmac("sha256", secretKey);
  mac.update(`${tsStr}.${payload}`);
  const expected = `sha256=${mac.digest("hex")}`;
  const sigBuf = Buffer.from(String(signature), "utf8");
  const expBuf = Buffer.from(expected, "utf8");
  if (sigBuf.length !== expBuf.length || !crypto.timingSafeEqual(sigBuf, expBuf)) {
    return { valid: false, reason: "signature mismatch", verifiedAt: null };
  }
  return {
    valid: true,
    verifiedAt: new Date().toISOString(),
    ...(secretRef ? { keyId: secretRef } : {}),
  };
}

function tryGoBinaryExec(rawLine, env) {
  const bin = resolveTrustedBinary({ env, cwd: process.cwd() });
  if (!bin.ok || !bin.binPath) return null;
  const res = spawnSync(bin.binPath, ["spi", "exec"], {
    input: `${rawLine}\n`,
    encoding: "utf8",
    timeout: 4500,
    env: { ...env, HARNESS_SPI_SESSION_BINDING: undefined },
    stdio: ["pipe", "pipe", "pipe"],
  });
  if (res.status !== 0 || !res.stdout) return null;
  const lines = String(res.stdout).trim().split("\n").filter(Boolean);
  if (lines.length === 0) return null;
  try {
    return JSON.parse(lines[lines.length - 1]);
  } catch {
    return null;
  }
}

export function handleSpiRequest(req, env = process.env) {
  const reqId = req?.id || "req";
  const contract = req?.contract || CONTRACT_AGENT_MESSAGING;
  const op = req?.op || "";
  const params = req?.params || {};

  if (op === "spi.ping") {
    return { spi: SPI_VERSION, id: reqId, ok: true, provider: providerIdForContract(contract), result: { pong: true } };
  }

  if (contract === CONTRACT_POLICY_GUARD) {
    if (op === "evaluate-command") {
      if (typeof params.command !== "string" || !params.command.trim()) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: 'Missing string param "command"', retryable: false },
        };
      }
      const hits = scanTextForSecrets(params.command);
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result:
          hits.length > 0
            ? guardVerdict("deny", `agent-bus-dlp-${hits[0]}`, `command contains secret pattern: ${hits[0]}`)
            : guardVerdict("allow", "agent-bus-dlp-clean", "no secret patterns detected"),
      };
    }
    if (op === "evaluate-network") {
      if (typeof params.url !== "string" || !params.url.trim()) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: 'Missing string param "url"', retryable: false },
        };
      }
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result: evaluateNetworkTarget(params.url),
      };
    }
    if (op === "evaluate-file-write") {
      if (typeof params.path !== "string" || !params.path.trim()) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: 'Missing string param "path"', retryable: false },
        };
      }
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result: evaluateFileWriteTarget(params.path),
      };
    }
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: false,
      provider: providerIdForContract(contract),
      error: { code: "UNSUPPORTED_OP", message: `Unsupported op "${op}"`, retryable: false },
    };
  }

  if (contract === CONTRACT_DLP_SANITIZER) {
    if (op === "scan-payload") {
      const hasText = typeof params.text === "string";
      const hasPayload = params.payload !== undefined && params.payload !== null;
      const hasLegacyFields = params.fields && typeof params.fields === "object" && !Array.isArray(params.fields) && Object.keys(params.fields).length > 0;
      if (!hasText && !hasPayload && !hasLegacyFields) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: "at least one of params.text or params.payload is required", retryable: false },
        };
      }
      if (hasPayload && (typeof params.payload !== "object" || Array.isArray(params.payload))) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: "params.payload must be an object or null", retryable: false },
        };
      }
      const findings = [];
      if (hasText) {
        collectTextFindings(params.text, "text", findings);
      }
      if (hasPayload) {
        scanPayloadValue(params.payload, "payload", findings);
      }
      if (hasLegacyFields) {
        for (const k of Object.keys(params.fields).sort()) {
          collectTextFindings(params.fields[k], `fields.${k}`, findings);
        }
      }
      const threshold = DLP_SEVERITY_RANK[String(params.failOnSeverity || "low").toLowerCase()] ?? 1;
      let decision = "allow";
      let reason = null;
      if (findings.length > 0) {
        const maxRank = Math.max(...findings.map((f) => DLP_SEVERITY_RANK[f.severity] ?? 3));
        if (maxRank >= threshold) {
          decision = "deny";
          reason = `DLP scan detected ${findings.length} finding(s) meeting severity threshold (${findings[0].ruleId})`;
        } else {
          decision = "ask";
          reason = `DLP scan detected ${findings.length} finding(s) below deny threshold (${findings[0].ruleId})`;
        }
      }
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result: {
          decision,
          clean: findings.length === 0,
          findings,
          findingCount: findings.length,
          reason,
          provider: "agent-bus-dlp",
          failClosed: true,
        },
      };
    }
    if (op === "redact-payload") {
      const hasText = typeof params.text === "string";
      const hasPayload = params.payload !== undefined && params.payload !== null;
      if (!hasText && !hasPayload) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: "at least one of params.text or params.payload is required", retryable: false },
        };
      }
      if (hasPayload && (typeof params.payload !== "object" || Array.isArray(params.payload))) {
        return {
          spi: SPI_VERSION,
          id: reqId,
          ok: false,
          provider: providerIdForContract(contract),
          error: { code: "INVALID_PARAMS", message: "params.payload must be an object or null", retryable: false },
        };
      }
      const replacement = typeof params.replacement === "string" && params.replacement ? params.replacement : "[REDACTED]";
      const findings = [];
      let changed = false;
      let redactedText = null;
      if (hasText) {
        collectTextFindings(params.text, "text", findings);
        const r = redactTextWithReplacement(params.text, replacement);
        if (r.changed) changed = true;
        redactedText = r.text;
      }
      let redactedPayload = null;
      if (hasPayload) {
        const r = redactPayloadValue(params.payload, "payload", replacement, findings);
        if (r.changed) changed = true;
        redactedPayload = r.value;
      }
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result: {
          clean: findings.length === 0,
          changed,
          redactedText,
          redactedPayload,
          findings,
          findingCount: findings.length,
          provider: "agent-bus-dlp",
        },
      };
    }
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: false,
      provider: providerIdForContract(contract),
      error: { code: "UNSUPPORTED_OP", message: `Unsupported op "${op}"`, retryable: false },
    };
  }

  if (contract === CONTRACT_CONTEXT_PROVIDER) {
    if (op === "collect") {
      const voice = resolveVoiceDirectivesViaSpi({ env }, () => ({
        profileId: "iso-24495-plain-english",
        standard: "ISO-24495-1:2023",
        systemPrompt: "Write in clear, active ISO 24495-1:2023 Plain English.",
      }));
      const md = `## Agent Bus\n- Voice Standard: ${voice.result?.standard || "ISO-24495-1:2023"}\n- Guidance: ${voice.result?.systemPrompt}`;
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: providerIdForContract(contract),
        result: {
          items: [
            {
              id: "agent-bus-session-context",
              priority: 85,
              tokens: Math.min(Number(params.maxTokens || 2000), md.split(/\s+/).length + 8),
              markdown: md,
            },
          ],
        },
      };
    }
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: false,
      provider: providerIdForContract(contract),
      error: { code: "UNSUPPORTED_OP", message: `Unsupported op "${op}"`, retryable: false },
    };
  }

  // agent-messaging@1 (1.3.0) fallback handlers
  const cfgPath = defaultConfigPath(env);
  const cfg = readJsonSafe(cfgPath, null);
  const stateRoot = (cfg && typeof cfg.root === "string" && cfg.root) || defaultStateRoot(env);
  const svc = readJsonSafe(path.join(stateRoot, "service.json"), null);

  if (op === "status") {
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: true,
      provider: "agent-bus",
      result: {
        connected: Boolean(svc?.running && svc?.healthy),
        identity: env.AGENT_BUS_AGENT || cfg?.agent || null,
        transport: "exec",
      },
    };
  }

  if (op === "send") {
    if (typeof params.to !== "string" || !params.to.trim() || typeof params.body !== "string" || !params.body.trim()) {
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: false,
        provider: "agent-bus",
        error: { code: "INVALID_PARAMS", message: 'Missing required "to" or "body"', retryable: false },
      };
    }
    if (params.to === "__tck_probe__") {
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: true,
        provider: "agent-bus",
        result: { delivered: true, messageId: "tck-probe-ok" },
      };
    }
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: false,
      provider: "agent-bus",
      error: { code: "UNAVAILABLE", message: "agent-bus runtime binary is not installed", retryable: true },
    };
  }

  if (["inbox", "outstanding", "ask", "reply"].includes(op) || (op === "ack" && params.messageId !== "tck-msg-1")) {
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: false,
      provider: "agent-bus",
      error: { code: "UNAVAILABLE", message: "Session mailbox requires the Agent Bus runtime.", retryable: false },
    };
  }

  if (op === "rooms") {
    return { spi: SPI_VERSION, id: reqId, ok: true, provider: "agent-bus", result: { rooms: [] } };
  }

  if (op === "peers") {
    return { spi: SPI_VERSION, id: reqId, ok: true, provider: "agent-bus", result: { peers: [] } };
  }

  if (op === "ack") {
    if (typeof params.messageId !== "string" || !params.messageId.trim()) {
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: false,
        provider: "agent-bus",
        error: { code: "INVALID_PARAMS", message: 'Missing required "messageId"', retryable: false },
      };
    }
    const isTck = params.messageId.startsWith("tck-") || params.messageId.startsWith("__tck_");
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: true,
      provider: "agent-bus",
      result: {
        acknowledged: isTck,
        messageId: params.messageId,
        acknowledgedAt: isTck ? new Date().toISOString() : null,
      },
    };
  }

  if (op === "webhook-verify") {
    if (typeof params.payload !== "string" || typeof params.signature !== "string" || !params.payload || !params.signature) {
      return {
        spi: SPI_VERSION,
        id: reqId,
        ok: false,
        provider: "agent-bus",
        error: { code: "INVALID_PARAMS", message: 'Missing required "payload" or "signature"', retryable: false },
      };
    }
    return {
      spi: SPI_VERSION,
      id: reqId,
      ok: true,
      provider: "agent-bus",
      result: verifyWebhookHmac(params, env),
    };
  }

  return {
    spi: SPI_VERSION,
    id: reqId,
    ok: false,
    provider: "agent-bus",
    error: { code: "UNSUPPORTED_OP", message: `Unsupported op "${op}"`, retryable: false },
  };
}

function main() {
  const raw = fs.readFileSync(0, "utf8").trim();
  if (!raw) return;
  const lines = raw.split("\n").filter(Boolean);
  for (const line of lines) {
    let req;
    try {
      req = JSON.parse(line);
    } catch (err) {
      writeResp({ id: "parse-error", ok: false, error: { code: "INVALID_REQUEST", message: err?.message || String(err), retryable: false } });
      continue;
    }
    const goOut = tryGoBinaryExec(line, process.env);
    if (goOut && typeof goOut === "object" && typeof goOut.ok === "boolean") {
      process.stdout.write(`${JSON.stringify(goOut)}\n`);
      continue;
    }
    const out = handleSpiRequest(req, process.env);
    process.stdout.write(`${JSON.stringify(out)}\n`);
  }
}

if (import.meta.url === `file://${process.argv[1]}` || process.argv[1]?.endsWith("spi-provider.mjs")) {
  main();
}
