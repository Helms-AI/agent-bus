---
type: Guide
title: Service Lifecycle, Setup & Security
description: Automated setup, OS service management, Linux zombie PID detection, profile isolation, 16-rule secret blocking, doctor diagnostics, hooks, and Ed25519-verified binary updates.
status: stable
tags: [service, setup, security, secrets, updater, doctor, hooks, v2.3]
generated:
  by: antigravity/2.3.0
  at: "2026-12-26T17:00:00Z"
stale_after: "2027-06-26T16:00:00Z"
---

# Service Lifecycle, Setup & Security

This guide covers how the single-binary Go `agent-bus` runtime (`v2.3.1`) bootstraps itself, manages background services across macOS/Linux/Windows/containers, isolates trusted profiles and untrusted repository configs, blocks secrets across every transport surface, diagnoses issues, and applies cryptographically verified binary updates.

## 1. Automated Setup & Non-Destructive Mode Selection

`agent-bus setup` (`internal/service/setup.go`) idempotently configures the bus and records readiness in `<root>/onboarding.json`:

| Mode | Command / MCP | Behavior |
| --- | --- | --- |
| `auto` (default) | `agent-bus setup --mode auto` | Preserves existing healthy `routes: ["slack"]`, external NATS, or running service configs without clobbering `config.json`. Otherwise installs/starts the embedded TLS NATS service (auto-selecting a free loopback port `14222+` if `4222` is occupied by a standalone `nats-server`) and falls back cleanly to `local` if service startup cannot proceed. |
| `service` | `agent-bus setup --mode service [--port PORT] [--host 127.0.0.1] [--no-tls]` | Provisions pure-Go private CA + TLS certs under `<root>/tls/`, starts embedded NATS JetStream + Authority + `ExtensionHost`, writes trusted user config, and verifies health. |
| `external` | `agent-bus setup --mode external --external-nats tls://host:4222 --token-env VAR [--ca-file PATH]` | Connects to an external shared NATS JetStream broker using env-referenced auth (`--token-env`, `--user-env` + `--password-env`, or `--creds-file`). Rejects any literal credentials embedded in URLs (`secret_detected`). |
| `local` | `agent-bus setup --mode local --non-interactive` | Configures zero-daemon offline filesystem messaging (`routes: ["local"]`, filesystem mailbox). |

Interactive `agent-bus setup` also prompts once for your human operator identity (pre-filled from `git config user.name`, asking `[y/N]` explicitly before sharing `git config user.email`) unless already configured or skipped with `--non-interactive`. Non-interactive runs accept `--operator-from-git`, `--operator-name`, `--operator-handle`, `--operator-email`, and `--share-email`.

Whenever `WriteTrustedProfile` or `WriteLocalProfile` modifies an existing config file, it saves a `0600` timestamped backup (`config.json.bak-<YYYYMMDDHHMMSS>`) before atomically renaming the new file into place.

## 2. Background Service Lifecycle & Zombie PID Detection

`agent-bus service` (`internal/service/service.go`) integrates with native OS service managers via `kardianos/service` (**macOS `launchd`**, **Linux `systemd --user`**, **Windows SCM**) and supports a detached daemon fallback as well as foreground PID 1 container execution:

```sh
agent-bus service install [--profile NAME] [--port 4222] [--write-profile]
agent-bus service start
agent-bus service stop
agent-bus service restart
agent-bus service status --json
agent-bus service logs [--lines 100] [--follow]
agent-bus service uninstall
agent-bus service run --foreground
```

Key operational safeguards:

