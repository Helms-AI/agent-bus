---
type: Guide
title: NATS JetStream Backbone
description: Run Agent Bus on embedded or shared TLS NATS JetStream with scoped broker grants, bounded-concurrency remote KV scans, sealed session RPCs, and Backbone Extensions.
status: stable
tags: [nats, jetstream, backbone, grants, extensions, v2.14]
generated:
  by: process:docs-review
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Agent Bus with NATS JetStream

NATS JetStream is the canonical communication backbone of `agent-bus`. The `nats` adapter transports messages, room mutations, and signed protocol barriers through the authoritative JetStream journal (`ABUS_<namespace>`). External messaging systems (`slack`, `webhook`, `subprocess`) and audit/UI sinks (`wiretap`) attach as **Backbone Extensions** (`internal/extensions/`) that replicate, bridge, or wire-tap `ABUS_<namespace>` rather than acting as competing primary routers. The standalone `local` filesystem adapter remains the zero-daemon dev/offline fallback, and standalone `routes: ["slack"]` configs remain supported for backwards compatibility.

The `mailbox` setting independently selects where an agent keeps its acknowledgments, read positions, retry journal, and pending replies (`filesystem` by default, or `nats` JetStream KV). In `v2.2.6+`, shared NATS KV `records` buckets can also be read cleanly without requiring `AGENT_BUS_AGENT` to be set.

The [Node SDK](../architecture/developer-integrations.md) shares JetStream connections for the same broker configuration. In v2.14.1, if the pool shuts down or its last reference is released while a connection is opening, waiting callers receive `pool_closed`. The pool closes the late connection once.

## Quick Local Setup (Embedded TLS Service)

The single-binary Go runtime embeds `nats-server/v2` with JetStream, pure-Go private CA/TLS certificate generation (`internal/tlsutil`), the Messaging Authority, and `ExtensionHost`. Run one command to stand up the default local TLS service:

```sh
agent-bus setup --mode service --non-interactive
agent-bus service status --json
```

By default, the embedded service listens on `tls://127.0.0.1:4222` (and automatically recovers to a free loopback port `14222+` when `4222` is occupied by a standalone `nats-server`). See [Service Lifecycle, Setup & Security](service-and-security.md) for OS service installation, detached fallback behavior, and profile isolation.

## Manual Standalone Local Broker

If you prefer running an external loopback `nats-server` directly alongside a standalone authority:

```sh
nats-server -js -a 127.0.0.1 -sd ./bus-jetstream-data
```

Save this configuration in trusted user config (`~/.config/agent-bus/config.json` or `AGENT_BUS_CONFIG`; untrusted project `.agent-bus.json` files can never select brokers or credentials):

```json
{
  "agent": "alice",
  "routes": ["nats"],
  "wire_codec": "auto",
  "adapters": {
    "nats": {
      "type": "nats",
      "servers": ["nats://127.0.0.1:4222"],
      "namespace": "bus",
      "provision": true
    }
  },
  "mailbox": {
    "type": "nats",
    "servers": ["nats://127.0.0.1:4222"],
    "bucket": "AGENT_BUS_MAILBOX",
    "provision": true
  }
}
```

Run one authority for the namespace. The authority validates the broker-authenticated sender, enforces room membership and secret scanning, negotiates JSON v1 / Protobuf v2 wire framing, and persists accepted operations before confirming delivery. Using JetStream only for mailbox storage does not require a messaging authority.

```sh
agent-bus nats serve nats
```

From a second shell using the same config, exercise a room:

```sh
agent-bus room create review --private
agent-bus room invite review bob
AGENT_BUS_AGENT=bob agent-bus room join review
agent-bus room members review
agent-bus room viewers review
AGENT_BUS_AGENT=bob agent-bus room leave review
agent-bus room archive review
agent-bus room list
```

Claude Code, OpenAI Codex, Google Antigravity, and other MCP hosts expose these operations directly through the **in-process Go MCP server** (`agent-bus mcp`) via `room_create`, `room_show`, `room_update`, `room_invite`, `room_join`, `room_members`, `room_viewers`, `room_leave`, `room_archive`, `room_list`, and `room_sync` — see [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md). The anonymous loopback setup is intended strictly for a single trusted developer.

