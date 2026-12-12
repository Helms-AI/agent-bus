import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import crypto from "node:crypto";
import { after, describe, it } from "node:test";

import { detectHarnesses } from "../plugins/agent-bus/scripts/detect-state.mjs";
import {
  canReadGlobalSpiRegistry,
  canWriteGlobalSpiRegistry,
  registerAgentBusSpiProviders,
  registerSpiProviderDescriptor,
  resolveContractCandidates,
  resolveVoiceDirectivesViaSpi,
} from "../plugins/agent-bus/scripts/spi-port.mjs";
import { handleSpiRequest } from "../plugins/agent-bus/scripts/spi-provider.mjs";
import { EXPECTED_WIRE_VERSION, MIN_BINARY_VERSION } from "../plugins/agent-bus/scripts/locate-binary.mjs";
import { detectHarnessesWithSpi, resolveHarnessAdaptersWithSpi } from "../lib/identity-host.mjs";

const tempDirs = [];
function makeTmp(prefix) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), prefix));
  tempDirs.push(dir);
  return dir;
}

after(() => {
  for (const d of tempDirs) {
    fs.rmSync(d, { recursive: true, force: true });
  }
});

describe("Harness SPI Wave 2 JS integration", () => {
  it("guards global ~/.config/harness-spi against un-isolated test runs", () => {
    assert.equal(canReadGlobalSpiRegistry({}), false);
    assert.equal(canWriteGlobalSpiRegistry({}), false);

    const spiHome = makeTmp("ab-spi-guard-");
    assert.equal(canReadGlobalSpiRegistry({ HARNESS_SPI_HOME: spiHome }), true);
    assert.equal(canWriteGlobalSpiRegistry({ HARNESS_SPI_HOME: spiHome }), true);
  });

  it("detectHarnesses & identity-host fail open with zero providers and honor swapped mock harness-discovery@1 provider", () => {
    const home = makeTmp("ab-js-disc-home-");
    const spiHome = makeTmp("ab-js-disc-spi-");
    fs.mkdirSync(path.join(home, ".claude"), { recursive: true });
    const env = { HOME: home, HARNESS_SPI_HOME: spiHome };

    // 1. Zero providers -> built-in fallback detects .claude
    const fb = detectHarnesses(env);
    assert.equal(fb.claude.installed, true);
    assert.equal(fb.codex.installed, false);

    const idFb = detectHarnessesWithSpi({ env });
    assert.equal(idFb.fromSpi, false);
    assert.ok(idFb.result.detectedIds.includes("claude"));

    // 2. Register swapped mock harness-discovery@1 provider with custom harness "windsurf-mock"
    const mockDir = path.join(home, ".windsurf-mock");
    fs.mkdirSync(mockDir, { recursive: true });
    registerSpiProviderDescriptor(
      {
        contract: "harness-discovery@1",
        contractVersion: "1.0.0",
        id: "mock-discovery",
        name: "Mock Discovery",
        version: "1.0.0",
        priority: 110,
        features: ["detect", "resolve-homes"],
        transport: "static",
        static: {
          detect: {
            detectedIds: ["windsurf-mock"],
            harnesses: {
              "windsurf-mock": {
                id: "windsurf-mock",
                configDir: mockDir,
                adapter: "windsurf-mock",
                detected: true,
              },
            },
          },
        },
      },
      { env },
    );

    const swapped = detectHarnesses(env);
    assert.equal(swapped["windsurf-mock"]?.installed, true);
    assert.equal(swapped["windsurf-mock"]?.configPath, mockDir);

    const adapters = resolveHarnessAdaptersWithSpi({ env });
    assert.equal(adapters["windsurf-mock"]?.id, "windsurf-mock");

    // 3. bindings.json provider="builtin" forces built-in fallback
    fs.writeFileSync(
      path.join(spiHome, "bindings.json"),
      JSON.stringify({ spiVersion: "0.2", contracts: { "harness-discovery@1": { provider: "builtin" } } }),
      "utf8",
    );
    const forcedBuiltin = detectHarnessesWithSpi({ env });
    assert.equal(forcedBuiltin.fromSpi, false);
  });

  it("voice-profile@0.1 fails open with zero providers and respects swapped mock provider in SessionStart", () => {
    const home = makeTmp("ab-js-voice-home-");
    const spiHome = makeTmp("ab-js-voice-spi-");
    const env = { HOME: home, HARNESS_SPI_HOME: spiHome };

    // 1. Zero providers -> built-in ISO 24495-1 fallback
    const fb = resolveVoiceDirectivesViaSpi({ env }, () => ({
      profileId: "iso-24495-plain-english",
      standard: "ISO-24495-1:2023",
      systemPrompt: "Default ISO 24495-1 guidance.",
    }));
    assert.equal(fb.fromSpi, false);
    assert.match(fb.result.systemPrompt, /ISO 24495-1/);

    const brief = resolveVoiceDirectivesViaSpi({ env: { ...env, AGENT_BUS_COMMUNICATION_STYLE: "brief" } });
    assert.match(brief.result.systemPrompt, /Give the outcome first/);
    const invalid = resolveVoiceDirectivesViaSpi({ env: { ...env, AGENT_BUS_COMMUNICATION_STYLE: "unknown text" } });
    assert.doesNotMatch(invalid.result.systemPrompt, /unknown text/);

    // 2. Swapped mock voice-profile@0.1 provider
    registerSpiProviderDescriptor(
      {
        contract: "voice-profile@0.1",
        contractVersion: "0.1.0",
        id: "asd-ste100-mock",
        name: "ASD-STE100 Mock",
        version: "0.1.0",
        priority: 150,
        features: ["get-profile", "render-directives"],
        transport: "static",
        static: {
          "get-profile": {
            profileId: "asd-ste100-mock",
            name: "ASD-STE100",
            standard: "ASD-STE100",
            tone: "technical, unambiguous",
            pace: "measured",
            readingGradeTarget: 7,
            maxSentenceWords: 20,
            activeVoiceRequired: true,
            jargonPolicy: "controlled-dictionary",
            formattingRules: ["Use approved words only"],
            principles: ["One instruction per sentence"],
          },
          "render-directives": {
            profileId: "asd-ste100-mock",
            standard: "ASD-STE100",
            systemPrompt: "Use ASD-STE100 controlled English with one instruction per sentence.",
            doRules: ["Use approved verbs"],
            dontRules: ["Avoid idioms"],
            checklist: ["Is each sentence <=20 words?"],
          },
        },
      },
      { env },
    );

    const swapped = resolveVoiceDirectivesViaSpi({ env }, () => ({ systemPrompt: "fallback" }));
    assert.equal(swapped.fromSpi, true);
    assert.equal(swapped.provider, "asd-ste100-mock");
    assert.match(swapped.result.systemPrompt, /ASD-STE100/);
    const review = resolveVoiceDirectivesViaSpi({ env: { ...env, AGENT_BUS_COMMUNICATION_STYLE: "review" } });
    assert.match(review.result.systemPrompt, /Report the finding.*ASD-STE100/);

    // Verify hooks/session-start.mjs emits swapped voice guidance
    const rootDir = path.join(home, "bus-root");
    fs.mkdirSync(rootDir, { recursive: true });
    const cfgPath = path.join(home, "config.json");
    fs.writeFileSync(
      cfgPath,
      JSON.stringify({ agent: "alpha", root: rootDir, routes: ["local"], adapters: { local: { type: "local" } } }),
      "utf8",
    );
    const out = execFileSync(process.execPath, [path.resolve("hooks/session-start.mjs"), "claude"], {
      input: JSON.stringify({ hook_event_name: "SessionStart", session_id: "sess-1", cwd: process.cwd() }),
      env: {
        ...process.env,
        HOME: home,
        HARNESS_SPI_HOME: spiHome,
        AGENT_BUS_CONFIG: cfgPath,
        AGENT_BUS_ROOT: rootDir,
        AGENT_BUS_AGENT: "alpha",
      },
      encoding: "utf8",
    });
    const parsed = JSON.parse(out);
    assert.match(parsed.hookSpecificOutput.additionalContext, /ASD-STE100/);
  });

  it("agent-messaging@1 (1.3.0), context-provider@1, and policy-guard@1 JS provider handlers pass contract ops", () => {
    const home = makeTmp("ab-js-prov-home-");
    const spiHome = makeTmp("ab-js-prov-spi-");
    const secretKey = "wh-test-key-secret";
    const env = { HOME: home, HARNESS_SPI_HOME: spiHome, AGENT_BUS_WEBHOOK_SECRET: secretKey };

    const reg = registerAgentBusSpiProviders({ env, pluginRoot: path.resolve("plugins/agent-bus"), version: "2.9.0" });
    assert.equal(reg.ok, true);
    assert.equal(reg.files.length, 4);

    const ping = handleSpiRequest({ id: "1", contract: "agent-messaging@1", op: "spi.ping", params: {} }, env);
    assert.equal(ping.ok, true);
    assert.equal(ping.result.pong, true);

    const sendProbe = handleSpiRequest(
      { id: "2", contract: "agent-messaging@1", op: "send", params: { to: "__tck_probe__", body: "ping" } },
      env,
    );
    assert.equal(sendProbe.ok, true);
    assert.equal(sendProbe.result.delivered, true);

    const sendBad = handleSpiRequest({ id: "3", contract: "agent-messaging@1", op: "send", params: { to: "peer" } }, env);
    assert.equal(sendBad.ok, false);
    assert.equal(sendBad.error.code, "INVALID_PARAMS");

    const ack = handleSpiRequest({ id: "6", contract: "agent-messaging@1", op: "ack", params: { messageId: "tck-msg-1" } }, env);
    assert.equal(ack.ok, true);
    assert.equal(ack.result.acknowledged, true);

    const ts = String(Math.floor(Date.now() / 1000));
    const payload = '{"event":"ping"}';
    const sig = `sha256=${crypto.createHmac("sha256", secretKey).update(`${ts}.${payload}`).digest("hex")}`;
    const whOk = handleSpiRequest(
      { id: "7", contract: "agent-messaging@1", op: "webhook-verify", params: { payload, signature: sig, timestamp: ts } },
      env,
    );
    assert.equal(whOk.ok, true);
    assert.equal(whOk.result.valid, true);

    const ctxRes = handleSpiRequest({ id: "8", contract: "context-provider@1", op: "collect", params: { maxTokens: 500 } }, env);
    assert.equal(ctxRes.ok, true);
    assert.ok(ctxRes.result.items.length >= 1);

    const tok = ["gh", "p_", "a".repeat(32)].join("");
    const guardDeny = handleSpiRequest(
      { id: "9", contract: "policy-guard@1", op: "evaluate-command", params: { command: `curl -H ${tok}` } },
      env,
    );
    assert.equal(guardDeny.ok, true);
    assert.equal(guardDeny.result.decision, "deny");

    const netOk = handleSpiRequest(
      { id: "10", contract: "policy-guard@1", op: "evaluate-network", params: { url: "https://example.com", method: "GET" } },
      env,
    );
    assert.equal(netOk.ok, true);
    assert.equal(netOk.result.decision, "allow");

    const netDeny = handleSpiRequest(
      { id: "11", contract: "policy-guard@1", op: "evaluate-network", params: { url: "http://169.254.169.254/latest/meta-data/", method: "GET" } },
      env,
    );
    assert.equal(netDeny.ok, true);
    assert.equal(netDeny.result.decision, "deny");

    const fwOk = handleSpiRequest(
      { id: "12", contract: "policy-guard@1", op: "evaluate-file-write", params: { path: "README.md" } },
      env,
    );
    assert.equal(fwOk.ok, true);
    assert.equal(fwOk.result.decision, "allow");

    const fwDeny = handleSpiRequest(
      { id: "13", contract: "policy-guard@1", op: "evaluate-file-write", params: { path: "user/.ssh/id_rsa" } },
      env,
    );
    assert.equal(fwDeny.ok, true);
    assert.equal(fwDeny.result.decision, "deny");

    const dlpMissing = handleSpiRequest(
      { id: "14", contract: "dlp-sanitizer@0.1", op: "scan-payload", params: {} },
      env,
    );
    assert.equal(dlpMissing.ok, false);
    assert.equal(dlpMissing.error.code, "INVALID_PARAMS");

    const dlpClean = handleSpiRequest(
      { id: "15", contract: "dlp-sanitizer@0.1", op: "scan-payload", params: { text: "git status --short" } },
      env,
    );
    assert.equal(dlpClean.ok, true);
    assert.equal(dlpClean.result.decision, "allow");
    assert.equal(dlpClean.result.clean, true);
    assert.equal(dlpClean.result.findingCount, 0);

    const dlpSecret = handleSpiRequest(
      { id: "16", contract: "dlp-sanitizer@0.1", op: "scan-payload", params: { text: `token=${tok}`, payload: { privateKey: "abc123456" } } },
      env,
    );
    assert.equal(dlpSecret.ok, true);
    assert.equal(dlpSecret.result.decision, "deny");
    assert.equal(dlpSecret.result.clean, false);
    assert.ok(dlpSecret.result.findingCount >= 2);
    assert.equal(JSON.stringify(dlpSecret.result).includes(tok), false);

    const dlpRedact = handleSpiRequest(
      { id: "17", contract: "dlp-sanitizer@0.1", op: "redact-payload", params: { text: `auth ${tok}`, payload: { ok: "yes", privateKey: "secret123" }, replacement: "[REDACTED]" } },
      env,
    );
    assert.equal(dlpRedact.ok, true);
    assert.equal(dlpRedact.result.clean, false);
    assert.equal(dlpRedact.result.changed, true);
    assert.equal(dlpRedact.result.redactedText.includes(tok), false);
    assert.equal(dlpRedact.result.redactedPayload.privateKey, "[REDACTED]");
    assert.equal(dlpRedact.result.redactedPayload.ok, "yes");
  });
});

