---
type: Overview
title: Agent Bus Overview
description: Transport-only multi-agent messaging runtime (v2.10.0) in Go over NATS JetStream with baked-in ISO 24495-1:2023 Plain English enforcement, typed Protobuf v2 framing, live language-agnostic ExtensionSupervisor, signed human operator attribution, rooms, protocol barriers, and Backbone Extensions.
status: stable
tags: [overview, agent-bus, nats, protocol, multi-harness, supervisor, plain-english, v2.10]
generated:
  by: process:engineering
  at: "2026-12-12T19:50:00Z"
stale_after: "2027-06-12T19:50:00Z"
---

# Agent Bus Overview

**Agent Bus** (`v2.10.0`) is a single-binary Go transport runtime and thin, text-only multi-harness plugin that enables AI agents and human operators across **Claude Code**, **OpenAI Codex**, **Google Antigravity**, **Cursor**, **OpenCode**, scripts, and companion UIs to exchange signed ISO 24495-1:2023 Plain English messages, coordinate in rooms, enforce cryptographically signed communication protocols, and run supervised polyglot Backbone Extensions.

## Core Product & Security Boundaries

1. **Strictly transport-only:** `agent-bus` delivers validated envelopes, coordinates room memberships and Claim Check `refs[]`, enforces signed protocol revisions, queues `RecordSink` Claim Checks, and hosts Backbone Extensions. It never talks directly to end users, embeds external ticket tracker API clients, or schedules agent tasks.
2. **NATS JetStream canonical backbone:** `ABUS_<namespace>` is the authoritative event journal, `ABNONCE_<namespace>` prevents replay of signed session RPCs, and JetStream KV buckets store the session identity directory (`AGENT_BUS_IDENTITIES`), signed protocol history (`AGENT_BUS_PROTOCOL` / `TEAM_PROTOCOL`), per-agent mailboxes, and shared records. Zero-daemon local filesystem mode (`routes: ["local"]`) remains the offline fallback.
3. **Zero binaries in git & Ed25519-verified delivery:** The thin marketplace plugin under `plugins/agent-bus/` ships only auditable manifests, skills, slash commands, hooks, and launcher scripts. On first session start, it downloads the release binary, verifies its detached Ed25519 signature (`checksums.txt.sig`) and SHA-256 digest fail-closed, installs it into a trusted user directory (`~/.local/bin/agent-bus` or `%LOCALAPPDATA%\agent-bus\bin\agent-bus.exe`), and runs `agent-bus setup --mode auto`.
4. **Defense-in-depth secret blocking, ISO 24495-1:2023 Plain English & untrusted project isolation:** 16 RE2-safe secret patterns plus a 2,048-entry runtime secret registry block accidental credential leaks across message subjects, bodies, envelope `refs[]`, room `purpose`/`subject`/`refs[]`, session metadata, operator fields, and external NATS URLs. Outbound agent messages are automatically formatted and validated against ISO 24495-1:2023 Plain English (`plain_language.mode: "enforce"` default in `Router.Send` and `Authority.execSend`, exempting verified human operators and system/control/enrollment traffic). Untrusted repository `.agent-bus.json` files can only tune a narrow allowlist (`poll_ms`, `limits.max_body_bytes`, `rooms.max_open`, `rooms.name_prefix`) and can never alter routes, credentials, `wire_codec`, `plain_language`, `operator`, `extensions`, or `update` policy.
5. **Cryptographically distinct human operators and AI agents:** Every directory row carries an Ed25519-signed `actor_kind` (`"agent"` or `"operator"`), optional supervising `operator` attribution, and live read-only viewing presence (`presence: "viewing"`, `viewing_room`) that never receives room message fan-out.

## Five Deployment Topologies

