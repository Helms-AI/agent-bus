import assert from "node:assert/strict";
import { execFile, execFileSync, spawn, spawnSync } from "node:child_process";
import { promisify } from "node:util";
import { createHash, generateKeyPairSync, sign as cryptoSign } from "node:crypto";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, statSync, utimesSync, writeFileSync } from "node:fs";
import http from "node:http";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { after, test } from "node:test";
import { gzipSync } from "node:zlib";

import {
  EXPECTED_WIRE_VERSION,
  MIN_BINARY_VERSION,
  isWorkspaceOrUnsafePath,
  resolveTrustedBinary,
} from "../plugins/agent-bus/scripts/locate-binary.mjs";
import { detectHarnesses, detectState, isPidAlive, mapPlatformArch } from "../plugins/agent-bus/scripts/detect-state.mjs";
import { buildSetupArgs, ensureReady, installSignedBinary } from "../plugins/agent-bus/scripts/bootstrap.mjs";

const execFileAsync = promisify(execFile);
const tempDirs = [];
after(() => {
  for (const d of tempDirs) {
    rmSync(d, { recursive: true, force: true });
  }
});

function mkTemp(prefix) {
  const d = mkdtempSync(join(tmpdir(), prefix));
  tempDirs.push(d);
  return d;
}

function writeFakeBin(dir, name, jsonObj) {
  const p = join(dir, name);
  writeFileSync(p, `#!/bin/sh\nif [ "$1" = "--version" ]; then\n  echo '${JSON.stringify(jsonObj)}'\n  exit 0\nfi\nexit 0\n`, "utf8");
  chmodSync(p, 0o755);
  return p;
}

function mcpCall(child, req) {
  return new Promise((resolvePromise, reject) => {
    const timer = setTimeout(() => reject(new Error(`timeout waiting for response id=${req.id}`)), 8000);
    let buf = "";
    const onData = (chunk) => {
      buf += chunk.toString("utf8");
      const lines = buf.split("\n");
      buf = lines.pop() ?? "";
      for (const line of lines) {
        if (!line.trim()) continue;
        const msg = JSON.parse(line);
        if (msg.id === req.id) {
          clearTimeout(timer);
          child.stdout.off("data", onData);
          resolvePromise(msg);
          return;
        }
      }
    };
    child.stdout.on("data", onData);
    child.stdin.write(`${JSON.stringify(req)}\n`);
  });
}

test("plugins/agent-bus contains only text files, zero binaries, and aligned v2.16.0 manifests", () => {
  const pluginDir = resolve("plugins/agent-bus");
  const badExts = new Set([".exe", ".dll", ".so", ".dylib", ".bin", ".node", ".wasm", ".png", ".zip", ".gz"]);
  function walk(dir) {
    for (const ent of readdirSync(dir, { withFileTypes: true })) {
      const full = join(dir, ent.name);
      if (ent.isDirectory()) {
        walk(full);
      } else {
        assert.ok(!badExts.has(ent.name.slice(ent.name.lastIndexOf(".")).toLowerCase()), `unexpected binary asset ${full}`);
        assert.ok(statSync(full).size < 64 * 1024, `suspiciously large file in thin plugin: ${full}`);
      }
    }
  }
  walk(pluginDir);

  assert.equal(MIN_BINARY_VERSION, "2.16.0");
  assert.equal(EXPECTED_WIRE_VERSION, "1.4.0");
  for (const rel of [
    "plugin.json",
    ".claude-plugin/plugin.json",
    ".codex-plugin/plugin.json",
    ".antigravity-plugin/plugin.json",
  ]) {
    const manifest = JSON.parse(readFileSync(join(pluginDir, rel), "utf8"));
    assert.equal(manifest.version, "2.16.0", `${rel} must be version 2.16.0`);
  }
  for (const rel of [
    "hooks/pre-compact.mjs",
    "commands/bus-peers.md",
    "commands/bus-protocol.md",
    "commands/bus-extensions.md",
    "commands/bus-doctor.md",
  ]) {
    assert.equal(existsSync(join(pluginDir, rel)), true, `missing expected plugin file ${rel}`);
  }
  const claudeHooks = JSON.parse(readFileSync(join(pluginDir, "hooks/claude.json"), "utf8"));
  assert.ok(Array.isArray(claudeHooks?.hooks?.PreCompact), "hooks/claude.json must wire PreCompact");
  const mcpManifest = JSON.parse(readFileSync(join(pluginDir, ".mcp.json"), "utf8"));
  const envVars = mcpManifest?.mcpServers?.["agent-bus"]?.env_vars || [];
  for (const key of [
    "AGENT_BUS_ACTOR_KIND",
    "AGENT_BUS_OPERATOR_HANDLE",
    "AGENT_BUS_OPERATOR_NAME",
    "AGENT_BUS_OPERATOR_EMAIL",
    "AGENT_BUS_PRESENCE",
    "AGENT_BUS_VIEWING_ROOM",
    "AGENT_BUS_NO_REGISTER",
    "AGENT_BUS_PLAIN_LANGUAGE",
  ]) {
    assert.ok(envVars.includes(key), `.mcp.json env_vars must pass through ${key}`);
  }
});

test("locate-binary rejects workspace binaries, wire mismatches, and old semver, and accepts trusted install dir", () => {
  const sandbox = mkTemp("ab-plugin-loc-");
  const ws = join(sandbox, "workspace");
  const gitRepo = join(sandbox, "git-project");
  const badTrustedOld = join(sandbox, "home-old", ".local", "bin");
  const badTrustedV20 = join(sandbox, "home-v20", ".local", "bin");
  const badTrustedV21 = join(sandbox, "home-v21", ".local", "bin");
  const badTrustedWire = join(sandbox, "home-wire", ".local", "bin");
  const fakeHome = join(sandbox, "fake-home");
  const goodDir = join(fakeHome, ".local", "bin");
  mkdirSync(ws, { recursive: true });
  mkdirSync(join(gitRepo, ".git"), { recursive: true });
  mkdirSync(badTrustedOld, { recursive: true });
  mkdirSync(badTrustedV20, { recursive: true });
  mkdirSync(badTrustedV21, { recursive: true });
  mkdirSync(badTrustedWire, { recursive: true });
  mkdirSync(goodDir, { recursive: true });

  const wsBin = writeFakeBin(ws, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  const gitBin = writeFakeBin(gitRepo, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  assert.equal(isWorkspaceOrUnsafePath(wsBin, ws), true);
  assert.equal(isWorkspaceOrUnsafePath(gitBin, ws), true);

  // Even explicit AGENT_BUS_BIN pointing inside workspace or .git must be rejected!
  const rejWs = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: wsBin, HOME: join(sandbox, "empty-home"), PATH: ws },
  });
  assert.equal(rejWs.ok, false);

  const rejGit = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: gitBin, HOME: join(sandbox, "empty-home"), PATH: gitRepo },
  });
  assert.equal(rejGit.ok, false);

  // Old semver (< 2.16.0, including 2.1.0) rejected even in ~/.local/bin
  const oldBin = writeFakeBin(badTrustedOld, "agent-bus", { version: "1.4.0", wire_version: "1.4.0" });
  const rejOld = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: oldBin, HOME: join(sandbox, "empty-home"), PATH: "" },
  });
  assert.equal(rejOld.ok, false);

  const v20Bin = writeFakeBin(badTrustedV20, "agent-bus", { version: "2.0.0", wire_version: "1.4.0" });
  const rejV20 = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: v20Bin, HOME: join(sandbox, "empty-home"), PATH: "" },
  });
  assert.equal(rejV20.ok, false);

  const v21Bin = writeFakeBin(badTrustedV21, "agent-bus", { version: "2.1.0", wire_version: "1.4.0" });
  const rejV21 = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: v21Bin, HOME: join(sandbox, "empty-home"), PATH: "" },
  });
  assert.equal(rejV21.ok, false);

  // Wire mismatch rejected
  const wireBin = writeFakeBin(badTrustedWire, "agent-bus", { version: "2.16.0", wire_version: "9.9.9" });
  const rejWire = resolveTrustedBinary({
    cwd: ws,
    env: { AGENT_BUS_BIN: wireBin, HOME: join(sandbox, "empty-home"), PATH: "" },
  });
  assert.equal(rejWire.ok, false);

  // Valid external dir passes cleanly (including when user launches from $HOME, while direct $HOME/agent-bus is still rejected)
  writeFakeBin(goodDir, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  const homeRootBin = writeFakeBin(fakeHome, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  assert.equal(isWorkspaceOrUnsafePath(homeRootBin, fakeHome, { HOME: fakeHome }), true);
  assert.equal(isWorkspaceOrUnsafePath(join(goodDir, "agent-bus"), fakeHome, { HOME: fakeHome }), false);
  const okFromHome = resolveTrustedBinary({
    cwd: fakeHome,
    env: { HOME: fakeHome, PATH: "" },
  });
  assert.equal(okFromHome.ok, true);
  const ok = resolveTrustedBinary({
    cwd: ws,
    env: { HOME: fakeHome, PATH: "" },
  });
  assert.equal(ok.ok, true);
  assert.equal(ok.version, "2.16.0");
  assert.equal(ok.wireVersion, "1.4.0");
});