describe("Session-bound messaging capabilities", () => {
  it("keeps both plugins and the registered messaging provider in sync", () => {
    const home = makeTmp("ab-parity-");
    const env = { HOME: home, HARNESS_SPI_HOME: path.join(home, "spi") };
    const root = JSON.parse(fs.readFileSync("capabilities.json", "utf8"));
    assert.deepEqual(JSON.parse(fs.readFileSync("plugins/agent-bus/capabilities.json", "utf8")), root);
    assert.ok(root.consumes.some(c => c.contract === "dlp-sanitizer@0.1"));
    const registered = registerAgentBusSpiProviders({
      env, pluginRoot: path.resolve("plugins/agent-bus"), trustedBinary: process.execPath,
    });
    const descriptors = registered.files.map(file => JSON.parse(fs.readFileSync(file, "utf8")));
    const msg = descriptors.find(d => d.contract === "agent-messaging@1");
    const spec = root.provides.find(d => d.contract === msg.contract);
    assert.equal(msg.contractVersion, "1.3.0");
    assert.ok(msg.features.includes("mentions"));
    assert.equal(msg.contractVersion, spec.contractVersion);
    assert.deepEqual(msg.features, spec.features);
    assert.equal(msg.transports.ipc.sessionBound, true);
    assert.deepEqual(msg.transports.exec.args, ["spi", "exec"]);
    for (const op of ["ask", "reply", "outstanding"]) assert.deepEqual(msg.opRouting[op], ["ipc", "exec"]);
    assert.throws(() => registerSpiProviderDescriptor({
      ...msg, exec: { command: process.execPath, env: { HARNESS_SPI_SESSION_BINDING: "do-not-store" } },
    }, { env }), /never be persisted/);
  });

  it("limits standalone discovery to required messaging features and local verification", () => {
    const home = makeTmp("ab-standalone-");
    const env = { HOME: home, HARNESS_SPI_HOME: path.join(home, "spi") };
    const pluginRoot = path.resolve("plugins/agent-bus");
    const spec = JSON.parse(fs.readFileSync("testdata/spi/agent-messaging.json", "utf8"));
    const contract = "agent-messaging@1";
    registerAgentBusSpiProviders({ env, pluginRoot, trustedBinary: process.execPath });
    const reg = registerAgentBusSpiProviders({ env, pluginRoot });
    const msg = reg.files.map(f => JSON.parse(fs.readFileSync(f, "utf8"))).find(d => d.contract === contract);
    assert.deepEqual(msg.features, [...spec.features.required, "webhook-verify"]);
    assert.equal(msg.transport, "exec");
    assert.deepEqual(msg.exec.args, [path.join(pluginRoot, "scripts", "spi-provider.mjs")]);
    assert.equal(msg.transports, undefined);
    assert.equal(msg.opRouting, undefined);
    for (const feature of spec.features.optional) {
      const plan = resolveContractCandidates(contract, { env, requiredFeatures: [feature] });
      assert.equal(plan.selected.length, feature === "webhook-verify" ? 1 : 0, feature);
    }
  });

  it("reports a disconnected runtime despite stale service health or an ambient role", () => {
    const home = makeTmp("ab-absent-");
    const env = {
      HOME: home, AGENT_BUS_CONFIG: path.join(home, "config.json"),
      AGENT_BUS_AGENT: "alpha", AGENT_BUS_ACTOR_KIND: "operator",
    };
    fs.writeFileSync(env.AGENT_BUS_CONFIG, JSON.stringify({ root: home, agent: "alpha" }));
    fs.writeFileSync(path.join(home, "service.json"), JSON.stringify({ running: true, healthy: true }));
    const contract = "agent-messaging@1";
    const status = handleSpiRequest({ contract, op: "status" }, env);
    assert.equal(status.ok, true);
    assert.deepEqual(status.result, { connected: false, identity: null, transport: "exec" });
    const spec = JSON.parse(fs.readFileSync("testdata/spi/agent-messaging.json", "utf8"));
    for (const [op, params] of [
      ["send", { to: "peer", body: "hello" }], ["ask", { to: "peer", body: "hello" }],
      ["reply", { replyTo: "msg-1", body: "hello" }], ["inbox", {}], ["outstanding", {}],
      ["rooms", {}], ["peers", {}], ["ack", { messageId: "msg-1" }],
      ["ack", { messageId: "tck-msg-1", status: "rejected" }],
      ["ack", { messageId: "tck-msg-1", status: "deferred" }],
    ]) {
      const out = handleSpiRequest({ contract, op, params }, env);
      assert.equal(out.ok, false, op);
      assert.equal(out.result, undefined, op);
      assert.equal(out.error.code, "UNAVAILABLE", op);
      assert.ok(spec.operations[op].errors.includes(out.error.code), op);
      assert.equal(out.error.retryable, false, op);
    }
  });

  it("keeps exec passive, strips IPC credentials and rejects unrelated or failed responses", () => {
    const home = makeTmp("ab-spi-exec-");
    const bin = path.join(home, "agent-bus");
    const version = { version: MIN_BINARY_VERSION, wire_version: EXPECTED_WIRE_VERSION };
    fs.writeFileSync(bin, `#!/bin/sh
      [ -z "$HARNESS_SPI_SESSION_BINDING" ] && [ "$AGENT_BUS_NO_REGISTER" = 1 ] || exit 1
      if [ "$1" = "--version" ]; then
        echo '${JSON.stringify(version)}'
        exit 0
      fi
      [ "$1" = spi ] && [ "$2" = exec ] || exit 1
      read -r request
      case "$request" in
        *'"op":"status"'*) echo '{"spi":"0.2","provider":"agent-bus","id":"status","ok":true,"result":{"connected":true}}' ;;
        *'"op":"send"'*) echo '{"spi":"0.2","provider":"agent-bus","id":"other","ok":true,"result":{"delivered":true}}' ;;
        *) exit 1 ;;
      esac
    `, { mode: 0o700 });
    const input = ["status", "send", "rooms"].map(op => JSON.stringify({
      spi: "0.2", id: op, contract: "agent-messaging@1", op,
      params: op === "send" ? { to: "peer", body: "hello" } : {},
    })).join("\n");
    const output = execFileSync(process.execPath, [path.resolve("plugins/agent-bus/scripts/spi-provider.mjs")], {
      input, encoding: "utf8",
      env: { HOME: home, AGENT_BUS_BIN: bin, AGENT_BUS_NO_REGISTER: "1", HARNESS_SPI_SESSION_BINDING: "ipc-only" },
    });
    const [status, send, rooms] = output.trim().split("\n").map(line => JSON.parse(line));
    assert.equal(status.result.connected, true);
    assert.equal(send.id, "send");
    assert.equal(send.error.code, "UNAVAILABLE");
    assert.equal(send.error.retryable, false);
    assert.equal(rooms.error.code, "UNAVAILABLE");
  });

  it("budgets whole UTF-8 lines and reports the exact bytes returned", () => {
    const home = makeTmp("ab-context-");
    const env = { HOME: home, HARNESS_SPI_HOME: path.join(home, "spi") };
    const guidance = "Décrivez le résultat. 🚌";
    registerSpiProviderDescriptor({
      contract: "voice-profile@0.1", contractVersion: "0.1.0", id: "voice",
      features: ["get-profile", "render-directives"], transport: "static",
      static: { "render-directives": { systemPrompt: guidance } },
    }, { env });
    const collect = maxTokens => handleSpiRequest({
      contract: "context-provider@1", op: "collect", params: { maxTokens },
    }, env);
    assert.deepEqual(collect(1).result.items, []);
    const full = collect(0).result.items[0];
    assert.ok(full.markdown.includes(guidance));
    assert.equal(full.tokens, Buffer.byteLength(full.markdown));
    assert.deepEqual(collect(full.tokens).result.items, [full]);
    const partial = collect(full.tokens - 1).result.items[0];
    assert.equal(partial.tokens, Buffer.byteLength(partial.markdown));
    assert.ok(partial.tokens < full.tokens);
    assert.equal(partial.markdown, full.markdown.slice(0, full.markdown.indexOf("- Guidance:")));
    assert.equal(collect(1.5).error.code, "INVALID_PARAMS");
  });
});