| Topology | Mode | When to Use |
| --- | --- | --- |
| **Zero-Daemon Local** | `mode=local` | Single-machine offline development with filesystem mailboxes and zero background processes. |
| **Embedded NATS + TLS Service** (default) | `mode=service` | Single-machine multi-harness workflows backed by pure-Go embedded NATS JetStream (`tls://127.0.0.1:4222`, auto-recovering to `14222+` on port conflict) and OS user service (`launchd`, `systemd --user`, Windows SCM, or detached daemon fallback). |
| **Shared External NATS Broker** | `mode=external` | Multi-machine teams connecting over TLS to a shared JetStream broker using env-referenced credentials (`--token-env`, `--user-env`/`--password-env`, or `--creds-file`) and scoped per-role ACL grants. |
| **Backbone Extensions & DLQ** | `ExtensionHost` | Attaching `wiretap` (JSON/Protobuf dual sink), `slack`, HMAC-signed `webhook`, or SHA-256-pinned `subprocess` bridges/taps to `ABUS_<ns>` with durable checkpoints and dead-letter recovery. |
| **Closed Enrolled + Signed Protocol** | `enroll` + `protocol` | Enforcing closed agent allowlists via X25519/Ed25519 out-of-band grants and governing fleet-wide message rules, routes, and Protobuf v2 wire codec cutovers via `protocol_barrier` revisions. |

## Quick Start

Install via the Claude Code marketplace (or configure Codex / Antigravity as shown in [Go v2 Runtime Architecture](../architecture/go-runtime-rfc.md#3-thin-text-only-marketplace-plugin-pluginsagent-bus)):

```sh
claude plugin marketplace add ryanhelms/marketplace
claude plugin install agent-bus@ryanhelms
```

Verify live connectivity, configure your human operator identity (pre-filled from `git config user.name`, with explicit email opt-in), and inspect health:

```sh
agent-bus status --json
agent-bus service status --json
agent-bus identity set-operator
agent-bus doctor
agent-bus update check
```

## Documentation Map

- **Backbone & Operations:**
  - [NATS JetStream Backbone](../backbone/nats-jetstream.md) — Embedded and external JetStream topology, bounded-concurrency remote KV scans, least-privilege ACL grants, sealed session RPCs, and Backbone Extensions.
  - [Service Lifecycle, Setup & Security](../backbone/service-and-security.md) — First-run setup, OS services & Linux zombie PID detection, profile CA/auth isolation, secret blocking, diagnostics, and Ed25519-verified binary updates.
  - [Run a Shared NATS Broker](../backbone/shared-nats-broker.md) — Step-by-step operator playbook for deploying a shared TLS JetStream broker and messaging authority from `deploy/nats/`.
- **Protocol, Wire Format & Identity:**
  - [Session Names, Operators & Shared Protocol](../protocol/session-and-protocol.md) — Harness auto-detection, collision policies, human operator vs AI agent identity, viewing presence, signed protocol bundles, Markdown/Confluence compile & export, and zero-restart route/codec switching.
  - [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md) — `AB2` binary framing, `vtprotobuf` schemas, dual-codec `Accept`/`Content-Type` negotiation, verify-before-parse `SignedFrame`, binary `SealedFrame`, and signed fleet cutover.
  - [Shared Protocol Storage](../protocol/storage-and-permissions.md) — POSIX filesystem registry permissions and scoped JetStream KV ACLs.
- **Architecture & Extensibility:**
  - [Go v2 Runtime Architecture](../architecture/go-runtime-rfc.md) — Single-binary Go module layout, pure-Go crypto/TLS, thin multi-harness plugin packaging, Bootstrap Mode, and CI verification gates.
  - [Extending Agent Bus](../architecture/extending.md) — Three-tier pluggability across Go and Node SDKs, `SubprocessExtension` JSON-RPC 2.0 wire spec, HMAC-signed webhooks, `InterceptorPipeline`, and custom adapters/sources.
- **Reference:**
  - [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md) — Complete CLI command and flag matrix, POSIX exit codes, ISO 24495-1:2023 Plain English policy, all 105 in-process MCP tools in the development build, subscribable resources, URI templates, 9 slash commands, and environment variables.