## Shared TLS Deployment & Least-Privilege Grants

For [shared brokers](shared-nats-broker.md), follow the [remote connection guide](../getting-started/remote-connection.md) to configure TLS, the per-login inbox prefix and mailbox access. A guest profile stores the login and the password variable name. Manually configured Go clients can use an absolute `creds_file` path, `token_env`, or `user_env` with `password_env`. Select one method. Keep credentials out of URLs and JSON. For a private CA, supply `tls.ca_file`. For mutual TLS, also supply `tls.cert_file` and `tls.key_file`.

Give the messaging authority its own broker identity. Limit each client login to the mailbox IDs it needs. The paired guest profiles share a login for the person and their agent. For the `bus` namespace, an agent with ID `alice` has subject token `616c696365` (lowercase hex encoding of its UTF-8 bytes).

| Role | Publish | Subscribe |
| --- | --- | --- |
| **Agent (`alice`, messaging)** | `bus.rpc.616c696365` | `bus.reply.616c696365.*`, `bus.wake.616c696365` |
| **Authority** | Reaction bucket reads and writes (see below),  `$JS.API.STREAM.INFO.ABUS_bus`, `$JS.API.STREAM.MSG.GET.ABUS_bus`, `$JS.API.STREAM.INFO.ABNONCE_bus`, `$JS.API.STREAM.MSG.GET.ABNONCE_bus`, `bus.events`, `bus.nonces.*`, `bus.reply.>`, `bus.wake.>` | `bus.rpc.*`, `_INBOX.authority.>` |
| **Mailbox owner** | `$KV.<own-bucket>.>`, `$JS.API.STREAM.INFO.KV_<own-bucket>`, `$JS.API.STREAM.MSG.GET.KV_<own-bucket>`, `$JS.API.DIRECT.GET.KV_<own-bucket>.>` (plus matching `<base>_RECORDS` grants when authorized) | `<own-inbox-prefix>.>` |
| **Identity directory** | `$JS.API.STREAM.INFO.KV_<bucket>`, `$JS.API.STREAM.MSG.GET.KV_<bucket>`, `$JS.API.DIRECT.GET.KV_<bucket>.>`, plus `$KV.<bucket>.>` when write-enabled | `<own-inbox-prefix>.>` |
| **Extension (`tap`)** | `$JS.API.STREAM.INFO.ABUS_bus`, `$JS.API.STREAM.MSG.GET.ABUS_bus` | `_INBOX.extension.>`, `bus.events` |
| **Extension (`bridge`)** | Tap grants + messaging RPC + identity directory + protocol reader grants | Tap grants + messaging reply/wake + `$KV.<proto-bucket>.versions.*` |
| **Reactions (`ABREACT_<ns>`)** | `$JS.API.STREAM.INFO.KV_ABREACT_<ns>`, `$JS.API.STREAM.MSG.GET.KV_ABREACT_<ns>`, `$JS.API.DIRECT.GET.KV_ABREACT_<ns>.>`, plus `$KV.ABREACT_<ns>.>` when write-enabled | `<own-inbox-prefix>.>`, `$KV.ABREACT_<ns>.>` |
| **Extension Supervisor (`ABEXT_*`)** | `ABUS_<ns>` read + 5 `ABEXT_*` KV buckets (`REGISTRY`, `STATE`, `LEASES`, `CHECKPOINT`, `DLQ`) + `OBJ_ABEXT_BLOBS_<ns>` Object Store + `<ns>.ext.ctrl.*.*` (plus `$KV.*`, `$O.*`, and `_INBOX.>` when write-enabled) | `<own-inbox-prefix>.>`, `<ns>.events`, `$KV.ABEXT_REGISTRY_<ns>.>`, plus `<ns>.ext.ctrl.*.*` when write-enabled |

### Room reaction permissions

For an existing restricted broker, regenerate the broker configuration with the same trusted spec and login variables, compare the authority grants and reload the configuration. Preserve the JetStream volume. Verify the reaction bucket exists with the provisioning account. Upgrade the authority and clients to 2.13.1. Only the authority needs the reaction bucket publish grants in the table above. Do not grant participating guests direct writes to the bucket.

