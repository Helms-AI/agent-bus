#!/usr/bin/env node
import { execFile } from "node:child_process";
import { statSync } from "node:fs";
import { promisify } from "node:util";
import { mentionSummary, summarizeInbox } from "./inbox-summary.mjs";
import { ensureReady } from "../scripts/bootstrap.mjs";
import { resolveVoiceDirectivesViaSpi } from "../scripts/spi-port.mjs";

const execFileAsync = promisify(execFile);
const PROBE_TIMEOUT_MS = 2000;
const antigravityMode = process.argv.includes("--antigravity");
const lines = [];

function record(line) {
  lines.push(line);
  if (!antigravityMode) {
    process.stdout.write(`${line}\n`);
  }
}

function finish() {
  if (antigravityMode) {
    const message = lines.join("\n").trim();
    const payload = message
      ? { injectSteps: [{ systemMessage: { systemMessage: message } }] }
      : {};
    process.stdout.write(`${JSON.stringify(payload)}\n`);
  }
}

async function readHookWorkspaceCwd(timeoutMs = 150) {
  if (process.stdin.isTTY) return process.cwd();
  const raw = await new Promise((resolveStr) => {
    let buf = "";
    let settled = false;
    const done = (val) => {
      if (settled) return;
      settled = true;
      clearTimeout(timer);
      process.stdin.pause();
      process.stdin.removeAllListeners("data");
      process.stdin.removeAllListeners("end");
      process.stdin.removeAllListeners("error");
      resolveStr(val);
    };
    const timer = setTimeout(() => done(buf), timeoutMs);
    timer.unref?.();
    process.stdin.setEncoding("utf8");
    process.stdin.on("data", (chunk) => {
      buf += chunk;
      if (buf.length > 262144) done(buf);
    });
    process.stdin.on("end", () => done(buf));
    process.stdin.on("error", () => done(buf));
    process.stdin.resume();
  });
  try {
    const parsed = JSON.parse(raw.trim());
    const candidates = [];
    if (typeof parsed?.cwd === "string" && parsed.cwd.trim()) {
      candidates.push(parsed.cwd.trim());
    }
    if (Array.isArray(parsed?.workspacePaths)) {
      for (const p of parsed.workspacePaths) {
        if (typeof p === "string" && p.trim()) candidates.push(p.trim());
      }
    }
    for (const dir of candidates) {
      try {
        if (statSync(dir).isDirectory()) return dir;
      } catch {
        // ignore missing directory
      }
    }
  } catch {
    // empty or non-JSON stdin
  }
  return process.cwd();
}

async function runReadOnlyProbe(binPath, args, cwd) {
  try {
    const { stdout } = await execFileAsync(binPath, args, {
      cwd,
      encoding: "utf8",
      env: process.env,
      timeout: PROBE_TIMEOUT_MS,
      killSignal: "SIGKILL",
      maxBuffer: 2 * 1024 * 1024,
    });
    return JSON.parse(stdout);
  } catch {
    return null;
  }
}

async function probeCachedUpdateNotice(binPath, cwd) {
  const desc = await runReadOnlyProbe(binPath, ["update", "status", "--json"], cwd);
  if (!desc || typeof desc !== "object") return null;
  if (desc.update_available !== true) return null;
  const latest = String(desc.latest_version || "").trim().replace(/^v/, "");
  if (!latest) return null;
  return `[agent-bus] Update available: v${latest} (run update_apply or agent-bus update apply).`;
}

const workspaceCwd = await readHookWorkspaceCwd();

let res;
try {
  res = await ensureReady({
    cwd: workspaceCwd,
    log: (line) => {
      if (line.includes("agent-bus is ready and connected")) return;
      record(line);
    },
  });
} catch (err) {
  const msg = err?.message || String(err);
  record(
    `[agent-bus] First-run setup could not complete automatically (${msg}). Run /bus-setup or call the setup_install MCP tool to retry.`,
  );
  finish();
  process.exit(0);
}

if (!res.ok) {
  const stateLabel = res.state || "unconfigured";
  record(
    `[agent-bus] Setup paused (state=${stateLabel}: ${res.reason}). Run /bus-setup or call the setup_install MCP tool when ready.`,
  );
  finish();
  process.exit(0);
}

if (res.performedSetup && !res.onPath && res.installDir) {
  record(
    `[agent-bus] Tip: add ${res.installDir} to your PATH to invoke the agent-bus CLI directly (MCP works automatically).`,
  );
}

const detail = process.env.AGENT_BUS_CONTEXT_DETAIL;
let inboxRows = null;
let updateNotice = null;
if (res.binPath) {
  [inboxRows, updateNotice] = await Promise.all([
    detail === "off" ? null : runReadOnlyProbe(res.binPath, ["inbox", "--metadata-only", "--peek", "--json"], workspaceCwd),
    probeCachedUpdateNotice(res.binPath, workspaceCwd),
  ]);
}

const DEFAULT_VOICE_NORMS =
  "Write every message in ISO 24495-1:2023 Plain English (enforced: main point first, sentences <=25 words, paragraphs <=75 words or '-' bullets, everyday active-voice words, no jargon or raw JSON dumps).";

const voiceDirectives = resolveVoiceDirectivesViaSpi(
  { env: process.env, workspaceRoot: workspaceCwd, audience: "agents", channel: "cli", task: "inter-agent bus messaging" },
  () => ({ profileId: "iso-24495-plain-english", standard: "ISO-24495-1:2023", systemPrompt: DEFAULT_VOICE_NORMS }),
);
const voiceNormText = voiceDirectives.result?.systemPrompt || DEFAULT_VOICE_NORMS;

const { actionable, mentions } = summarizeInbox(inboxRows);
const unread = [];
if (actionable > 0) unread.push(`${actionable} actionable`);
if (mentions > 0) unread.push(mentionSummary(mentions));
const unreadSuffix = unread.length ? ` | unread: ${unread.join(", ")}` : "";
const ready = detail === "counts" || detail === "off" ? "agent-bus is ready and connected" : res.readyMessage;
const finalLine = `[agent-bus] ${ready}${unreadSuffix} — MCP tools and resources (agent-bus://protocol/active, agent-bus://inbox/unread) active.`;
record(finalLine);
record(
  `[agent-bus] Norms: ${voiceNormText} Use reply (preserving thread & reply_to) when answering or continuing a message; use react (eyes, thumbsup, white_check_mark, rocket) for lightweight signals.`,
);
if (updateNotice) {
  record(updateNotice);
}
const fallbackReason = res.detected?.onboarding?.fallbackReason || res.fallbackReason || null;
if (fallbackReason) {
  record(
    `[agent-bus] Note: previous setup fell back to local mode (${fallbackReason}). Run /bus-setup or agent-bus doctor to repair.`,
  );
}
const unconfigured = res.detected?.unconfiguredHarnesses;
if (Array.isArray(unconfigured) && unconfigured.length > 0) {
  record(
    `[agent-bus] Tip: agent-bus is not yet wired into: ${unconfigured.join(", ")} (see /bus-setup for one-line MCP config).`,
  );
}
finish();