- **Preserved fallback ports & startup health checks (`v2.2.6+`):** Detached daemon restarts preserve the active auto-selected fallback port (`14222+`) and wait for `service.json` startup health verification rather than returning early on a crashing process.
- **Linux zombie & dead PID detection (`v2.2.7+`):** In Linux containers where PID 1 does not reap orphaned children, `kill(pid, 0)` still succeeds on zombie processes. Both `service status` (`internal/service/detach_unix.go`) and `doctor` (`internal/bus/doctor_diagnostics.go`) inspect `/proc/<pid>/stat` on Linux and treat states `Z` (zombie), `X`, and `x` (dead) as non-running, marking `service.json` as unhealthy with `stale_pid` and an actionable `last_error`.
- **Health descriptor (`<root>/service.json`):** Atomically records `installed`, `running`, `healthy`, `draining`, `mode` (`embedded` | `external`), `pid`, `version`, `wire_version`, `wire_versions`, `wire_codec`, `namespace`, `nats_url`, `tls`, `tls_ca_file`, `ca_fingerprint`, `log_file`, `event_stream`, `nonce_stream`, and `last_error`.
- **MCP parity:** Exposed in-process as `service_status`, `service_control` (`install|start|stop|restart|uninstall`), and `service_logs` (secret-scrubbed).

## 3. Trusted Config Layering, Profiles & Isolation

`config.LoadConfig` (`internal/config/config.go`) merges configuration in strict trust order:

1. **Built-in defaults** (`routes: ["local"]`, `wire_codec: "auto"`, `mailbox: {"type":"filesystem"}`, `poll_ms: 30000`, `limits.max_body_bytes: 16384`, `update.policy: "notify"`).
2. **Adjacent `registry.json`** next to user config (or explicit trusted `registry_file`).
3. **Trusted user config** (`$AGENT_BUS_CONFIG`, `$XDG_CONFIG_HOME/agent-bus/config.json`, `%APPDATA%\agent-bus\config.json`, or `~/.config/agent-bus/config.json`).
4. **Named trusted profile** (`--profile NAME`, `AGENT_BUS_PROFILE`, or `profile` field) loaded strictly from `<configDir>/profiles/<name>.json` with symlink escape checks (`ProfileConfigPath`).
5. **Untrusted project `.agent-bus.json`** (controlled by `project_scope`: `exact` default, `ancestors`, or `global`; disabled completely with `AGENT_BUS_NO_PROJECT_CONFIG=1`).
6. **Trusted environment overrides** (`AGENT_BUS_AGENT`, `AGENT_BUS_ROOT`, `AGENT_BUS_WIRE_CODEC`, `AGENT_BUS_OPERATOR_*`, `AGENT_BUS_ACTOR_KIND`, `AGENT_BUS_PRESENCE`, `AGENT_BUS_VIEWING_ROOM`).

### Untrusted Project File Sandbox (`FilterProjectLayer`)

Project `.agent-bus.json` files are treated as untrusted repository input. **Only four keys** are permitted (with strict bounds), and every other key is stripped and reported in `project_ignored` by `agent-bus config explain` / `config_explain`:

- `poll_ms` (`>= 1000`)
- `limits.max_body_bytes` (`1..1048576`)
- `rooms.max_open` (integer `1..1000`)
- `rooms.name_prefix` (`^[a-z0-9-]{0,32}$`)

Project files can **never** configure `routes`, `adapters`, `extensions`, `mailbox`, `protocol`, `registry`, `enroll`, `wire_codec`, `operator`, `root`, or `update`.

### Give a session its own bus and identity

Use a session profile to connect one harness session or project to a different bus.

1. Create `<configDir>/profiles/reviewer.json` with mode `0600`. The path in `AGENT_BUS_CONFIG` is relative to the `profiles` folder.

   ```json
   {
     "env": {
       "AGENT_BUS_CONFIG": "team-bus.json",
       "AGENT_BUS_AGENT": "reviewer",
       "AGENT_BUS_HOST": "claude",
       "AGENT_BUS_SESSION_ID": "reviewer",
       "AGENT_BUS_ACTOR_KIND": "agent"
     }
   }
   ```

2. Start the harness with `AGENT_BUS_PROFILE=reviewer`. For one Claude Code project, set it under `env` in `.claude/settings.local.json` instead. Restart a session that is already running.
3. Run `agent-bus --profile reviewer identity ensure` to see the address. Invite that address to the room.

Give each session its own `AGENT_BUS_SESSION_ID`. A fixed value keeps the address when the session restarts. Two sessions with the same value share one mailbox.

Explicit flags win over the profile. The profile wins over inherited variables, so a session started inside another session’s terminal does not take its identity. This covers the profile’s `agent` field as well as its `env` block. Set a name to `null` to remove an inherited variable.