test("mcp-launch.mjs locates real Go binary outside workspace and serves live MCP protocol + resources", async () => {
  const sandbox = mkTemp("ab-mcp-launch-");
  const fakeHome = join(sandbox, "trusted-home");
  const trustedBinDir = join(fakeHome, ".local", "bin");
  const work = join(sandbox, "repo");
  const stateRoot = join(sandbox, "state");
  mkdirSync(trustedBinDir, { recursive: true });
  mkdirSync(join(fakeHome, ".config", "agent-bus"), { recursive: true });
  mkdirSync(work, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  const builtBin = join(trustedBinDir, process.platform === "win32" ? "agent-bus.exe" : "agent-bus");
  execFileSync("go", ["build", "-o", builtBin, "./cmd/agent-bus"], { cwd: resolve("."), stdio: "pipe" });

  writeFileSync(
    join(fakeHome, ".config", "agent-bus", "config.json"),
    JSON.stringify({ agent: "agent-alpha", root: stateRoot, routes: ["local"] }, null, 2),
    "utf8",
  );

  const child = spawn(process.execPath, [resolve("plugins/agent-bus/scripts/mcp-launch.mjs")], {
    cwd: work,
    env: {
      ...process.env,
      HOME: fakeHome,
      XDG_CONFIG_HOME: join(fakeHome, ".config"),
      XDG_STATE_HOME: join(fakeHome, ".local", "state"),
      AGENT_BUS_ROOT: stateRoot,
      AGENT_BUS_AGENT: "agent-alpha",
      PATH: "/usr/bin:/bin",
    },
    stdio: ["pipe", "pipe", "pipe"],
  });

  try {
    const initRes = await mcpCall(child, {
      jsonrpc: "2.0",
      id: 1,
      method: "initialize",
      params: { protocolVersion: "2024-11-05", capabilities: {}, clientInfo: { name: "test", version: "1.0.0" } },
    });
    assert.ok(initRes.result?.serverInfo?.name, "expected MCP initialize serverInfo");
    child.stdin.write(`${JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" })}\n`);

    const toolsRes = await mcpCall(child, { jsonrpc: "2.0", id: 2, method: "tools/list", params: {} });
    const toolNames = (toolsRes.result?.tools || []).map((t) => t.name);
    assert.ok(toolNames.includes("service_status"), "missing service_status tool");
    assert.ok(toolNames.includes("update_status"), "missing update_status tool");
    assert.ok(toolNames.includes("send"), "missing send tool");

    const resList = await mcpCall(child, { jsonrpc: "2.0", id: 3, method: "resources/list", params: {} });
    const uris = (resList.result?.resources || []).map((r) => r.uri);
    assert.ok(uris.includes("agent-bus://protocol/active"), "missing agent-bus://protocol/active");
    assert.ok(uris.includes("agent-bus://inbox/unread"), "missing agent-bus://inbox/unread");

    const svcCall = await mcpCall(child, {
      jsonrpc: "2.0",
      id: 4,
      method: "tools/call",
      params: { name: "service_status", arguments: {} },
    });
    assert.ok(!svcCall.error, `service_status errored: ${JSON.stringify(svcCall)}`);

    const protoRead = await mcpCall(child, {
      jsonrpc: "2.0",
      id: 5,
      method: "resources/read",
      params: { uri: "agent-bus://protocol/active" },
    });
    assert.ok(protoRead.result?.contents?.[0]?.text, "expected active protocol resource text");
  } finally {
    child.kill("SIGTERM");
    await new Promise((r) => child.once("exit", r));
  }
});

function buildTarGz(entries) {
  const blocks = [];
  for (const { name, content } of entries) {
    const hdr = Buffer.alloc(512, 0);
    hdr.write(name, 0, Math.min(name.length, 100), "utf8");
    hdr.write("0000755\0", 100, 8, "ascii");
    hdr.write("0000000\0", 108, 8, "ascii");
    hdr.write("0000000\0", 116, 8, "ascii");
    hdr.write(`${content.length.toString(8).padStart(11, "0")}\0`, 124, 12, "ascii");
    hdr.write(`${Math.floor(Date.now() / 1000).toString(8).padStart(11, "0")}\0`, 136, 12, "ascii");
    hdr.fill(0x20, 148, 156);
    hdr[156] = 48; // '0' regular file
    hdr.write("ustar\0", 257, 6, "ascii");
    hdr.write("00", 263, 2, "ascii");
    let sum = 0;
    for (let i = 0; i < 512; i += 1) sum += hdr[i];
    hdr.write(`${sum.toString(8).padStart(6, "0")}\0 `, 148, 8, "ascii");
    blocks.push(hdr, content);
    const rem = content.length % 512;
    if (rem !== 0) blocks.push(Buffer.alloc(512 - rem, 0));
  }
  blocks.push(Buffer.alloc(1024, 0));
  return gzipSync(Buffer.concat(blocks));
}

async function startMockReleaseServer(binBytes, { version = "2.16.0", tamperSig = false, tamperArchive = false } = {}) {
  const { publicKey, privateKey } = generateKeyPairSync("ed25519");
  const publicKeyPEM = publicKey.export({ type: "spki", format: "pem" }).toString();
  const { goos, goarch } = mapPlatformArch();
  const exeName = goos === "windows" ? "agent-bus.exe" : "agent-bus";
  const archiveName = `agent-bus_${version}_${goos}_${goarch}.tar.gz`;
  const archiveBuf = buildTarGz([{ name: exeName, content: binBytes }]);
  const manifestBuf = Buffer.from(
    JSON.stringify({ version, channel: "stable", wire_version: "1.4.0", min_plugin_version: "2.16.0" }, null, 2) + "\n",
    "utf8",
  );
  const sha = (b) => createHash("sha256").update(b).digest("hex");
  const checksumsBuf = Buffer.from(
    `${sha(manifestBuf)}  release-manifest.json\n${sha(archiveBuf)}  ${archiveName}\n`,
    "utf8",
  );
  const sigBuf = cryptoSign(null, checksumsBuf, privateKey);
  const servedSig = tamperSig ? Buffer.from(sigBuf.toString("hex").replace(/^./, (c) => (c === "a" ? "b" : "a")), "hex") : sigBuf;
  const servedArchive = tamperArchive ? Buffer.concat([archiveBuf, Buffer.from("tamper")]) : archiveBuf;

  let baseUrl = "";
  const server = http.createServer((req, res) => {
    if (req.url === "/repos/Helms-AI/agent-bus/releases/latest") {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(
        JSON.stringify({
          tag_name: `v${version}`,
          assets: [
            { name: "release-manifest.json", browser_download_url: `${baseUrl}/assets/release-manifest.json` },
            { name: "checksums.txt", browser_download_url: `${baseUrl}/assets/checksums.txt` },
            { name: "checksums.txt.sig", browser_download_url: `${baseUrl}/assets/checksums.txt.sig` },
            { name: archiveName, browser_download_url: `${baseUrl}/assets/${archiveName}` },
          ],
        }),
      );
      return;
    }
    if (req.url === "/assets/release-manifest.json") {
      res.writeHead(200);
      res.end(manifestBuf);
      return;
    }
    if (req.url === "/assets/checksums.txt") {
      res.writeHead(200);
      res.end(checksumsBuf);
      return;
    }
    if (req.url === "/assets/checksums.txt.sig") {
      res.writeHead(200);
      res.end(servedSig);
      return;
    }
    if (req.url === `/assets/${archiveName}`) {
      res.writeHead(200);
      res.end(servedArchive);
      return;
    }
    res.writeHead(404);
    res.end("not found");
  });

  await new Promise((resolveListen) => server.listen(0, "127.0.0.1", resolveListen));
  const addr = server.address();
  baseUrl = `http://127.0.0.1:${addr.port}`;
  return {
    baseUrl,
    publicKeyPEM,
    close: () => new Promise((r) => server.close(() => r())),
  };
}

test("detectState accurately classifies all five first-run onboarding states", () => {
  const sandbox = mkTemp("ab-detect-");
  const ws = join(sandbox, "ws");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  mkdirSync(ws, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  const baseEnv = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };

  // 1. missing_binary
  assert.equal(detectState({ env: baseEnv, cwd: ws }).state, "missing_binary");

  // 2. incompatible_binary (v2.1.0 < min 2.16.0)
  writeFakeBin(binDir, "agent-bus", { version: "2.1.0", wire_version: "1.4.0" });
  assert.equal(detectState({ env: baseEnv, cwd: ws }).state, "incompatible_binary");

  // 3. unconfigured
  writeFakeBin(binDir, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  assert.equal(detectState({ env: baseEnv, cwd: ws }).state, "unconfigured");

  // 4. service_stopped (local NATS configured, no healthy service.json)
  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({
      root: stateRoot,
      routes: ["nats"],
      adapters: { nats: { type: "nats", servers: ["tls://127.0.0.1:4222"] } },
    }),
  );
  assert.equal(detectState({ env: baseEnv, cwd: ws }).state, "service_stopped");

  // 5. ready (healthy service.json)
  writeFileSync(
    join(stateRoot, "service.json"),
    JSON.stringify({ running: true, healthy: true, draining: false, nats_url: "tls://127.0.0.1:4222" }),
  );
  assert.equal(detectState({ env: baseEnv, cwd: ws }).state, "ready");

  // A session profile holds only an env block that selects the shared bus.
  const profiles = join(cfgDir, "profiles");
  mkdirSync(profiles, { recursive: true });
  writeFileSync(join(profiles, "team-bus.json"), JSON.stringify({
    routes: ["nats"], adapters: { nats: { type: "nats", servers: ["tls://bus.example.test:4222"] } },
  }));
  writeFileSync(join(profiles, "reviewer.json"), JSON.stringify({ env: { AGENT_BUS_CONFIG: "team-bus.json" } }));
  const selected = detectState({ env: { ...baseEnv, AGENT_BUS_PROFILE: "reviewer" }, cwd: ws });
  assert.equal(selected.state, "ready");
  assert.equal(selected.configPath, join(profiles, "team-bus.json"));
});

test("first-run bootstrap rejects tampered signatures/checksums and auto-bootstraps SessionStart + MCP with zero restart", async () => {
  const sandbox = mkTemp("ab-bootstrap-e2e-");
  const buildDir = join(sandbox, "build");
  const work = join(sandbox, "work");
  mkdirSync(buildDir, { recursive: true });
  mkdirSync(work, { recursive: true });

  const builtBin = join(buildDir, process.platform === "win32" ? "agent-bus.exe" : "agent-bus");
  execFileSync("go", ["build", "-o", builtBin, "./cmd/agent-bus"], { cwd: resolve("."), stdio: "pipe" });
  const binBytes = readFileSync(builtBin);

  // 1. Tampered Ed25519 signature must fail closed.
  const badSigSrv = await startMockReleaseServer(binBytes, { tamperSig: true });
  try {
    const h = join(sandbox, "home-badsig");
    await assert.rejects(
      () =>
        installSignedBinary({
          env: {
            HOME: h,
            AGENT_BUS_RELEASE_API_URL: badSigSrv.baseUrl,
            AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: badSigSrv.publicKeyPEM,
          },
          cwd: work,
          installDir: join(h, ".local", "bin"),
          stateRoot: join(h, ".local", "state", "agent-bus"),
        }),
      /Ed25519 signature verification failed/,
    );
    assert.equal(existsSync(join(h, ".local", "bin", "agent-bus")), false);
  } finally {
    await badSigSrv.close();
  }

  // 2. Tampered archive SHA-256 must fail closed.
  const badShaSrv = await startMockReleaseServer(binBytes, { tamperArchive: true });
  try {
    const h = join(sandbox, "home-badsha");
    await assert.rejects(
      () =>
        installSignedBinary({
          env: {
            HOME: h,
            AGENT_BUS_RELEASE_API_URL: badShaSrv.baseUrl,
            AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: badShaSrv.publicKeyPEM,
          },
          cwd: work,
          installDir: join(h, ".local", "bin"),
          stateRoot: join(h, ".local", "state", "agent-bus"),
        }),
      /SHA-256 mismatch/,
    );
    assert.equal(existsSync(join(h, ".local", "bin", "agent-bus")), false);
  } finally {
    await badShaSrv.close();
  }

  // 3. Valid signed release -> SessionStart hook auto-bootstraps end-to-end and outputs "agent-bus is ready and connected".
  const goodSrv = await startMockReleaseServer(binBytes);
  try {
    const h1 = join(sandbox, "home-hook");
    const hookEnv = {
      ...process.env,
      HOME: h1,
      XDG_CONFIG_HOME: join(h1, ".config"),
      XDG_STATE_HOME: join(h1, ".local", "state"),
      PATH: "/usr/bin:/bin",
      AGENT_BUS_AUTO_SETUP: "1",
      AGENT_BUS_SETUP_MODE: "local",
      AGENT_BUS_AGENT: "agent-new",
      AGENT_BUS_RELEASE_API_URL: goodSrv.baseUrl,
      AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: goodSrv.publicKeyPEM,
    };
    const { stdout: firstOut } = await execFileAsync(process.execPath, [resolve("plugins/agent-bus/hooks/session-start.mjs")], {
      cwd: work,
      env: hookEnv,
      encoding: "utf8",
    });
    assert.match(firstOut, /Verifying Ed25519 signature/, `expected transparent progress in:\n${firstOut}`);
    assert.match(firstOut, /agent-bus is ready and connected/, `expected ready banner in:\n${firstOut}`);
    assert.equal(existsSync(join(h1, ".local", "bin", "agent-bus")), true);
    assert.equal(existsSync(join(h1, ".local", "state", "agent-bus", "onboarding.json")), true);

    // Second run is fast-path ready without re-downloading.
    const { stdout: secondOut } = await execFileAsync(process.execPath, [resolve("plugins/agent-bus/hooks/session-start.mjs")], {
      cwd: work,
      env: { ...hookEnv, AGENT_BUS_RELEASE_API_URL: "http://127.0.0.1:1" },
      encoding: "utf8",
    });
    assert.match(secondOut, /agent-bus is ready and connected/);
    assert.doesNotMatch(secondOut, /Fetching latest signed release/);

    // 4. mcp-launch.mjs automatic first-run bootstrap on empty HOME -> live Go MCP tools on turn 1.
    const h2 = join(sandbox, "home-mcp-auto");
    const autoMcp = spawn(process.execPath, [resolve("plugins/agent-bus/scripts/mcp-launch.mjs")], {
      cwd: work,
      env: {
        ...process.env,
        HOME: h2,
        XDG_CONFIG_HOME: join(h2, ".config"),
        XDG_STATE_HOME: join(h2, ".local", "state"),
        PATH: "/usr/bin:/bin",
        AGENT_BUS_AUTO_SETUP: "1",
        AGENT_BUS_SETUP_MODE: "local",
        AGENT_BUS_AGENT: "agent-auto",
        AGENT_BUS_RELEASE_API_URL: goodSrv.baseUrl,
        AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: goodSrv.publicKeyPEM,
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    let autoStderr = "";
    autoMcp.stderr.on("data", (d) => {
      autoStderr += d.toString("utf8");
    });
    try {
      const initRes = await mcpCall(autoMcp, {
        jsonrpc: "2.0",
        id: 1,
        method: "initialize",
        params: { protocolVersion: "2024-11-05", capabilities: {}, clientInfo: { name: "test", version: "1.0.0" } },
      });
      assert.ok(initRes.result?.serverInfo?.name, "expected live Go MCP serverInfo");
      autoMcp.stdin.write(`${JSON.stringify({ jsonrpc: "2.0", method: "notifications/initialized" })}\n`);
      const toolsRes = await mcpCall(autoMcp, { jsonrpc: "2.0", id: 2, method: "tools/list", params: {} });
      const names = (toolsRes.result?.tools || []).map((t) => t.name);
      assert.ok(names.includes("send") && names.includes("service_status"), `expected live tools, got ${names}`);
      assert.match(autoStderr, /agent-bus is ready and connected/);
    } finally {
      autoMcp.kill("SIGTERM");
      await new Promise((r) => autoMcp.once("exit", r));
    }

    // 5. Bootstrap Mode fallback + zero-restart hot handoff via setup_install tool.
    const h3 = join(sandbox, "home-mcp-bootstrap-handoff");
    const handoffMcp = spawn(process.execPath, [resolve("plugins/agent-bus/scripts/mcp-launch.mjs")], {
      cwd: work,
      env: {
        ...process.env,
        HOME: h3,
        XDG_CONFIG_HOME: join(h3, ".config"),
        XDG_STATE_HOME: join(h3, ".local", "state"),
        PATH: "/usr/bin:/bin",
        AGENT_BUS_NO_AUTO_SETUP: "1",
        AGENT_BUS_AGENT: "agent-handoff",
        AGENT_BUS_RELEASE_API_URL: goodSrv.baseUrl,
        AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: goodSrv.publicKeyPEM,
      },
      stdio: ["pipe", "pipe", "pipe"],
    });
    const notifications = [];
    handoffMcp.stdout.on("data", (chunk) => {
      for (const line of chunk.toString("utf8").split("\n")) {
        if (!line.trim()) continue;
        try {
          const m = JSON.parse(line);
          if (m.method && m.id === undefined) notifications.push(m.method);
        } catch {}
      }
    });
    try {
      const initBoot = await mcpCall(handoffMcp, {
        jsonrpc: "2.0",
        id: 1,
        method: "initialize",
        params: { protocolVersion: "2024-11-05", capabilities: {}, clientInfo: { name: "test", version: "1.0.0" } },
      });
      assert.equal(initBoot.result?.serverInfo?.name, "agent-bus-bootstrap");
      const bootTools = await mcpCall(handoffMcp, { jsonrpc: "2.0", id: 2, method: "tools/list", params: {} });
      assert.deepEqual(
        (bootTools.result?.tools || []).map((t) => t.name),
        ["setup_status", "setup_install"],
      );
      const installSchemaProps = bootTools.result?.tools?.find((t) => t.name === "setup_install")?.inputSchema?.properties || {};
      for (const k of ["ca_file", "token_env", "user_env", "password_env", "creds_file"]) {
        assert.ok(k in installSchemaProps, `setup_install schema missing ${k}`);
      }

      const installCall = await mcpCall(handoffMcp, {
        jsonrpc: "2.0",
        id: 3,
        method: "tools/call",
        params: { name: "setup_install", arguments: { mode: "local" } },
      });
      assert.equal(installCall.result?.isError, false, JSON.stringify(installCall));
      assert.match(installCall.result?.content?.[0]?.text || "", /agent-bus is ready and connected/);
      assert.ok(notifications.includes("notifications/tools/list_changed"), `missing tools list_changed: ${notifications}`);
      assert.ok(notifications.includes("notifications/resources/list_changed"), `missing resources list_changed: ${notifications}`);

      // Same stdio connection now routes directly to live Go agent-bus mcp!
      const liveTools = await mcpCall(handoffMcp, { jsonrpc: "2.0", id: 4, method: "tools/list", params: {} });
      const liveNames = (liveTools.result?.tools || []).map((t) => t.name);
      assert.ok(liveNames.includes("send") && liveNames.includes("service_status"), `expected live tools after handoff, got ${liveNames}`);
    } finally {
      handoffMcp.kill("SIGTERM");
      await new Promise((r) => handoffMcp.once("exit", r));
    }

    // 6. Concurrent first-run setup (SessionStart + mcp-launch firing together) serializes cleanly via setup.lock.
    const h4 = join(sandbox, "home-concurrent");
    const concEnv = {
      ...process.env,
      HOME: h4,
      XDG_CONFIG_HOME: join(h4, ".config"),
      XDG_STATE_HOME: join(h4, ".local", "state"),
      PATH: "/usr/bin:/bin",
      AGENT_BUS_AUTO_SETUP: "1",
      AGENT_BUS_SETUP_MODE: "local",
      AGENT_BUS_AGENT: "agent-race",
      AGENT_BUS_RELEASE_API_URL: goodSrv.baseUrl,
      AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: goodSrv.publicKeyPEM,
    };
    const [rA, rB] = await Promise.all([
      ensureReady({ env: concEnv, cwd: work, log: () => {} }),
      ensureReady({ env: concEnv, cwd: work, log: () => {} }),
    ]);
    assert.equal(rA.ok, true);
    assert.equal(rB.ok, true);
    assert.match(rA.readyMessage, /agent-bus is ready and connected/);
    assert.match(rB.readyMessage, /agent-bus is ready and connected/);
    assert.equal(Number(rA.performedSetup) + Number(rB.performedSetup), 1, "exactly one caller should run setup while the sibling waits");
  } finally {
    await goodSrv.close();
  }
});

test("bootstrap.mjs forwards external auth flags and refuses literal secrets", async () => {
  const builtArgs = buildSetupArgs({
    mode: "external",
    externalNats: "tls://broker.example.test:4222",
    profile: "shared-team",
    caFile: "/tmp/ca.pem",
    tokenEnv: "AGENT_BUS_NATS_TOKEN",
    userEnv: "AGENT_BUS_NATS_USER",
    passwordEnv: "AGENT_BUS_NATS_PASS",
    credsFile: "/tmp/agent.creds",
  });
  assert.deepEqual(builtArgs, [
    "setup",
    "--mode",
    "external",
    "--non-interactive",
    "--json",
    "--profile",
    "shared-team",
    "--external-nats",
    "tls://broker.example.test:4222",
    "--ca-file",
    "/tmp/ca.pem",
    "--token-env",
    "AGENT_BUS_NATS_TOKEN",
    "--user-env",
    "AGENT_BUS_NATS_USER",
    "--password-env",
    "AGENT_BUS_NATS_PASS",
    "--creds-file",
    "/tmp/agent.creds",
  ]);

  assert.throws(
    () => buildSetupArgs({ mode: "external", tokenEnv: "not-a-valid-env-name!" }),
    /environment variable name/i,
  );
  const badUrl = ["tls://", "alice", ":", "secretval", "@broker.example.test:4222"].join("");
  assert.throws(
    () => buildSetupArgs({ mode: "external", externalNats: badUrl }),
    /must not embed credentials/i,
  );

  // Verify end-to-end forwarding through ensureReady to the agent-bus binary.
  const sandbox = mkTemp("ab-boot-ext-");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const ws = join(sandbox, "ws");
  const capturedPath = join(sandbox, "argv.txt");
  mkdirSync(binDir, { recursive: true });
  mkdirSync(ws, { recursive: true });

  const fakeBin = join(binDir, "agent-bus");
  writeFileSync(
    fakeBin,
    `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"2.16.0","wire_version":"1.4.0"}'
  exit 0
fi
if [ "$1" = "setup" ]; then
  printf '%s\\n' "$@" > "${capturedPath}"
  echo '{"ok":true,"ready":true,"connected":true,"mode":"external","version":"2.16.0","wire_version":"1.4.0","nats_url":"tls://broker.example.test:4222","routes":["nats"],"identity":"agent-ext","steps":["Configured external NATS broker."]}'
  exit 0
fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBin, 0o755);

  const res = await ensureReady({
    mode: "external",
    externalNats: "tls://broker.example.test:4222",
    caFile: "/tmp/team-ca.pem",
    tokenEnv: "AGENT_BUS_NATS_TOKEN",
    userEnv: "AGENT_BUS_NATS_USER",
    passwordEnv: "AGENT_BUS_NATS_PASS",
    credsFile: "/tmp/team.creds",
    env: {
      HOME: home,
      XDG_CONFIG_HOME: join(home, ".config"),
      XDG_STATE_HOME: join(home, ".local", "state"),
      PATH: "/usr/bin:/bin",
    },
    cwd: ws,
    force: true,
    log: () => {},
  });
  assert.equal(res.ok, true);
  const forwarded = readFileSync(capturedPath, "utf8").trim().split("\n");
  assert.ok(forwarded.includes("--ca-file") && forwarded.includes("/tmp/team-ca.pem"));
  assert.ok(forwarded.includes("--token-env") && forwarded.includes("AGENT_BUS_NATS_TOKEN"));
  assert.ok(forwarded.includes("--user-env") && forwarded.includes("AGENT_BUS_NATS_USER"));
  assert.ok(forwarded.includes("--password-env") && forwarded.includes("AGENT_BUS_NATS_PASS"));
  assert.ok(forwarded.includes("--creds-file") && forwarded.includes("/tmp/team.creds"));

  // Direct CLI must reject literal secret flags.
  await assert.rejects(
    () =>
      execFileAsync(process.execPath, [resolve("plugins/agent-bus/scripts/bootstrap.mjs"), "--token", "dummy"], {
        cwd: ws,
        env: { HOME: home, PATH: "/usr/bin:/bin" },
        encoding: "utf8",
      }),
    /refusing literal secret flag/i,
  );
});

test("hooks/pre-compact.mjs handles missing binary, empty inbox, active questions/leases, and --antigravity mode", async () => {
  const sandbox = mkTemp("ab-precompact-");
  const ws = join(sandbox, "ws");
  const emptyHome = join(sandbox, "empty-home");
  mkdirSync(ws, { recursive: true });
  mkdirSync(emptyHome, { recursive: true });

  const hookPath = resolve("plugins/agent-bus/hooks/pre-compact.mjs");
  const baseEnv = {
    ...process.env,
    HOME: emptyHome,
    XDG_CONFIG_HOME: join(emptyHome, ".config"),
    XDG_STATE_HOME: join(emptyHome, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };

  // 1. Missing binary -> fail-open exit 0, silent plain output, clean JSON in --antigravity mode.
  const missPlain = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env: baseEnv, encoding: "utf8" });
  assert.equal(missPlain.stdout.trim(), "");

  const missAG = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env: baseEnv, encoding: "utf8" });
  assert.deepEqual(JSON.parse(missAG.stdout), {});

  // 2. Installed binary with empty inbox and no claimed records -> silent / continue without message.
  const homeEmpty = join(sandbox, "home-empty");
  const binEmpty = join(homeEmpty, ".local", "bin");
  mkdirSync(binEmpty, { recursive: true });
  const fakeEmpty = join(binEmpty, "agent-bus");
  writeFileSync(
    fakeEmpty,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[]'; exit 0; fi
if [ "$1" = "records" ]; then echo '[]'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeEmpty, 0o755);
  const envEmpty = {
    ...process.env,
    HOME: homeEmpty,
    XDG_CONFIG_HOME: join(homeEmpty, ".config"),
    XDG_STATE_HOME: join(homeEmpty, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const okEmpty = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env: envEmpty, encoding: "utf8" });
  assert.equal(okEmpty.stdout.trim(), "");
  const okEmptyAG = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env: envEmpty, encoding: "utf8" });
  assert.deepEqual(JSON.parse(okEmptyAG.stdout), {});

  // 3. Active needs=answer questions + claimed record leases -> concise one-line reminder.
  const homeBusy = join(sandbox, "home-busy");
  const binBusy = join(homeBusy, ".local", "bin");
  mkdirSync(binBusy, { recursive: true });
  const fakeBusy = join(binBusy, "agent-bus");
  writeFileSync(
    fakeBusy,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[{"id":"m1","needs":"answer","marker":"QUESTION"},{"id":"m2","needs":"answer","marker":"QUESTION"}]'; exit 0; fi
if [ "$1" = "records" ]; then echo '[{"id":"r1","state":"claimed"},{"id":"r2","state":"pending"}]'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBusy, 0o755);
  const envBusy = {
    ...process.env,
    HOME: homeBusy,
    XDG_CONFIG_HOME: join(homeBusy, ".config"),
    XDG_STATE_HOME: join(homeBusy, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const busyPlain = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env: envBusy, encoding: "utf8" });
  assert.match(busyPlain.stdout, /2 open question\(s\)/);
  assert.match(busyPlain.stdout, /1 claimed record lease\(s\)/);
  assert.equal(busyPlain.stdout.trim().split("\n").length, 1);

  const busyAG = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env: envBusy, encoding: "utf8" });
  const parsedAG = JSON.parse(busyAG.stdout);
  assert.equal("decision" in parsedAG, false);
  const busyAgMsg = parsedAG?.injectSteps?.[0]?.systemMessage?.systemMessage || "";
  assert.match(busyAgMsg, /2 open question\(s\)/);
  assert.match(busyAgMsg, /1 claimed record lease\(s\)/);

  // 4. Expired claimed record leases (lease_until <= now) must NOT trigger false-positive reminders!
  const homeExpired = join(sandbox, "home-expired");
  const binExpired = join(homeExpired, ".local", "bin");
  mkdirSync(binExpired, { recursive: true });
  const fakeExpired = join(binExpired, "agent-bus");
  const futureISO = new Date(Date.now() + 600_000).toISOString();
  const pastISO = new Date(Date.now() - 600_000).toISOString();
  writeFileSync(
    fakeExpired,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[]'; exit 0; fi
if [ "$1" = "records" ]; then echo '[{"id":"r-old","state":"claimed","lease_until":"${pastISO}"},{"id":"r-pend","state":"pending"}]'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeExpired, 0o755);
  const envExpired = {
    ...process.env,
    HOME: homeExpired,
    XDG_CONFIG_HOME: join(homeExpired, ".config"),
    XDG_STATE_HOME: join(homeExpired, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const expAG = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env: envExpired, encoding: "utf8" });
  assert.deepEqual(JSON.parse(expAG.stdout), {});

  // Still counts claimed leases whose lease_until is in the future while skipping expired ones.
  writeFileSync(
    fakeExpired,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[]'; exit 0; fi
if [ "$1" = "records" ]; then echo '[{"id":"r-old","state":"claimed","lease_until":"${pastISO}"},{"id":"r-live","state":"claimed","lease_until":"${futureISO}"}]'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeExpired, 0o755);
  const mixedPlain = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env: envExpired, encoding: "utf8" });
  assert.match(mixedPlain.stdout, /1 claimed record lease\(s\)/);
});

test("hooks/session-start.mjs surfaces unread actionable count and cached update nudge cleanly", async () => {
  const sandbox = mkTemp("ab-session-probes-");
  const ws = join(sandbox, "ws");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  mkdirSync(ws, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({ agent: "agent-probe", root: stateRoot, routes: ["local"] }),
    "utf8",
  );
  const fakeBin = join(binDir, "agent-bus");
  writeFileSync(
    fakeBin,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "status" ]; then echo '{"routes":["local"],"mailbox":"agent-probe"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[{"id":"a","needs":"answer","marker":"QUESTION"},{"id":"b","needs":"ack","marker":"HANDOFF"},{"id":"c","needs":"none","marker":"INVITE"},{"id":"d","needs":"none","marker":"PROGRESS"}]'; exit 0; fi
if [ "$1" = "update" ] && [ "$2" = "status" ]; then echo '{"update_available":true,"latest_version":"9.9.0"}'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBin, 0o755);

  const env = {
    ...process.env,
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const hookPath = resolve("plugins/agent-bus/hooks/session-start.mjs");

  const plain = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env, encoding: "utf8" });
  assert.match(plain.stdout, /agent-bus is ready and connected/);
  assert.match(plain.stdout, /ISO 24495-1:2023 Plain English/);
  assert.match(plain.stdout, /\| unread: 3 actionable/);
  assert.match(plain.stdout, /Update available: v9\.9\.0/);
  assert.doesNotMatch(plain.stdout, /\bwire=/);

  const ag = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env, encoding: "utf8" });
  const parsed = JSON.parse(ag.stdout);
  assert.equal("decision" in parsed, false);
  const agMsg = parsed?.injectSteps?.[0]?.systemMessage?.systemMessage || "";
  assert.match(agMsg, /agent-bus is ready and connected/);
  assert.match(agMsg, /ISO 24495-1:2023 Plain English/);
  assert.match(agMsg, /\| unread: 3 actionable/);
  assert.match(agMsg, /Update available: v9\.9\.0/);
  assert.doesNotMatch(agMsg, /\bwire=/);
});

test("mcp_config.json uses resilient cross-harness plugin-root locator", async () => {
  const cfg = JSON.parse(readFileSync(resolve("plugins/agent-bus/mcp_config.json"), "utf8"));
  const srv = cfg?.mcpServers?.["agent-bus"];
  assert.equal(srv?.command, "/bin/sh");
  assert.equal(srv?.args?.[0], "-c");
  const script = String(srv?.args?.[3] || "");
  assert.doesNotMatch(script, /\$\{PLUGIN_ROOT\}/);
  for (const needle of [
    "PLUGIN_ROOT",
    "ANTIGRAVITY_PLUGIN_ROOT",
    "GEMINI_PLUGIN_ROOT",
    ".gemini",
    "mcp-launch.mjs",
  ]) {
    assert.ok(script.includes(needle), `mcp_config.json locator missing ${needle}`);
  }
  assert.doesNotThrow(() => new Function(script), "mcp_config.json inline locator must parse cleanly");

  // Verify live resolution via PLUGIN_ROOT and ~/.gemini/config/plugins/agent-bus fallback.
  const sandbox = mkTemp("ab-mcpcfg-");
  const fakeHome = join(sandbox, "home");
  const fallbackPlugin = join(fakeHome, ".gemini", "config", "plugins", "agent-bus");
  const explicitPlugin = join(sandbox, "explicit-plugin");
  for (const dir of [fallbackPlugin, explicitPlugin]) {
    mkdirSync(join(dir, "scripts"), { recursive: true });
    writeFileSync(
      join(dir, "scripts", "mcp-launch.mjs"),
      `process.stdout.write(${JSON.stringify(dir)} + "\\n");\n`,
      "utf8",
    );
  }

  const viaEnv = await execFileAsync(process.execPath, ["-e", script], {
    env: { HOME: fakeHome, PLUGIN_ROOT: explicitPlugin, PATH: process.env.PATH },
    encoding: "utf8",
  });
  assert.equal(viaEnv.stdout.trim(), explicitPlugin);

  const viaFallback = await execFileAsync(process.execPath, ["-e", script], {
    env: { HOME: fakeHome, PATH: process.env.PATH },
    encoding: "utf8",
  });
  assert.equal(viaFallback.stdout.trim(), fallbackPlugin);
});

test(".mcp.json inline locator prefers semver over alphabetical SHA, honors installed_plugins.json, and resolves Antigravity paths", async () => {
  const cfg = JSON.parse(readFileSync(resolve("plugins/agent-bus/.mcp.json"), "utf8"));
  const srv = cfg?.mcpServers?.["agent-bus"];
  assert.equal(srv?.command, "node");
  assert.equal(srv?.args?.[0], "-e");
  const script = String(srv?.args?.[1] || "");
  assert.doesNotThrow(() => new Function(script), ".mcp.json inline locator must parse cleanly");

  const mkPluginStub = (dir, version, manifestRel = ".claude-plugin/plugin.json") => {
    mkdirSync(join(dir, "scripts"), { recursive: true });
    writeFileSync(
      join(dir, "scripts", "mcp-launch.mjs"),
      `process.stdout.write(${JSON.stringify(dir)} + "\\n");\n`,
      "utf8",
    );
    if (version) {
      const mPath = join(dir, manifestRel);
      mkdirSync(resolve(mPath, ".."), { recursive: true });
      writeFileSync(mPath, JSON.stringify({ name: "agent-bus", version }, null, 2), "utf8");
    }
  };

  // 1. Semver beats alphabetical SHA order ("f1fc29d62838" v2.1.0 vs "082eeecee199" v2.16.0) even if v2.1.0 has newer mtime.
  const sandbox = mkTemp("ab-dotmcp-");
  const homeCache = join(sandbox, "home-cache");
  const oldShaDir = join(homeCache, ".claude", "plugins", "cache", "demo-mkt", "agent-bus", "f1fc29d62838");
  const newShaDir = join(homeCache, ".claude", "plugins", "cache", "demo-mkt", "agent-bus", "082eeecee199");
  mkPluginStub(oldShaDir, "2.1.0");
  mkPluginStub(newShaDir, "2.16.0");
  const olderDate = new Date(Date.now() - 60_000);
  const newerDate = new Date();
  utimesSync(newShaDir, olderDate, olderDate);
  utimesSync(oldShaDir, newerDate, newerDate);

  const cleanEnv = (homeDir) => ({
    HOME: homeDir,
    PATH: process.env.PATH,
  });

  const viaCache = await execFileAsync(process.execPath, ["-e", script], {
    env: cleanEnv(homeCache),
    encoding: "utf8",
  });
  assert.equal(
    viaCache.stdout.trim(),
    newShaDir,
    "expected 082eeecee199 (v2.16.0) to beat f1fc29d62838 (v2.1.0) despite alphabetical SHA order",
  );

  // 2. Same semver breaks ties by newest mtimeMs rather than alphabetical SHA order.
  const homeTie = join(sandbox, "home-tie");
  const zzzOlder = join(homeTie, ".claude", "plugins", "cache", "demo-mkt", "agent-bus", "zzzz9999");
  const aaaNewer = join(homeTie, ".claude", "plugins", "cache", "demo-mkt", "agent-bus", "00001111");
  mkPluginStub(zzzOlder, "2.16.0");
  mkPluginStub(aaaNewer, "2.16.0");
  utimesSync(zzzOlder, olderDate, olderDate);
  utimesSync(aaaNewer, newerDate, newerDate);

  const viaTie = await execFileAsync(process.execPath, ["-e", script], {
    env: cleanEnv(homeTie),
    encoding: "utf8",
  });
  assert.equal(viaTie.stdout.trim(), aaaNewer, "expected equal-semver tie to pick newest mtimeMs");

  // 3. ~/.claude/plugins/installed_plugins.json installPath wins immediately over cache entries.
  const pinnedDir = join(sandbox, "pinned-install");
  mkPluginStub(pinnedDir, "2.2.0");
  mkdirSync(join(homeCache, ".claude", "plugins"), { recursive: true });
  writeFileSync(
    join(homeCache, ".claude", "plugins", "installed_plugins.json"),
    JSON.stringify(
      {
        version: 2,
        plugins: {
          "agent-bus@demo-mkt": [
            {
              scope: "user",
              installPath: pinnedDir,
              version: "2.2.0",
            },
          ],
        },
      },
      null,
      2,
    ),
    "utf8",
  );

  const viaInstalled = await execFileAsync(process.execPath, ["-e", script], {
    env: cleanEnv(homeCache),
    encoding: "utf8",
  });
  assert.equal(
    viaInstalled.stdout.trim(),
    pinnedDir,
    "expected installed_plugins.json installPath to take precedence over cache scanning",
  );

  // 4. Antigravity plugin paths (~/.gemini/antigravity/plugins/agent-bus and ~/.gemini/config/plugins/agent-bus) resolve cleanly.
  const homeAg = join(sandbox, "home-ag");
  const agPluginDir = join(homeAg, ".gemini", "antigravity", "plugins", "agent-bus");
  mkPluginStub(agPluginDir, "2.16.0", ".antigravity-plugin/plugin.json");
  const viaAg = await execFileAsync(process.execPath, ["-e", script], {
    env: cleanEnv(homeAg),
    encoding: "utf8",
  });
  assert.equal(viaAg.stdout.trim(), agPluginDir);

  const homeGeminiCfg = join(sandbox, "home-gemini-cfg");
  const geminiCfgPluginDir = join(homeGeminiCfg, ".gemini", "config", "plugins", "agent-bus");
  mkPluginStub(geminiCfgPluginDir, "2.16.0", ".antigravity-plugin/plugin.json");
  const viaGeminiCfg = await execFileAsync(process.execPath, ["-e", script], {
    env: cleanEnv(homeGeminiCfg),
    encoding: "utf8",
  });
  assert.equal(viaGeminiCfg.stdout.trim(), geminiCfgPluginDir);
});

test("ensureReady upgrades incompatible_binary without running setup or modifying existing Slack config.json", async () => {
  const sandbox = mkTemp("ab-slack-upgrade-");
  const work = join(sandbox, "work");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  const setupCalledMarker = join(sandbox, "setup-called.txt");
  mkdirSync(work, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  // Existing incompatible 2.1.0 binary
  writeFakeBin(binDir, "agent-bus", { version: "2.1.0", wire_version: "1.4.0" });

  // Existing Slack config.json (must remain byte-for-byte untouched!)
  const cfgPath = join(cfgDir, "config.json");
  const originalConfig =
    JSON.stringify(
      {
        agent: "agent-slack",
        root: stateRoot,
        routes: ["slack"],
        adapters: {
          slack: { type: "slack", channel: "C00000001" },
        },
      },
      null,
      2,
    ) + "\n";
  writeFileSync(cfgPath, originalConfig, "utf8");

  // Release binary stub: passes --version & status, FAILS and writes marker if `setup` is ever invoked.
  const upgradedScript = Buffer.from(
    `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"2.16.0","wire_version":"1.4.0"}'
  exit 0
fi
if [ "$1" = "status" ]; then
  echo '{"routes":["slack"],"mailbox":"agent-slack"}'
  exit 0
fi
if [ "$1" = "setup" ]; then
  echo "setup should not be called" > "${setupCalledMarker}"
  exit 99
fi
exit 0
`,
    "utf8",
  );

  const srv = await startMockReleaseServer(upgradedScript, { version: "2.16.0" });
  try {
    const env = {
      HOME: home,
      XDG_CONFIG_HOME: join(home, ".config"),
      XDG_STATE_HOME: join(home, ".local", "state"),
      PATH: "/usr/bin:/bin",
      AGENT_BUS_AUTO_SETUP: "1",
      AGENT_BUS_RELEASE_API_URL: srv.baseUrl,
      AGENT_BUS_RELEASE_PUBLIC_KEY_PEM: srv.publicKeyPEM,
    };

    const pre = detectState({ env, cwd: work });
    assert.equal(pre.state, "incompatible_binary");
    assert.equal(pre.config.hasSlack, true);
    assert.equal(pre.config.hasCustomRoutes, true);

    const logs = [];
    const res = await ensureReady({ env, cwd: work, log: (line) => logs.push(line) });
    assert.equal(res.ok, true);
    assert.equal(res.alreadyReady, false);
    assert.equal(res.performedSetup, true);
    assert.equal(res.binaryUpgradedOnly, true);
    assert.equal(res.mode, "slack");
    assert.match(res.readyMessage, /agent-bus is ready and connected/);
    assert.match(res.readyMessage, /mode=slack/);
    assert.equal(existsSync(setupCalledMarker), false, "agent-bus setup must NOT be invoked on Slack binary upgrade");
    assert.equal(
      readFileSync(cfgPath, "utf8"),
      originalConfig,
      "existing Slack config.json must remain byte-for-byte untouched",
    );
  } finally {
    await srv.close();
  }
});

test("detectState catches dead-PID service.json, exposes fallbackReason and lastError, and detects Antigravity harness wiring", () => {
  const sandbox = mkTemp("ab-detect-smart-");
  const ws = join(sandbox, "ws");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  mkdirSync(ws, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  writeFakeBin(binDir, "agent-bus", { version: "2.16.0", wire_version: "1.4.0" });
  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({
      root: stateRoot,
      routes: ["nats"],
      adapters: { nats: { type: "nats", servers: ["tls://127.0.0.1:4222"] } },
    }),
    "utf8",
  );

  // Obtain a guaranteed-dead positive PID by spawning an immediate-exit child.
  const shortChild = spawnSync(process.execPath, ["-e", ""]);
  const deadPid =
    Number.isInteger(shortChild.pid) && shortChild.pid > 0 && !isPidAlive(shortChild.pid)
      ? shortChild.pid
      : 99999999;
  assert.equal(isPidAlive(deadPid), false);
  assert.equal(isPidAlive(process.pid), true);

  writeFileSync(
    join(stateRoot, "service.json"),
    JSON.stringify({
      running: true,
      healthy: true,
      draining: false,
      pid: deadPid,
      nats_url: "tls://127.0.0.1:4222",
      last_error: "address already in use on port 4222",
    }),
    "utf8",
  );
  writeFileSync(
    join(stateRoot, "onboarding.json"),
    JSON.stringify({
      mode: "local",
      version: "2.16.0",
      fallback_reason: "port 4222 occupied by standalone nats-server",
    }),
    "utf8",
  );

  // Install Antigravity with an empty mcp_config.json (unconfigured).
  const agDir = join(home, ".gemini", "antigravity");
  mkdirSync(agDir, { recursive: true });
  const agMcpPath = join(agDir, "mcp_config.json");
  writeFileSync(agMcpPath, JSON.stringify({ mcpServers: {} }, null, 2), "utf8");

  const env = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };

  const staleRes = detectState({ env, cwd: ws });
  assert.equal(staleRes.state, "service_stopped");
  assert.equal(staleRes.ready, false);
  assert.equal(staleRes.service.healthy, false);
  assert.equal(staleRes.service.running, false);
  assert.equal(staleRes.service.stalePid, deadPid);
  assert.equal(staleRes.service.lastError, "address already in use on port 4222");
  assert.equal(staleRes.onboarding.fallbackReason, "port 4222 occupied by standalone nats-server");
  assert.equal(staleRes.harnesses.antigravity.installed, true);
  assert.equal(staleRes.harnesses.antigravity.configured, false);
  assert.equal(staleRes.harnesses.antigravity.configPath, agMcpPath);
  assert.deepEqual(staleRes.unconfiguredHarnesses, ["antigravity"]);

  // Live PID in service.json + wired Antigravity mcp_config.json -> healthy & configured!
  writeFileSync(
    join(stateRoot, "service.json"),
    JSON.stringify({
      running: true,
      healthy: true,
      draining: false,
      pid: process.pid,
      nats_url: "tls://127.0.0.1:4222",
    }),
    "utf8",
  );
  writeFileSync(
    agMcpPath,
    JSON.stringify({ mcpServers: { "agent-bus": { command: "agent-bus", args: ["mcp"] } } }, null, 2),
    "utf8",
  );

  const liveRes = detectState({ env, cwd: ws });
  assert.equal(liveRes.state, "ready");
  assert.equal(liveRes.ready, true);
  assert.equal(liveRes.service.healthy, true);
  assert.equal(liveRes.service.running, true);
  assert.equal(liveRes.service.stalePid, null);
  assert.equal(liveRes.harnesses.antigravity.installed, true);
  assert.equal(liveRes.harnesses.antigravity.configured, true);
  assert.deepEqual(liveRes.unconfiguredHarnesses, []);

  // Also verify Antigravity counts as configured via ~/.gemini/config/plugins/agent-bus/scripts/mcp-launch.mjs.
  writeFileSync(agMcpPath, JSON.stringify({ mcpServers: {} }, null, 2), "utf8");
  assert.equal(detectHarnesses(env).antigravity.configured, false);
  const geminiLaunchDir = join(home, ".gemini", "config", "plugins", "agent-bus", "scripts");
  mkdirSync(geminiLaunchDir, { recursive: true });
  writeFileSync(join(geminiLaunchDir, "mcp-launch.mjs"), "// launcher\n", "utf8");
  assert.equal(detectHarnesses(env).antigravity.configured, true);
});

test("hooks/session-start.mjs emits fallback note and unconfigured harness tip while keeping ready banner intact", async () => {
  const sandbox = mkTemp("ab-session-hints-");
  const ws = join(sandbox, "ws");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  const agDir = join(home, ".gemini", "antigravity");
  mkdirSync(ws, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });
  mkdirSync(agDir, { recursive: true });

  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({ agent: "agent-hints", root: stateRoot, routes: ["local"] }),
    "utf8",
  );
  writeFileSync(
    join(stateRoot, "onboarding.json"),
    JSON.stringify({
      mode: "local",
      version: "2.16.0",
      fallback_reason: "port 4222 already in use",
    }),
    "utf8",
  );
  const agMcpPath = join(agDir, "mcp_config.json");
  writeFileSync(agMcpPath, JSON.stringify({ mcpServers: {} }, null, 2), "utf8");

  const fakeBin = join(binDir, "agent-bus");
  writeFileSync(
    fakeBin,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"2.16.0","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "status" ]; then echo '{"routes":["local"],"mailbox":"agent-hints"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[]'; exit 0; fi
if [ "$1" = "update" ] && [ "$2" = "status" ]; then echo '{"update_available":false}'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBin, 0o755);

  const env = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const hookPath = resolve("plugins/agent-bus/hooks/session-start.mjs");

  const plain = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env, encoding: "utf8" });
  assert.match(plain.stdout, /agent-bus is ready and connected/);
  assert.match(
    plain.stdout,
    /\[agent-bus\] Note: previous setup fell back to local mode \(port 4222 already in use\)\. Run \/bus-setup or agent-bus doctor to repair\./,
  );
  assert.match(
    plain.stdout,
    /\[agent-bus\] Tip: agent-bus is not yet wired into: antigravity \(see \/bus-setup for one-line MCP config\)\./,
  );

  const ag = await execFileAsync(process.execPath, [hookPath, "--antigravity"], { cwd: ws, env, encoding: "utf8" });
  const parsed = JSON.parse(ag.stdout);
  assert.equal("decision" in parsed, false);
  const agMsg = parsed?.injectSteps?.[0]?.systemMessage?.systemMessage || "";
  assert.match(agMsg, /agent-bus is ready and connected/);
  assert.match(agMsg, /previous setup fell back to local mode \(port 4222 already in use\)/);
  assert.match(agMsg, /not yet wired into: antigravity/);

  // Once wired and fallback cleared, hints disappear while ready banner stays intact.
  writeFileSync(
    agMcpPath,
    JSON.stringify({ mcpServers: { "agent-bus": { command: "agent-bus", args: ["mcp"] } } }, null, 2),
    "utf8",
  );
  writeFileSync(
    join(stateRoot, "onboarding.json"),
    JSON.stringify({ mode: "local", version: "2.16.0" }),
    "utf8",
  );
  const clean = await execFileAsync(process.execPath, [hookPath], { cwd: ws, env, encoding: "utf8" });
  assert.match(clean.stdout, /agent-bus is ready and connected/);
  assert.doesNotMatch(clean.stdout, /previous setup fell back/);
  assert.doesNotMatch(clean.stdout, /not yet wired into/);
});

test("Antigravity thin plugin ships root plugin.json, strict SessionStart injectSteps protojson, and GUI-PATH-safe hooks.json & mcp_config.json", async () => {
  const pluginDir = resolve("plugins/agent-bus");

  // 1. Root plugin.json must exist alongside .antigravity-plugin/plugin.json and be included in vendor.json output.
  const rootManifestPath = join(pluginDir, "plugin.json");
  assert.equal(existsSync(rootManifestPath), true, "plugins/agent-bus/plugin.json must exist for ~/.gemini/config/plugins/agent-bus");
  const rootManifest = JSON.parse(readFileSync(rootManifestPath, "utf8"));
  assert.equal(rootManifest.name, "agent-bus");
  assert.equal(rootManifest.version, MIN_BINARY_VERSION);
  assert.ok(Array.isArray(rootManifest.suggestedPrompts) && rootManifest.suggestedPrompts.length >= 1);
  const allowedRootFields = new Set([
    "name",
    "displayName",
    "version",
    "description",
    "author",
    "homepage",
    "repository",
    "logo",
    "suggestedPrompts",
    "disabled",
  ]);
  for (const key of Object.keys(rootManifest)) {
    assert.ok(allowedRootFields.has(key), `unexpected top-level field ${key} in root plugin.json`);
  }
  const vendorCfg = JSON.parse(readFileSync(join(pluginDir, "vendor.json"), "utf8"));
  assert.ok(
    Array.isArray(vendorCfg.output) && vendorCfg.output.includes("plugin.json"),
    "plugins/agent-bus/vendor.json must include plugin.json in output",
  );

  // 2. session-start.mjs --antigravity must emit strict Antigravity protojson:
  //    { injectSteps: [{ systemMessage: { systemMessage: "..." } }] } (and NOT top-level decision/systemMessage).
  const sandbox = mkTemp("ab-ag-gui-path-");
  const ws = join(sandbox, "ws");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  const pluginStubDir = join(home, ".gemini", "config", "plugins", "agent-bus");
  mkdirSync(ws, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });
  mkdirSync(join(pluginStubDir, "scripts"), { recursive: true });

  // Place a symlink to the real node binary inside $HOME/.local/bin so stripped macOS GUI PATH (/usr/bin:/bin)
  // does NOT contain node, forcing hooks.json and mcp_config.json to resolve node without relying on inherited PATH.
  const nodeWrapper = join(binDir, "node");
  writeFileSync(nodeWrapper, `#!/bin/sh\nexec "${process.execPath}" "$@"\n`, "utf8");
  chmodSync(nodeWrapper, 0o755);

  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({ agent: "agent-ag-gui", root: stateRoot, routes: ["local"] }),
    "utf8",
  );
  const fakeBus = join(binDir, "agent-bus");
  writeFileSync(
    fakeBus,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"${MIN_BINARY_VERSION}","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "status" ]; then echo '{"routes":["local"],"mailbox":"agent-ag-gui"}'; exit 0; fi
if [ "$1" = "inbox" ]; then echo '[]'; exit 0; fi
if [ "$1" = "update" ] && [ "$2" = "status" ]; then echo '{"update_available":false}'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBus, 0o755);

  // Strip PATH to macOS GUI default (where node in /opt/homebrew/bin or ~/.local/bin is absent).
  const guiEnv = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin:/usr/sbin:/sbin",
  };

  // Run hooks.json SessionStart command verbatim under /bin/sh with minimal GUI PATH!
  const hooksJson = JSON.parse(readFileSync(join(pluginDir, "hooks.json"), "utf8"));
  const ssCmd = hooksJson?.["agent-bus-onboarding"]?.SessionStart?.[0]?.command;
  assert.ok(ssCmd && !ssCmd.startsWith("node "), `hooks.json must not invoke bare node under GUI PATH: ${ssCmd}`);
  const hookRun = await execFileAsync("/bin/sh", ["-c", ssCmd], {
    cwd: pluginDir,
    env: guiEnv,
    encoding: "utf8",
  });
  const hookPayload = JSON.parse(hookRun.stdout);
  assert.equal("decision" in hookPayload, false, `SessionStart must not emit legacy decision key: ${hookRun.stdout}`);
  assert.equal("systemMessage" in hookPayload, false, `SessionStart must not emit top-level systemMessage: ${hookRun.stdout}`);
  assert.ok(Array.isArray(hookPayload.injectSteps) && hookPayload.injectSteps.length === 1, `expected injectSteps[0]: ${hookRun.stdout}`);
  const injectedMsg = hookPayload.injectSteps[0]?.systemMessage?.systemMessage;
  assert.equal(typeof injectedMsg, "string");
  assert.match(injectedMsg, /agent-bus is ready and connected/);

  // Run mcp_config.json verbatim under minimal GUI PATH!
  writeFileSync(
    join(pluginStubDir, "scripts", "mcp-launch.mjs"),
    `process.stdout.write("LAUNCHED:" + ${JSON.stringify(pluginStubDir)} + "\\n");\n`,
    "utf8",
  );
  const mcpCfg = JSON.parse(readFileSync(join(pluginDir, "mcp_config.json"), "utf8"));
  const srv = mcpCfg?.mcpServers?.["agent-bus"];
  assert.equal(srv?.command, "/bin/sh", "mcp_config.json must use /bin/sh wrapper so macOS GUI PATH resolves node");
  const mcpRun = await execFileAsync(srv.command, srv.args, {
    cwd: ws,
    env: guiEnv,
    encoding: "utf8",
  });
  assert.equal(mcpRun.stdout.trim(), `LAUNCHED:${pluginStubDir}`);
});

test("Antigravity hooks/pre-compact.mjs emits strict injectSteps protojson and honors stdin workspace cwd", async () => {
  const sandbox = mkTemp("ab-ag-precompact-");
  const pluginCwd = join(sandbox, "plugin-dir");
  const realWorkspace = join(sandbox, "real-workspace");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  const cwdLog = join(sandbox, "probe-cwds.log");
  mkdirSync(pluginCwd, { recursive: true });
  mkdirSync(realWorkspace, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({ agent: "agent-precompact", root: stateRoot, routes: ["local"] }),
    "utf8",
  );
  const fakeBus = join(binDir, "agent-bus");
  writeFileSync(
    fakeBus,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"${MIN_BINARY_VERSION}","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "inbox" ]; then
  pwd >> "${cwdLog}"
  if [ "$TEST_EMPTY" = "1" ]; then
    echo '[]'
  else
    echo '[{"id":"q1","needs":"answer","handled":false}]'
  fi
  exit 0
fi
if [ "$1" = "records" ] && [ "$2" = "list" ]; then
  pwd >> "${cwdLog}"
  if [ "$TEST_EMPTY" = "1" ]; then
    echo '[]'
  else
    echo '[{"id":"r1","status":"claimed"}]'
  fi
  exit 0
fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBus, 0o755);

  const env = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const hookPath = resolve("plugins/agent-bus/hooks/pre-compact.mjs");

  // 1. Non-empty reminder must emit strict injectSteps protojson (no legacy decision/systemMessage keys)
  //    and run probes in stdin.cwd rather than pluginCwd.
  const activeRun = spawnSync(process.execPath, [hookPath, "--antigravity"], {
    cwd: pluginCwd,
    env,
    input: JSON.stringify({ cwd: realWorkspace, workspacePaths: [realWorkspace] }),
    encoding: "utf8",
  });
  assert.equal(activeRun.status, 0, activeRun.stderr);
  const activePayload = JSON.parse(activeRun.stdout);
  assert.equal("decision" in activePayload, false, `pre-compact must not emit legacy decision key: ${activeRun.stdout}`);
  assert.equal("systemMessage" in activePayload, false, `pre-compact must not emit top-level systemMessage: ${activeRun.stdout}`);
  const msg = activePayload?.injectSteps?.[0]?.systemMessage?.systemMessage || "";
  assert.match(msg, /1 open question\(s\)/);
  assert.match(msg, /1 claimed record lease\(s\)/);

  const recordedCwds = readFileSync(cwdLog, "utf8").trim().split("\n").filter(Boolean);
  assert.ok(recordedCwds.length >= 2, `expected probe cwds recorded, got ${recordedCwds}`);
  for (const recorded of recordedCwds) {
    assert.ok(
      recorded.endsWith("/real-workspace"),
      `expected pre-compact probe to run in stdin workspace cwd, got ${recorded}`,
    );
  }

  // 2. Empty state must emit {} (strict protojson empty object, no decision key).
  const emptyRun = spawnSync(process.execPath, [hookPath, "--antigravity"], {
    cwd: pluginCwd,
    env: { ...env, TEST_EMPTY: "1" },
    input: JSON.stringify({ workspacePaths: [realWorkspace] }),
    encoding: "utf8",
  });
  assert.equal(emptyRun.status, 0, emptyRun.stderr);
  const emptyPayload = JSON.parse(emptyRun.stdout);
  assert.deepEqual(emptyPayload, {});
});

test("Antigravity hooks/session-start.mjs honors stdin cwd and workspacePaths over plugin directory cwd", async () => {
  const sandbox = mkTemp("ab-ag-ss-cwd-");
  const pluginCwd = join(sandbox, "plugin-dir");
  const realWorkspace = join(sandbox, "real-workspace");
  const home = join(sandbox, "home");
  const binDir = join(home, ".local", "bin");
  const cfgDir = join(home, ".config", "agent-bus");
  const stateRoot = join(home, ".local", "state", "agent-bus");
  const cwdLog = join(sandbox, "ss-cwds.log");
  mkdirSync(pluginCwd, { recursive: true });
  mkdirSync(realWorkspace, { recursive: true });
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });

  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({ agent: "agent-ss-cwd", root: stateRoot, routes: ["local"] }),
    "utf8",
  );
  const fakeBus = join(binDir, "agent-bus");
  writeFileSync(
    fakeBus,
    `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"${MIN_BINARY_VERSION}","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "status" ]; then echo '{"routes":["local"],"mailbox":"agent-ss-cwd"}'; exit 0; fi
if [ "$1" = "inbox" ]; then pwd >> "${cwdLog}"; echo '[]'; exit 0; fi
if [ "$1" = "update" ] && [ "$2" = "status" ]; then pwd >> "${cwdLog}"; echo '{"update_available":false}'; exit 0; fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBus, 0o755);

  const env = {
    HOME: home,
    XDG_CONFIG_HOME: join(home, ".config"),
    XDG_STATE_HOME: join(home, ".local", "state"),
    PATH: "/usr/bin:/bin",
  };
  const hookPath = resolve("plugins/agent-bus/hooks/session-start.mjs");

  const run = spawnSync(process.execPath, [hookPath, "--antigravity"], {
    cwd: pluginCwd,
    env,
    input: JSON.stringify({ cwd: realWorkspace, workspacePaths: [realWorkspace] }),
    encoding: "utf8",
  });
  assert.equal(run.status, 0, run.stderr);
  const payload = JSON.parse(run.stdout);
  assert.match(payload?.injectSteps?.[0]?.systemMessage?.systemMessage || "", /agent-bus is ready and connected/);

  const recordedCwds = readFileSync(cwdLog, "utf8").trim().split("\n").filter(Boolean);
  assert.ok(recordedCwds.length >= 2, `expected session-start probe cwds recorded, got ${recordedCwds}`);
  for (const recorded of recordedCwds) {
    assert.ok(
      recorded.endsWith("/real-workspace"),
      `expected session-start probe to run in stdin workspace cwd, got ${recorded}`,
    );
  }
});

test("plugins/agent-bus/.mcp.json declares env_vars passthrough for Codex MCP sanitizer", () => {
  const mcpCfg = JSON.parse(readFileSync(resolve("plugins/agent-bus/.mcp.json"), "utf8"));
  const envVars = mcpCfg?.mcpServers?.["agent-bus"]?.env_vars;
  assert.ok(Array.isArray(envVars), "plugins/agent-bus/.mcp.json must declare env_vars array for Codex MCP passthrough");
  for (const requiredVar of [
    "AGENT_BUS_NATS_TOKEN",
    "AGENT_BUS_NATS_USER",
    "AGENT_BUS_NATS_PASS",
    "AGENT_BUS_CA_FILE",
    "AGENT_BUS_CONFIG",
    "AGENT_BUS_ROOT",
    "AGENT_BUS_PROFILE",
    "AGENT_BUS_AGENT",
    "AGENT_BUS_HOST",
    "AGENT_BUS_SESSION_ID",
    "AGENT_BUS_WIRE_CODEC",
    "SLACK_BOT_TOKEN",
  ]) {
    assert.ok(envVars.includes(requiredVar), `expected ${requiredVar} in .mcp.json env_vars`);
  }
});

test("mcp-launch.mjs skips blocking status query when already ready so MCP initialize answers immediately", async () => {
  const sandbox = mkTemp("ab-mcp-fast-launch-");
  const fakeHome = join(sandbox, "home");
  const binDir = join(fakeHome, ".local", "bin");
  const cfgDir = join(fakeHome, ".config", "agent-bus");
  const stateRoot = join(fakeHome, ".local", "state", "agent-bus");
  const work = join(sandbox, "workspace");
  const statusCalledFile = join(sandbox, "status-called.log");
  mkdirSync(binDir, { recursive: true });
  mkdirSync(cfgDir, { recursive: true });
  mkdirSync(stateRoot, { recursive: true });
  mkdirSync(work, { recursive: true });

  // External NATS config marks state=ready immediately without local service.json.
  writeFileSync(
    join(cfgDir, "config.json"),
    JSON.stringify({
      agent: "agent-fast",
      root: stateRoot,
      routes: ["nats"],
      adapters: {
        nats: { type: "nats", server: "tls://broker.example.test:4222" },
      },
    }),
    "utf8",
  );

  // Fake Go binary: --version answers immediately; `status` records invocation and stalls 4s;
  // `mcp` answers JSON-RPC initialize + tools/list immediately.
  const fakeBin = join(binDir, "agent-bus");
  writeFileSync(
    fakeBin,
    `#!/bin/sh
if [ "$1" = "--version" ]; then
  echo '{"version":"${MIN_BINARY_VERSION}","wire_version":"${EXPECTED_WIRE_VERSION}"}'
  exit 0
fi
if [ "$1" = "status" ]; then
  echo "called" >> "${statusCalledFile}"
  sleep 4
  echo '{"routes":["nats"]}'
  exit 0
fi
if [ "$1" = "mcp" ]; then
  exec "${process.execPath}" -e '
    const rl = require("node:readline").createInterface({ input: process.stdin });
    rl.on("line", (line) => {
      if (!line.trim()) return;
      const req = JSON.parse(line);
      if (req.id === undefined || req.id === null) return;
      if (req.method === "initialize") {
        process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { protocolVersion: "2025-03-26", capabilities: { tools: {} }, serverInfo: { name: "agent-bus", version: "${MIN_BINARY_VERSION}" } } }) + "\\n");
      } else if (req.method === "tools/list") {
        process.stdout.write(JSON.stringify({ jsonrpc: "2.0", id: req.id, result: { tools: [{ name: "status" }] } }) + "\\n");
      }
    });
  '
