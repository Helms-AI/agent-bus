#!/usr/bin/env node
import { execFile } from "node:child_process";
import { statSync } from "node:fs";
import { promisify } from "node:util";
import { mentionSummary, summarizeInbox } from "./inbox-summary.mjs";
import { detectState } from "../scripts/detect-state.mjs";

const execFileAsync = promisify(execFile);
const PROBE_TIMEOUT_MS = 8000;
const antigravityMode = process.argv.includes("--antigravity");

function finish(message = "") {
  if (antigravityMode) {
    const payload = message
      ? { injectSteps: [{ systemMessage: { systemMessage: message } }] }
      : {};
    process.stdout.write(`${JSON.stringify(payload)}\n`);
  } else if (message) {
    process.stdout.write(`${message}\n`);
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

async function main() {
  if (process.env.AGENT_BUS_CONTEXT_DETAIL === "off") {
    finish();
    return;
  }
  const workspaceCwd = await readHookWorkspaceCwd();
  const detected = detectState({ cwd: workspaceCwd });
  if (!detected.binary?.ok || !detected.binary.binPath) {
    finish();
    return;
  }

  const binPath = detected.binary.binPath;
  const [inboxRows, recordRows] = await Promise.all([
    runReadOnlyProbe(binPath, ["inbox", "--metadata-only", "--peek", "--json"], workspaceCwd),
    runReadOnlyProbe(binPath, ["records", "list", "--json"], workspaceCwd),
  ]);

  const { questions: openQuestions, mentions } = summarizeInbox(inboxRows);

  let claimedRecords = 0;
  const nowMs = Date.now();
  if (Array.isArray(recordRows)) {
    for (const row of recordRows) {
      if (!row || typeof row !== "object") continue;
      const st = String(row.state || row.status || "").toLowerCase();
      if (st === "claimed") {
        if (typeof row.lease_until === "string" && row.lease_until.trim()) {
          const untilMs = Date.parse(row.lease_until);
          if (Number.isFinite(untilMs) && untilMs <= nowMs) continue;
        }
        claimedRecords += 1;
      }
    }
  }

  const parts = [];
  if (openQuestions > 0) {
    parts.push(`${openQuestions} open question(s) (needs=answer)`);
  }
  if (mentions > 0) {
    parts.push(mentionSummary(mentions));
  }
  if (claimedRecords > 0) {
    parts.push(`${claimedRecords} claimed record lease(s)`);
  }

  if (parts.length > 0) {
    finish(
      `[agent-bus] Pre-compact reminder: ${parts.join(" and ")} active — preserve message IDs/leases or resolve via inbox/reply and records before compacting.`,
    );
  } else {
    finish();
  }
}

try {
  await main();
} catch {
  finish();
}
process.exit(0);