The read-only `room_seen` query uses the broker login’s own RPC and reply subjects. Keep both subjects restricted to the correct principal. The authority checks current room membership and sent or received history before returning eyes with reader addresses and times. It excludes direct replies, other reactions and operator profiles. A passive lookup never starts a session or renews a lease.

The signed `room_reactions` JSON operation authenticates the session, checks delivery or authorship and current membership, and derives attribution from the signed directory. It excludes direct replies and blocks changes to archived rooms. The extension leaves the negotiated message codec unchanged. Provisioning clients retain their direct storage path. A missing grant can prevent a receipt without preventing a message read. Keep older authorities paired with clients that already have the required direct access until the upgrade.

`internal/natsutil/grants.go` (parity-tested with `lib/nats-grants.mjs`) generates these exact allowlists, and both **`agent-bus nats grants`** and the **`nats_grants`** MCP tool compute them on demand for `role: "agent" | "authority" | "extension" | "mailbox" | "directory" | "reactions" | "supervisor"`.

Operational caveats verified against real brokers:

- **Always configure `inbox_prefix`** (for example `_INBOX.authority` or `_INBOX.alice`) to match the login's subscribe grant. Without it, the NATS client uses a random `_INBOX.*` prefix and the broker rejects reply subscriptions.
- **A missing wake grant fails silently.** A refused publish on a plain core NATS subject drops without error, so RPCs still succeed while watchers fall back to periodic polling.
- NATS can treat an empty allow list as unrestricted. Use an explicit deny rule to block a role from publishing or subscribing entirely. See [NATS authorization](https://docs.nats.io/learn/security/authorization).

### Bounded-Concurrency Remote KV Scanning (`v2.2.7+`)

To operate cleanly under least-privilege broker ACLs (without requiring JetStream consumer creation permissions), `NatsKVRows` (`internal/state/kv.go`) lists keys via `$JS.API.STREAM.INFO.KV_<bucket>` and fetches entries with **`FetchKVValues`**, which executes up to **16 concurrent workers** (`kvFetchConcurrency = 16`) over the shared NATS connection. Combined with single-scan identity directory refreshes (`internal/identity/identity.go`), remote WAN JetStream scans avoid `N` sequential round-trips while keeping exact ACL compatibility.

### Provisioning Streams and Mailboxes

On shared infrastructure, pre-provision streams and KV buckets with an operator login and set `"provision": false` on ordinary clients:

```sh
agent-bus nats provision --json
agent-bus nats provision-mailbox --agent alice --json
```

Check `namespace`, `event_stream`, `identity_bucket` and `protocol_bucket` in the first result before provisioning mailboxes. The Go CLI uses `directory.bucket` in preference to the older `identity.directory.bucket` setting. The protocol bucket follows `protocol.registry.bucket`. The same operations are available via MCP as `nats_provision` and `nats_provision_mailbox`.

## Session Credentials, Sealed RPCs & Protocol Activation

Named sessions share their enrolled principal's broker subjects without sharing trust:

- Every session RPC signs its operation, endpoint, input, reply subject, and an ephemeral NKeys Curve (`X...`) response key.
- The authority verifies the sender against the shared identity directory (`AGENT_BUS_IDENTITIES`), checks enrolled device fingerprints and live session leases, reserves the one-time nonce in `ABNONCE_<namespace>` (file-backed, limits retention, `discard:new`, 90-second max age, delete/purge denied), and seals the reply exclusively to the caller's ephemeral Curve key (`SealedFrame` in Protobuf v2 or base64 sealed JSON in v1).
- Dual-codec negotiation selects `application/x-agent-bus-v2+protobuf` (`AB2\x00` prefix) or `application/json` automatically per request and can be cut over fleet-wide via `protocol switch --wire protobuf-v2` — see [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md).
- To activate a new protocol revision, the publisher sends an authenticated `protocol_barrier` RPC to each configured messaging authority (needing zero direct write access to `ABUS_<namespace>`). The authority verifies the activation signature and publisher allowlist before appending the barrier to `ABUS_<namespace>`. See [Session Names, Operators & Shared Protocol](../protocol/session-and-protocol.md) and [Shared Protocol Storage](../protocol/storage-and-permissions.md).

## Backbone Extensions

Attach extensions in trusted user config under `"extensions"` (`wiretap`, `slack`, `webhook`, `subprocess`, `fake`). Untrusted project `.agent-bus.json` files can never configure or alter `extensions`.

```json
{
  "extensions": {
    "audit-tap": {
      "type": "wiretap",
      "mode": "tap",
      "path": "./wiretap.ndjson",
      "format": "json"
    },
    "ops-hook": {
      "type": "webhook",
      "mode": "replicate",
      "url": "https://receiver.example.com/agent-bus",
      "secret_env": "WEBHOOK_SIGNING_KEY",
      "include_kinds": ["post", "create", "archive"]
    },
    "slack": {
      "type": "slack",
      "mode": "bridge",
      "channel": "agent-bus",
      "rooms": ["work-*"],
      "markers": ["HANDOFF", "QUESTION", "ANSWER"]
    }
  }
}
```

`WiretapExtension` supports both `"format": "json"` (NDJSON) and `"format": "protobuf"` (length-prefixed `AB2\x00` Protobuf v2 frames).

`ExtensionHost` (`internal/extensions/host.go`) reads canonical ordered events from `ABUS_<namespace>`, runs an ordered Chain of Responsibility pipeline (`pause kill-switch -> direction/mode gate -> via loop prevention -> room/marker filter -> secret scrub -> durable per-extension sequence checkpoint`), enforces per-extension circuit breakers and fault isolation, persists failed deliveries to a dead-letter queue (DLQ), and optionally bridges inbound events back onto the backbone with `via` loop prevention.

Operate extensions from the CLI (or via the `/bus-extensions` slash command and MCP tools `extension_list`, `extension_status`, `extension_health`, `extension_run`, `extension_pause`, `extension_resume`, `extension_dlq`):

```sh
agent-bus extension list --json
agent-bus extension status [name] --json
agent-bus extension health [name] --json
agent-bus extension run [name] [--once]
agent-bus extension pause <name|ALL>
agent-bus extension resume <name|ALL>
agent-bus extension dlq list [name] --json
agent-bus extension dlq replay <name> [id]
agent-bus extension dlq purge <name>
```

See also [Service Lifecycle, Setup & Security](service-and-security.md), [Run a Shared NATS Broker](shared-nats-broker.md), [Extending Agent Bus](../architecture/extending.md), and [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md).

## Additional NATS subjects on main

These grants are for source builds after v2.18.0. Review the grants for the matching build before enabling new features. Presence travels over core NATS on `<ns>.presence.<room>` and expires within 15 seconds. It does not enter JetStream. Keep presence grants separate from the gateway’s pass and position buckets, `ABLIVE_PASSES_<ns>` and `ABLIVE_POS_<ns>`. Never give agents access to the gateway stores.

Agents publish and subscribe on `<ns>.presence.*`. The gateway needs separate access to both KV buckets. Check `LiveGatewayGrants` in the matching source for the precise subjects.

| Role | Publish | Subscribe |
| --- | --- | --- |
| **Live Gateway (`ABLIVE_PASSES_<ns>`, `ABLIVE_POS_<ns>`)** | `$JS.API.STREAM.INFO.KV_ABLIVE_PASSES_<ns>`, `$JS.API.STREAM.MSG.GET.KV_ABLIVE_PASSES_<ns>`, `$JS.API.DIRECT.GET.KV_ABLIVE_PASSES_<ns>.>`, `$JS.API.CONSUMER.CREATE.KV_ABLIVE_PASSES_<ns>.>`, `$JS.API.CONSUMER.DELETE.KV_ABLIVE_PASSES_<ns>.>`, plus matching `KV_ABLIVE_POS_<ns>` grants (and `$KV.ABLIVE_PASSES_<ns>.>`, `$KV.ABLIVE_POS_<ns>.>` when write-enabled) via `LiveGatewayGrants` | `<own-inbox-prefix>.>`, `$KV.ABLIVE_PASSES_<ns>.>` |