fi
exit 0
`,
    "utf8",
  );
  chmodSync(fakeBin, 0o755);

  const startedAt = Date.now();
  const child = spawn(process.execPath, [resolve("plugins/agent-bus/scripts/mcp-launch.mjs")], {
    cwd: work,
    env: {
      HOME: fakeHome,
      XDG_CONFIG_HOME: join(fakeHome, ".config"),
      XDG_STATE_HOME: join(fakeHome, ".local", "state"),
      PATH: "/usr/bin:/bin",
    },
    stdio: ["pipe", "pipe", "pipe"],
  });

  try {
    const initRes = await mcpCall(child, {
      jsonrpc: "2.0",
      id: 1,
      method: "initialize",
      params: { protocolVersion: "2025-03-26", capabilities: {}, clientInfo: { name: "codex", version: "1.0" } },
    });
    const toolsRes = await mcpCall(child, { jsonrpc: "2.0", id: 2, method: "tools/list", params: {} });
    const elapsedMs = Date.now() - startedAt;

    assert.equal(initRes.result?.serverInfo?.name, "agent-bus");
    assert.deepEqual(
      (toolsRes.result?.tools || []).map((t) => t.name),
      ["status"],
    );
    assert.equal(
      existsSync(statusCalledFile),
      false,
      "mcp-launch.mjs must NOT spawn blocking `agent-bus status --json` before execing live MCP",
    );
    assert.ok(elapsedMs < 2000, `expected fast MCP startup (<2000ms), took ${elapsedMs}ms`);
  } finally {
    child.kill("SIGTERM");
  }
});

test("harness hooks count only personal alerts and requested answers from the bound session", () => {
  const sandbox = mkTemp("ab-hook-alerts-");
  const home = join(sandbox, "home");
  const cwd = join(sandbox, "workspace");
  const config = join(home, ".config", "agent-bus");
  const bin = join(home, ".local", "bin");
  const root = join(home, ".local", "state", "agent-bus");
  const log = join(sandbox, "mailboxes.log");
  for (const dir of [cwd, config, bin, root]) mkdirSync(dir, { recursive: true });
  writeFileSync(join(config, "config.json"), JSON.stringify({ agent: "alpha", root, routes: ["local"] }));
  const asked = { id: "private-question", needs: "answer", mentioned: true, reply_requested: true, responders: ["private-mailbox"] };
  const fyi = { ...asked, id: "notice", reply_requested: false, subject: "private-subject", body: "private-body" };
  const rows = [
    asked, asked, fyi,
    { ...asked, id: "muted", held: true },
    { ...asked, id: "malformed", responders: "private-mailbox" },
    { ...asked, id: "malformed-flag", reply_requested: "true" },
    { ...asked, id: "read", handled: true },
    { ...fyi, id: "bystander", mentioned: false },
    { id: "earlier", needs: "answer" },
    { id: "delivery", needs: "ack" },
    null,
  ];
  writeFileSync(join(bin, "agent-bus"), `#!/bin/sh