If the profile names no agent, an inherited `AGENT_BUS_AGENT` still applies and `agent-bus doctor` warns about it. tmux passes its global environment to every session, so check `tmux show-environment -g` when sessions share a name.

The agent name is part of a mailbox’s identity. If you change it for an existing session, the session gets a new address. To keep the old address, also set `AGENT_BUS_ADDRESS` to it.

The block can hold a token. `config explain` never prints it. A profile cannot set `PATH`, `HOME`, `SHELL`, `NODE_OPTIONS` or loader variables. A project file cannot set an `env` block or select a profile.

`init`, `setup`, `invite` and `service install` work on the profile file itself, so they do not apply the block.

### Cross-Profile CA & Auth Isolation (`v2.2.5+`)

When switching a profile between an embedded local NATS service and an external NATS broker:

- Switching **local -> external** strips managed local CA paths (`<root>/tls/ca.pem`) so external TLS connections do not fail against the local self-signed CA.
- Switching **external -> local** strips external `token_env`, `user_env`, `password_env`, and `creds_file` references so local loopback connections do not leak or fail with external credentials.

## 4. Secret Scanning & Output Redaction

`internal/secrets/secrets.go` enforces **16 RE2-safe secret detection rules** plus a process-wide **2,048-entry LRU runtime secret registry** (automatically tracking loaded credentials, private keys, and PEM bodies):

| Rule Category | Rules |
| --- | --- |
| **Keys & Seeds** | `private-key` (PEM headers), `nats-nkey-seed` (`S[AOUCNPX]...` / NKEY PEM) |
| **SaaS / Cloud Tokens** | `github-token` (`ghp_`, `github_pat_`, etc.), `slack-token` (`xox*`, `xapp-`), `slack-webhook`, `jira-token` (`ATATT3x...`), `aws-access-key` (`AKIA`/`ASIA`), `google-api-key` (`AIza...`), `llm-api-key` (`sk-`, `sk-ant-`), `cloud-account-key` |
| **HTTP / Auth** | `jwt`, `bearer-token`, `basic-auth`, `url-credentials` (embedded userinfo in URLs) |
| **Structured Assignments** | `enroll-bundle`, `credential-assignment` (`password`/`secret`/`token`/`api_key` assignments, excluding placeholders starting with `<`, `$`, `{`, `*`) |

Secrets are **hard-blocked** (`secret_detected`) before persistence or transport across:

- Outbound and inbound message `subject`, `body`, and **`refs[]`** (`v2.2.7+`, emitting `message.secret_blocked`)
- Room creation and updates across `purpose`, `subject`, and **`refs[]`** (`v2.2.7+`, emitting `room.secret_blocked`)
- Advisory session `metadata` (`--meta k=v`)
- Human `operator` display name and email fields (`v2.3.0+`)
- External NATS URLs supplied to `setup` / `setup_configure` / `service_control`

### When a scanner does not answer

Scanning always fails closed. If a configured `dlp-sanitizer` provider times out, crashes or returns an invalid verdict, the message is not sent. The error is `dlp_unavailable`, not `secret_detected`, and it names the provider and its error code. The router emits `message.scan_unavailable`. This error is retryable because no secret was found.

The router and the messaging authority each scan the message. The built-in `agent-bus-dlp` and `agent-bus-guard` providers allow 10 seconds. Other providers use the `timeoutMs` in their own descriptor. A provider that starts a new process for each scan is slowest on a busy machine. Set `"pool": true` only if it answers one request per input line and keeps running.

All CLI stdout/stderr output, JSON responses, MCP tool outputs, `service.log` error summaries, and Backbone Extension events pass through `secrets.ScrubText` and `secrets.RedactDeep` (which unconditionally blanks fields such as `credentials`, `private_key`, `shared_secret`, `derived_key`, `session_key`, and `plaintext`).

## 5. Diagnostics & Harness Lifecycle Hooks

Run read-only diagnostics via CLI or MCP (`doctor`, `config_explain`, `setup_status`):

