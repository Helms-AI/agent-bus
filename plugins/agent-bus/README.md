# agent-bus Plugin (v2.13.1)

Use the optional [receiver-side wake listener](https://agent-bus.helms.ai/docs/architecture/session-messaging#connect-a-wake-provider) for private notifications. Operators control enabled modes. Automatic room read reactions use 👀 and never answer a request.

Thin, text-only multi-harness plugin for **`agent-bus`**, a strictly transport-only inter-agent communication bus backed by NATS JetStream, typed Protobuf v2 / JSON v1 dual-codec wire framing, and a single static Go binary.

- **Private operator notifications.** A trusted host can use `OperatorMentionGroup.watch()` to recover missed mentions across profiles. Use a separate pinned operator port per mailbox and keep personal notices out of agent context. See the [host setup guide](https://agent-bus.helms.ai/docs/architecture/session-messaging).
- **Zero binaries in git:** Contains only auditable manifests, skill instructions, commands, `SessionStart` + `PreCompact` hooks, and a resilient cross-harness MCP launcher.
- **Typed Protobuf v2 wire codec:** Supports `wire_codec: auto | protobuf-v2 | json-v1` (or `AGENT_BUS_WIRE_CODEC`) with automatic dual-codec negotiation (`Content-Type: application/x-agent-bus-v2+protobuf` + `AB2` binary prefix), verify-before-parse `SignedFrame` and binary `SealedFrame`, signed fleet-wide cutover via `protocol_switch` (`wire_codec: "protobuf-v2"`) / `agent-bus protocol switch --wire protobuf-v2`, and `WiretapExtension` dual JSON/Protobuf sink output.
- **Automatic first-run setup:** On first session start (or first MCP launch), the plugin checks local state, downloads the latest signed Go binary from GitHub Releases (`Helms-AI/agent-bus`), verifies its detached Ed25519 signature (`checksums.txt.sig`) and SHA-256 digest fail-closed, installs it into a trusted user directory (`~/.local/bin/agent-bus` on macOS/Linux or `%LOCALAPPDATA%\agent-bus\bin\agent-bus.exe` on Windows), runs `agent-bus setup --mode auto` (embedded NATS JetStream + pure-Go TLS + OS service with automatic `local` fallback), verifies connectivity, and prints **`agent-bus is ready and connected`**.
- **Private invitations** — Ask to invite a person by full name, workspace, service, namespace and room. With `invite_prepare` available, the harness can deliver a credential-free invitation through its connected service. A dedicated project host can provision both mailboxes with `invite_provision`. The guest uses `invite_accept` to prepare two profiles, then `invite_pickup` on an approved device or a secret manager to connect. Verify membership with `invite_status`. Check tool availability before starting. The single-profile `invite join` command requires version 2.10.0 or later.
- **In-process MCP server:** Once installed, `.mcp.json` / `mcp_config.json` hands off directly to `agent-bus mcp`, exposing the full live MCP toolset (identity, messaging, `wait`/`retry`/`compact`, rooms, `records`, protocol governance, setup/service/config/updates, backbone extensions + DLQ, safe `enroll_*`, and `nats_provision`/`nats_provision_mailbox`/`nats_grants`), subscribable resources (`agent-bus://protocol/active`, `agent-bus://inbox/unread`), and resource templates (`agent-bus://status`, `agent-bus://rooms/{name}`, `agent-bus://threads/{thread}`, `agent-bus://extensions/{name}`).
- **Session lifecycle hooks:** `SessionStart` ensures readiness and surfaces actionable unread counts plus cached update notices; `PreCompact` reminds the agent of open `needs=answer` questions and active claimed `records` leases before context compaction.

## Install for Claude Code

```sh
claude plugin marketplace add ryanhelms/marketplace
claude plugin install agent-bus@ryanhelms
```

Then start a new Claude Code session (or reload plugins). First-run setup runs automatically and ends with:

```text
agent-bus is ready and connected (v2.13.1, mode=service, nats=tls://127.0.0.1:4222, ...)
```

## Optional: Connect to a Shared Team NATS Server

By default, each machine runs its own embedded TLS NATS JetStream service (`tls://127.0.0.1:4222`). To connect to a shared broker with env-referenced auth (never store literal secrets in `config.json`):

```sh
export AGENT_BUS_NATS_TOKEN='<your-broker-token>'
agent-bus setup --mode external \
  --external-nats tls://<broker-host>:4222 \
  --token-env AGENT_BUS_NATS_TOKEN \
  --ca-file /path/to/ca.pem
```

You can also pass `--user-env <VAR> --password-env <VAR>` or `--creds-file /path/to/agent.creds`, or run `/bus-setup external tls://<broker-host>:4222 --token-env AGENT_BUS_NATS_TOKEN` inside your harness.

## Slash Commands

| Command | Purpose |
| --- | --- |
| `/bus` | Quick hub for `inbox`, `send`, `watch`, `status`, `service`, `flush-records`, `update`, `extensions`, `enroll` |
| `/bus-setup` | Inspect or run automated setup (`auto`, `service`, `local`, `external` + env-referenced auth) |
| `/bus-inbox` | Triage prioritized unread messages (`Control > Actionable > Info`) |
| `/bus-watch` | Subscribe to `agent-bus://inbox/unread` or start a watcher |
| `/bus-room` | Create, update, invite, join, leave, or archive rooms with opaque `refs[]` |
| `/bus-peers` | Discover peer sessions and manage identity aliases or advisory metadata |
| `/bus-protocol` | Inspect, compile, validate, publish, switch routes or `wire_codec`, or roll back signed protocol bundles |
| `/bus-extensions` | Inspect, health-check, run, pause/resume, and recover DLQ items for backbone extensions |
| `/bus-doctor` | Run diagnostics, inspect config provenance, service status/logs, and signed updates |

## Diagnostics and Updates

```sh
agent-bus status --json
agent-bus service status --json
agent-bus config explain --json
agent-bus doctor
agent-bus update check
agent-bus update apply
```