if [ "$1" = "--version" ]; then echo '{"version":"${MIN_BINARY_VERSION}","wire_version":"1.4.0"}'; exit 0; fi
if [ "$1" = "status" ]; then echo '{"routes":["local"],"mailbox":"private-mailbox"}'; exit 0; fi
if [ "$1" = "inbox" ]; then
  echo "$AGENT_BUS_ACTOR_KIND $*" >> "$PROBE_LOG"
  if [ "$AGENT_BUS_ACTOR_KIND" = "operator" ]; then
    echo '${JSON.stringify([fyi])}'
  else
    echo '${JSON.stringify(rows)}'
  fi
  exit 0
fi
echo '[]'
`, { mode: 0o755 });
  const probe = "inbox --metadata-only --peek --json";
  for (const hook of ["session-start", "pre-compact"]) {
    const start = hook === "session-start";
    const path = resolve("plugins/agent-bus/hooks", hook + ".mjs");
    for (const kind of ["agent", "operator"]) {
      for (const detail of ["counts", "off"]) {
        writeFileSync(log, "");
        const env = {
          PATH: "/usr/bin:/bin", HOME: home, PROBE_LOG: log,
          AGENT_BUS_ACTOR_KIND: kind, AGENT_BUS_CONTEXT_DETAIL: detail,
        };
        const output = execFileSync(process.execPath, [path], { cwd, env, encoding: "utf8", input: "{}" });
        assert.doesNotMatch(output, /private-(mailbox|subject|body|question)/);
        assert.equal(readFileSync(log, "utf8").trim(), detail === "off" ? "" : `${kind} ${probe}`);
        if (detail === "off") {
          assert.doesNotMatch(output, /actionable|personal mention|open question/);
        } else if (kind === "operator") {
          assert.match(output, /1 personal mention\b/);
          assert.doesNotMatch(output, /actionable|open question/);
        } else {
          assert.match(output, /2 personal mentions/);
          assert.match(output, start ? /3 actionable/ : /2 open question/);
        }
      }
    }
  }
});