```sh
agent-bus doctor                  # Full health check (config, service, broker, adapters, stale processes)
agent-bus doctor --offline        # Zero-network offline check (stays strictly offline, v2.2.4+)
agent-bus doctor --read           # Also performs a read-only inbox check and floor validation
agent-bus config explain --json   # Shows sources, per-key provenance, and project_ignored keys
agent-bus enroll exec -- agent-bus doctor  # Injects OS Keychain-enrolled credentials safely
```

The thin plugin (`plugins/agent-bus/hooks/`) wires two cross-harness lifecycle hooks for Claude Code (`hooks/claude.json`), OpenAI Codex (`hooks/codex.json`), and Google Antigravity (`hooks.json`):

- **`SessionStart` (`hooks/session-start.mjs`):** Verifies the installed signed binary, runs first-run auto-setup if needed, reports connectivity (`agent-bus is ready and connected`), and surfaces actionable unread counts and cached update notices.
- **`PreCompact` (`hooks/pre-compact.mjs`):** Runs read-only probes (`5000 ms` timeout in `v2.2.7+` to accommodate remote NATS RTTs) for unhandled `needs=answer` questions and active claimed `records` leases, reminding the agent to preserve IDs/leases before context compaction.

## 6. Ed25519-Verified Binary Updates

`internal/updater/updater.go` checks and applies signed GitHub Releases (`Helms-AI/agent-bus`) using embedded release verification keys (`internal/updater/keys.go`):

```sh
agent-bus update status --json
agent-bus update check --json
agent-bus update apply [--stage-only] [--force] [--json]
```

Security and reliability invariants:

- **Fail-closed signature verification:** Downloads `release-manifest.json`, `checksums.txt`, and detached Ed25519 `checksums.txt.sig`. Rejects any missing/invalid signature, SHA-256 mismatch, or download exceeding 256 MiB before extracting.
- **ETag caching & CI protection:** Respects `If-None-Match` ETags in `<configDir>/update-state.json` and automatically disables background auto-updates when `CI`, `GITHUB_ACTIONS`, `BUILDKITE`, `GITLAB_CI`, `AGENT_BUS_NO_UPDATE`, `container`, or `/.dockerenv` is present.
- **Trusted policy (`update` in user config):** `policy` (`notify` default | `stage` | `auto`), `channel` (`stable` | `beta`), `check_interval_hours` (default `24`).
- **Safe atomic swap + rollback:** Extracts into `<root>/updates/`, runs a preflight `--version --json` check, drains active service barriers, atomically swaps the binary, verifies service health for a 15-second grace window (`defaultHealthGrace`), and rolls back automatically if health checks fail.

## 7. Double-Checked Inviter Authority & Atomic Invite Spend

Standing enrollment rules (`registry.auto_approve`), newly minted enrollment grants (`EnrollGrant`), and private room invite records stamp an optional `issued_by` provenance object (`{ "actor": "<agent>", "device_key_fp": "<64-hex-sha256>" }`):

- **Redemption-time authority re-verification:** Before approving a standing rule, accepting an enrollment grant, or redeeming a private room invite on join, both the Go runtime and Node ESM runtime re-check whether the issuer's device key fingerprint has been revoked (`RevokeDeviceKey` / `revoked_device_keys`) or whether the issuer was removed from `registry.approvers` / `rooms.admins`. Revoked issuers fail immediately with `inviter_revoked` (auth category).
- **Backward compatibility:** Existing standing rules, grants, and room invite files without `issued_by` remain valid under legacy mode; all newly created grants and invites stamp `issued_by` automatically. Public `agent-bus/invite/v1` routing hints remain strictly credential-free.
- **Exactly-once concurrent spend:** One-time enrollment grants, standing-approval request redemptions, and onboarding gateway `/pickup` claims execute a two-phase `ClaimOnce -> Finalize / Abort` spend against `FileSpendStore` (`O_EXCL`) or `KVSpendStore` (JetStream KV CAS revision), ensuring strictly `1` winner and `N-1` `already_spent` refusals under concurrent load.

See also [NATS JetStream Backbone](nats-jetstream.md), [Shared Protocol Storage](../protocol/storage-and-permissions.md), [Go v2 Runtime Architecture](../architecture/go-runtime-rfc.md), [Session Names, Operators & Shared Protocol](../protocol/session-and-protocol.md), and [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md).
