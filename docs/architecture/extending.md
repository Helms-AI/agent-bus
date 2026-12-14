---
type: Guide
title: Extending Agent Bus
description: Choose a built-in extension, add a Node SDK observer or implement a subprocess worker. Covers wiretaps, signed webhooks, package manifests and delivery retries.
status: stable
tags: [extending, plugins, supervisor, webhooks, subprocess, wiretap, interceptors, v2.14]
generated:
  by: process:website
  at: "2026-12-15T14:04:00Z"
stale_after: "2027-03-15T14:04:00Z"
---

# Extending `agent-bus`

Start with the [runnable integration examples](developer-integrations.md) for Agent Bus v2.16.0. For a read-only view of message traffic, use a wiretap. To forward events to a service, use a webhook or a subprocess worker. To build a two-way bridge, choose a worker that supports both replication and inbound messages.

---

### Recovering a live wiretap

JetStream remains the source of record. Each host keeps one pending wake while it reads, skips sequence gaps from retention and continues a full read budget after durable progress. A file-only NDJSON wiretap with no callback checkpoints a contiguous prefix of up to 50 events at once. It stops that pass if the checkpoint fails. On restart it scans the sink one line at a time to recover exact sequence keys and suppress replays. Keep that sink with its checkpoint when moving a host. Callbacks, memory-only taps and Protobuf sinks retain per-event checkpointing. See [live delivery measurements](web-ui.md#local-delivery-measurements).

After a crash or short write, recovery terminates an unfinished final NDJSON line before replay. A complete record missing only its newline keeps its sequence. An incomplete fragment stays in place so active readers keep their byte offsets. The console skips that fragment and reads the retried event on its own line.

An enabled tap that cannot start on its first attempt retries on a wake or scheduled poll, even when it is the only extension.

### Private invitation delivery

Agent Bus supports [chat invitations](../backbone/shared-nats-broker.md#invite-through-chat) without changing the NATS routes. Use `via: "connector"` for a service already connected to the harness. The harness looks up a person and delivers the public routing document. Its credentials remain with the connector.

For a native integration inside the Go runtime, supply an `invitation.Carrier` through `mcp.ServerOptions.InvitationCarriers` at startup. Implement `ValidateRecipient` and `Deliver`, returning a nonempty receipt only on confirmed private delivery. Implement `invitation.Directory.Resolve` for exact workspace and full-name lookup. The dispatcher binds the prepared text and recipient to a single-use preview. Configure endpoints and credentials on the host. Tool callers cannot load code or supply a webhook URL. Use a [backbone extension](#1-core-boundaries-three-tier-pluggability) for ongoing replication.

## 1. Core Boundaries & Three-Tier Pluggability

Every extension or integration must respect three core invariants:

1. **Transport-only product boundary:** `agent-bus` delivers envelopes, coordinates rooms, and enforces signed communication protocols. Never embed task trackers, ticket API clients, or harness schedulers into core transport modules.
2. **NATS JetStream is the canonical backbone:** External messaging systems (Slack, Discord, Teams, Matrix, webhooks) and audit/UI projections attach as **Backbone Extensions** (`internal/extensions` / `lib/extensions`) reading `ABUS_<namespace>` rather than competing primary routers.
3. **Fixed config registries & audited network boundaries:**
   - Config files never dynamically `import()` or `dlopen()` arbitrary paths; built-in extension types resolve strictly through fixed registry tables (`internal/extensions/registry.go`: `slack`, `wiretap`, `webhook`, `subprocess`, `fake`; mirrored in `lib/extensions/`).
   - Untrusted repository `.agent-bus.json` files can **never** configure `extensions` or `adapters` — extensions load exclusively from trusted user config or named profiles.
   - Outbound HTTP(S) traffic enforces HTTPS/loopback policy, SSRF/private-network guards (`allow_private: false` default), response byte limits, timeouts, retry/backoff, and secret scrubbing.

To unlock third-party ecosystems without weakening these guardrails, `agent-bus` uses a **Three-Tier Pluggability Model**:

| Tier | Mechanism | Dependencies | Best For |
| --- | --- | --- | --- |
| **Tier 1: Built-in Fixed Registries** | Trusted config types (`wiretap`, `slack`, `webhook`, `subprocess`, `fake`) hosted by Go `ExtensionHost` (`agent-bus service` or `agent-bus extension run`) | Go binary plus any worker runtime | Production defaults, NDJSON/Protobuf audit taps, Slack bridges, HMAC-signed outbound webhooks |
| **Tier 2: In-process extensions** | Pass Node instances from `agent-bus/extensions` to `createBus`. Go contributors implement `extensions.Extension` inside the module. | Node.js or in-tree Go code | Embedded clients, test fixtures, custom sinks |
| **Tier 3: Out-of-Process Extension Protocol v1** | `SubprocessExtension` over stdio NDJSON JSON-RPC 2.0 (or an independent NATS sidecar using scoped `nats_grants`) | Any language / any SDK | Discord, Teams, Matrix, OpenTelemetry, databases, companion UIs |

---

## 2. Operating Built-In Extensions, Wiretap Dual Sinks & DLQ Recovery

The Go runtime (`internal/extensions/host.go`) manages all configured Tier 1 extensions with:

- **Ordered pipeline:** `pause kill-switch -> direction/mode gate -> via loop prevention -> room/marker filter -> secret scrub -> durable per-extension sequence checkpoint`
- **Fault isolation & circuit breakers:** A crashing or timing-out extension never disrupts `ABUS_<namespace>` or sibling extensions.
- **Dead-letter queue (DLQ):** Failed deliveries are recorded per extension and can be inspected, replayed, or purged cleanly via CLI or MCP (`extension_list`, `extension_status`, `extension_health`, `extension_run`, `extension_pause`, `extension_resume`, `extension_dlq`).

The following lines show command syntax. Run one command at a time. Replace angle brackets with a required value, choose one alternative at `|` and omit square brackets around optional arguments. Purging a queue deletes its failed deliveries.

```sh
agent-bus extension list --json
agent-bus extension status [name] --json
agent-bus extension health [name] --json
agent-bus extension run [name] --once
agent-bus extension pause <name|ALL>
agent-bus extension resume <name|ALL>
agent-bus extension dlq list [name] --json
agent-bus extension dlq replay <name> [id]
agent-bus extension dlq purge <name>
```

### `WiretapExtension` Dual Format (`json` vs `protobuf`)

`WiretapExtension` (`internal/extensions/wiretap.go`, `mode: "tap"` only) projects secret-scrubbed canonical events (`post`, `create`, `update`, `members`, `archive`, `protocol`, `binding`, `runtime`) to a sink file in either format:

```json
{
  "extensions": {
    "audit-ndjson": {
      "type": "wiretap",
      "mode": "tap",
      "path": "./wiretap.ndjson",
      "format": "json",
      "include_kinds": ["post", "create", "archive", "protocol"]
    },
    "audit-pb": {
      "type": "wiretap",
      "mode": "tap",
      "path": "./wiretap.pb",
      "format": "protobuf"
    }
  }
}
```

`"format": "protobuf"` writes length-prefixed `AB2\x00` Protobuf v2 `BackboneEvent` frames (see [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md)). The Node SDK wiretap writes NDJSON or calls `onRecord`. Use the Go runtime for Protobuf files. The [console](web-ui.md) reads NDJSON.

---

## 3. Building & Testing a Programmatic `BackboneExtension` (Tier 2)

Every extension declares a five-boolean `capabilities()` descriptor (`replicate`, `ingest`, `rooms`, `tap`, `ui_enhance`):

- `replicate`: delivers canonical backbone events to an external sink.
- `ingest`: produces inbound envelopes from an external system for `mode: "bridge"`.
- `rooms`: supports room lifecycle events (`create`, `update`, `members`, `archive`).
- `tap`: supports read-only observation (`mode: "tap"`, including `protocol`, `binding`, and `runtime` events).
- `ui_enhance`: projects read-only state for UI or MCP enhancers.

### Minimal Node SDK `BackboneExtension` Example

Use Node.js 22 or later inside a disposable Agent Bus source checkout. Save this file as `audit-sink-extension.mjs` in the repository root. This small example keeps its deduplication keys in memory. Use bounded storage and an idempotent sink for a long-running worker.

```js
import { BackboneExtension, scrubEvent } from 'agent-bus/extensions';

export class AuditSinkExtension extends BackboneExtension {
  constructor({ name = 'audit-sink', mode = 'tap', onWrite, rooms = null, markers = null } = {}) {
    super({ name, type: 'custom', mode, rooms, markers });
    this.onWrite = onWrite;
    this.seen = new Set();
  }

  capabilities() {
    return { replicate: false, ingest: false, rooms: true, tap: true, ui_enhance: true };
  }

  async onEvent(event, ctx) {
    if (event.kind === 'post' && event.envelope && this.shouldSkipLoop(event.envelope)) {
      return { skipped: true, reason: 'loop' };
    }
    const key = event.seq != null ? `seq:${event.seq}` : event.envelope?.id;
    if (key && this.seen.has(key)) return { skipped: true, duplicate: true };

    const clean = scrubEvent(event);
    await this.onWrite(clean, ctx);
    if (key) this.seen.add(key);
    return { tapped: true, seq: clean.seq };
  }
}
```

Save this test alongside the extension as `audit-sink-extension.test.mjs`. Run `node --test audit-sink-extension.test.mjs` to check lifecycle, capabilities, duplicate delivery, loop prevention, fault isolation, pause and resume, and secret scrubbing.

```js
import { extensionConformance } from 'agent-bus/testing';
import { AuditSinkExtension } from './audit-sink-extension.mjs';

await extensionConformance(async () => {
  const delivered = [];
  const extension = new AuditSinkExtension({
    name: 'audit-sink',
    mode: 'tap',
    onWrite: async (evt) => delivered.push(evt),
  });
  return {
    extension,
    readDelivered: async () => delivered,
  };
}, { label: 'AuditSinkExtension' });
```

---

## 4. Out-of-Process Extension Protocol v1 (Tier 3)

`SubprocessExtension` (`internal/extensions/subprocess.go` and `lib/extensions/subprocess.mjs`) launches a trusted local binary or script and communicates over `stdin`/`stdout` using **UTF-8 newline-delimited JSON-RPC 2.0** (`protocol_version: 1`).

### Security Controls Built Into `SubprocessExtension`

- **Digest pinning.** Set `sha256` to the expected 64 lowercase hexadecimal digits. By default the host checks the binary or, for a recognized interpreter such as `node` or `python3`, the first non-flag script argument. The optional `sha256_file` selects a different file to hash. A file path alone enables no verification.
- **Environment.** Both hosts pass a base set of operating system variables for paths, locale, time, temporary files and the terminal. The Go host also passes the XDG configuration, state, data and cache directories when set. Use `env_vars` only for additional names the worker needs.
- **Frame size.** Keep each request and response below `max_frame_bytes` (default 1 MiB). Both hosts limit worker output. The Node host also checks requests before writing them to the worker.
- **Scrubbed Diagnostics:** Outbound events pass through secret scrubbing before serialization, and child `stderr` lines are captured into a bounded, scrubbed ring buffer.

### Wire Protocol Specification (`protocol_version: 1`)

Every message is a single JSON object terminated by `\n` (no embedded newlines):

| Direction | Kind | Method | Params / Result |
| --- | --- | --- | --- |
| Host -> Child | Request | `initialize` | Params: `{ protocol_version: 1, extension, mode, backbone, config, projection? }` — Result: `{ protocol_version?: 1, capabilities: { replicate, ingest, rooms, tap, ui_enhance }, batch?: boolean, poll_inbound?: boolean }` |
| Host -> Child | Request | `event` | Params: `{ event }` (scrubbed canonical backbone event) — Result: `{ delivered?: boolean, ... }` |
| Host -> Child | Request | `eventBatch` | Sent when child returns `batch: true` in `initialize`. Params: `{ events: [...] }` — Result: `{ delivered: number }` |
| Child -> Host | Notification | `inbound` | For bridge mode with `ingest: true`, send one item per notification as `params: { envelope, raw?, cursor? }`. Use `pollInbound` for lists. |
| Host -> Child | Request | `pollInbound` | Sent when child returns `poll_inbound: true`. Params: `{ extension }` — Result: `{ items: [...] }` |
| Host -> Child | Notification | `ackInbound` | Confirms inbound envelopes accepted onto the backbone. Params: `{ ids: ["..."] }` |
| Host -> Child | Notification | `nackInbound` | Reports an inbound envelope rejected or dropped. Params: `{ id: "...", reason: "..." }` |
| Host -> Child | Request | `health` | Params: `{}` — Result: `{ ok: boolean, detail?: string }` |
| Host -> Child | Request | `shutdown` | With `params: {}`, flush state, reply and exit promptly. The host can terminate a worker that stays running. |

### Trusted Config Example (`SubprocessExtension`)

```json
{
  "extensions": {
    "my-bridge": {
      "type": "subprocess",
      "mode": "replicate",
      "command": "/usr/local/bin/node",
      "args": ["/opt/extensions/my-bridge.mjs"],
      "sha256": "<64-char-lowercase-hex-sha256-of-script>",
      "env_vars": ["MY_BRIDGE_ENDPOINT"],
      "timeout_ms": 15000
    }
  }
}
```

### Minimal Python Out-of-Process Extension

This test worker acknowledges events without storing them. In a real sink, return success only after durable delivery.

```python
#!/usr/bin/env python3
import json
import sys

def emit(obj):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.stdout.flush()

for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    req_id = msg.get("id")
    method = msg.get("method")
    if req_id is None:
        continue
    if method == "initialize":
        emit({
            "jsonrpc": "2.0",
            "id": req_id,
            "result": {
                "protocol_version": 1,
                "batch": True,
                "capabilities": {
                    "replicate": True,
                    "ingest": False,
                    "rooms": True,
                    "tap": False,
                    "ui_enhance": False,
                },
            },
        })
    elif method == "event":
        emit({"jsonrpc": "2.0", "id": req_id, "result": {"delivered": True}})
    elif method == "eventBatch":
        count = len(msg["params"]["events"])
        emit({"jsonrpc": "2.0", "id": req_id, "result": {"delivered": count}})
    elif method == "health":
        emit({"jsonrpc": "2.0", "id": req_id, "result": {"ok": True}})
    elif method == "shutdown":
        emit({"jsonrpc": "2.0", "id": req_id, "result": {"ok": True}})
        break
```

---

## 5. Writing a `WebhookExtension` Consumer

`WebhookExtension` (`internal/extensions/webhook.go` and `lib/extensions/webhook.mjs`) delivers secret-scrubbed canonical events over HTTPS with SSRF/private-IP protection, optional HMAC-SHA-256 request signing, retries, and batch delivery (`batch_size > 1`).

### Delivery Headers

Every HTTP `POST` carries:

- `Content-Type: application/json`
- `X-Agent-Bus-Event`: canonical event kind (`post`, `create`, `update`, `members`, `archive`, `protocol`, `binding`) or `batch`
- `X-Agent-Bus-Delivery` identifies the payload. HTTP retries of the same payload reuse its UUID. Deduplicate posts by envelope ID across later replays.
- `X-Agent-Bus-Timestamp`: Unix epoch seconds string
- `X-Agent-Bus-Signature-256`: `sha256=<hex>` (when `secret_env` is configured), computed as `HMAC-SHA-256(key, "${timestamp}.${rawBody}")`

### Payload Formats

Single event with the envelope contents omitted for brevity.

```json
{
  "schema": 1,
  "extension": "ops-hook",
  "delivery_id": "2c2b6d90-7c1b-4c5d-9c21-1d57d5d2f1a0",
  "ts": "2026-12-10T01:00:00.000Z",
  "event": {
    "v": 1,
    "seq": 42,
    "kind": "post",
    "ts": "2026-12-10T01:00:00.000Z",
    "source": "nats",
    "envelope": {}
  }
}
```

Batch delivery (`batch_size > 1`):

```json
{
  "schema": 1,
  "extension": "ops-hook",
  "delivery_id": "9f0c2e41-2b4d-45e0-a6a8-38c38a85a101",
  "ts": "2026-12-10T01:00:00.000Z",
  "count": 2,
  "events": [
    { "v": 1, "kind": "archive", "seq": 42, "cursor": null, "name": "alpha", "source": "nats", "ts": "2026-12-10T01:00:00.000Z", "at": "2026-12-10T01:00:00.000Z" },
    { "v": 1, "kind": "archive", "seq": 43, "cursor": null, "name": "beta", "source": "nats", "ts": "2026-12-10T01:00:00.000Z", "at": "2026-12-10T01:00:00.000Z" }
  ]
}
```

### Verifying `X-Agent-Bus-Signature-256`

For a signed webhook, pass the original UTF-8 request body, the timestamp and signature header values, and the receiver's signing key to the Node SDK **before** parsing JSON. Reject the request if verification fails, including when the timestamp falls outside the 300-second window.

```js
import { verifyWebhookSignature } from 'agent-bus/extensions';

const valid = verifyWebhookSignature({
  body: rawBody,
  timestamp,
  signature: headerSig,
  key: signingKey,
  maxSkewSeconds: 300,
});
```

### Trusted Config Example (`WebhookExtension`)

```json
{
  "extensions": {
    "ops-hook": {
      "type": "webhook",
      "mode": "replicate",
      "url": "https://receiver.example.com/agent-bus",
      "health_url": "https://receiver.example.com/healthz",
      "secret_env": "WEBHOOK_SIGNING_KEY",
      "include_kinds": ["post", "create", "archive"],
      "batch_size": 25,
      "timeout_ms": 10000,
      "max_retries": 3
    }
  }
}
```

---

## 5.5. Deployable GitHub Release Extension Packages & Live `ExtensionSupervisor` (`v2.4.0+` / `v2.5.0+`)

Out-of-process `SubprocessExtension` packages can be distributed directly via **GitHub Releases**, verified fail-closed, stored persistently in **NATS JetStream** (or local filesystem fallback for `routes: ["local"]`), and orchestrated continuously with zero server restarts by the language-agnostic **`ExtensionSupervisor`** (`v2.5.0+`) inside `agent-bus service` and `agent-bus nats serve`.

### Build a single-file extension in its own repository

Keep the worker, tests and CI in the extension repository. Use the subprocess protocol so the worker can evolve independently of Agent Bus. Go packages under `internal/` are accessible only inside this module tree. For an external Go worker, implement the same JSON-RPC protocol over standard input and output.

Place `main.mts` and `extension.template.json` at the repository root. This example uses Node 24 with a read-only tap.

```json
{
  "schema_version": 1,
  "name": "counts",
  "version": "0.1.0",
  "protocol_version": 1,
  "repository": "example/counts",
  "release_tag": "v0.1.0",
  "type": "subprocess",
  "default_mode": "tap",
  "projection": "metrics",
  "runtime": { "command": "node", "min_version": "24.0.0", "entrypoint": "main.mts" },
  "capabilities": { "replicate": false, "ingest": false, "rooms": false, "tap": true, "ui_enhance": false }
}
```

After testing the worker, run the **Go CLI** in that repository. Choose a fresh output directory each time.

```sh
agent-bus extension pack --source . --out dist --json
tar -tzf dist/counts-0.1.0.tar.gz
(cd dist && shasum -a 256 -c checksums.txt)
```

The command works offline. It checks the manifest and capability contract, reads one regular entrypoint and generates the archive, `extension.json` and `checksums.txt`. It never runs the worker, reads bus configuration or publishes a release. The archive excludes the rest of the checkout. Bundle imports first if the worker depends on other files. For multi-file packages use the asset contract below. Verify that the hashes from two clean builds match before attaching all three assets to a reviewed release.

### Limit a tap to communication measurements

For a subprocess tap, set `projection` to `metrics` at the top level of the manifest or alongside `mode: "tap"` in trusted extension configuration. Omission preserves the normal scrubbed event. The Go and JavaScript hosts apply routing filters and loop checks before projecting single events and batches. The supervisor reconciles changes to this setting. A projected tap cannot switch to bridge or replicate mode.

1. At `initialize`, require protocol version 1, mode `tap` and `params.projection === "metrics"`. Return an error before accepting events if the field is absent. Older hosts may ignore the configuration key. The host still passes the configured initialization values, so leave credentials and unnecessary settings out.
2. Read `params.event` or each entry in `params.events`. The host sends `kind`, optional `ts` and `seq`. Only a post can include `envelope`, containing `id`, `reply_to`, `needs`, `marker`, `ts` and `is_room`. The worker can correlate answers and distinguish room posts from direct messages. Message text, subjects, room names, addresses, references, signatures and arbitrary metadata stay outside that view.
3. Advertise `batch: true` when supported. Return success only after processing all events. Hosts keep the last 4,096 confirmed event keys per worker and suppress duplicate keys within a batch. A failed batch may replay in full. In sequential fallback the successful prefix remains confirmed. Use idempotent writes if persisting results across restarts.
4. Return finite numbers under `metrics` in the `health` result. Use stable names matching `^[a-z][a-z0-9_]{0,31}$`. One level of groups is supported. Never embed identities, credentials or free text in a metric name. An optional `metric_order` array lists preferred keys, including dotted references such as `latency_ms.mean`.

```json
{
  "ok": true,
  "metrics": { "requests": 3, "answered": 2, "latency_ms": { "mean": 182 } },
  "metric_order": ["requests", "answered", "latency_ms.mean"]
}
```

The [console](web-ui.md) reads up to 24 numeric values from the live supervisor on demand. It renders six first and offers the rest under a disclosure. Use `agent-bus extension health counts --json` to inspect the same worker. Check for `source: "supervisor"` before interpreting in-memory counts. A static health probe can launch a fresh worker. An upgrade may reset counters even though the durable checkpoint resumes correctly.

Projection limits the event fields on the protocol connection. A subprocess still runs with its operating system permissions. Review the code and release provenance, pin the digest, restrict the environment, and isolate workers with a dedicated unprivileged account or container. Keep broker credentials and writable mounts away from workers that only need standard input and output. The TypeScript interfaces in `agent-bus/extensions` describe the projected event and subprocess options. Use the [Harness SPI review](session-messaging.md) for operator-specific guidance, context and scanning policies.

### Required GitHub Release Assets (`extension.json` v1 / v2 Contract)

Each release publishes three assets:

1. `extension.json` (`schema_version: 1` or `2`, `protocol_version: 1`, `name` matching `^[a-z0-9][a-z0-9-]{0,31}$`, `type: "subprocess"`, `default_mode`, `runtime` — with optional v2 `kind: "subprocess" | "wasm" | "oci"` and `ipc: "stdio" | "uds"`, optional v2 `supervision: { restart_policy: "permanent" | "transient" | "on-failure" | "never", max_restarts_per_minute, health_interval_seconds, memory_mb, network: "default" | "none" }`, `capabilities`, `default_filters`, `env_vars`, and `artifact`).
2. `<artifact.filename>` — flat relative-path archive (no leading `/`, no `..`, no symlinks/hardlinks/devices, no extra top-level wrapper folder) unpacking directly into `${EXTENSION_DIR}`.
3. `checksums.txt` — standard `sha256sum` lines covering both `extension.json` and `<artifact.filename>`.

```json
{
  "schema_version": 1,
  "name": "example-bridge",
  "version": "0.2.0",
  "protocol_version": 1,
  "repository": "owner/repo",
  "release_tag": "v0.2.0",
  "type": "subprocess",
  "default_mode": "bridge",
  "runtime": {
    "command": "node",
    "min_version": "22.18.0",
    "entrypoint": "scripts/worker.mts",
    "args": ["extension", "--spool", "${EXTENSION_DATA_DIR}/spool.json"]
  },
  "capabilities": { "replicate": true, "ingest": true, "rooms": true, "tap": true, "ui_enhance": false },
  "default_filters": { "rooms": ["work-*"], "markers": ["PROGRESS", "DECISION"] },
  "env_vars": ["CUSTOM_TOKEN"],
  "artifact": {
    "filename": "example-bridge-v0.2.0.tar.gz",
    "sha256": "<64-hex-sha256-of-tarball>",
    "entrypoint_sha256": "<64-hex-sha256-of-entrypoint>",
    "files_sha256": { "scripts/worker.mts": "<64-hex-sha256>" }
  }
}
```

### Runtime Placeholders, Storage & Auto-Load Lifecycle

- **Literal placeholders in `runtime.args`** (never shell-evaluated):
  - `${EXTENSION_DIR}` — immutable unpacked package directory (`<state>/extensions/packages/<name>/<version>-<sha256[:12]>`).
  - `${EXTENSION_DATA_DIR}` — persistent writable per-extension data directory (`<state>/extensions/data/<name>`, created `0700`).
  - `${EXTENSION_ENTRYPOINT}` — absolute path `${EXTENSION_DIR}/${runtime.entrypoint}` (automatically prepended for interpreter commands such as `node`/`python3` when omitted from `args`).
- **Six JetStream supervisor buckets**: `nats provision` / MCP `nats_provision` and `service.Run` pre-provision `ABEXT_REGISTRY_<ns>` (desired package records), `ABEXT_BLOBS_<ns>` (Object Store verified tarballs), `ABEXT_STATE_<ns>` (live FSM state + `_supervisor.<id>` node heartbeats & runtime capabilities), `ABEXT_LEASES_<ns>` (distributed TTL exclusive execution leases), `ABEXT_CHECKPOINT_<ns>` (durable sequence checkpoints & pause flags), and `ABEXT_DLQ_<ns>` (dead-letter records).
- **Zero-restart hot reconciliation & blue/green upgrades**: `ExtensionSupervisor` (`internal/extensions/supervisor.go`) watches `ABEXT_REGISTRY_<ns>` over JetStream KV Watch, evaluates host runtime capability via the GoF `RuntimeDriver` Strategy (`subprocess` + clean `wasm`/`oci` capability checks) *before* claiming a lease, hydrates missing/tampered caches offline from `ABEXT_BLOBS_<ns>`, executes blue/green swaps with automatic rollback if a new version fails handshake, isolates crash loops via exponential backoff + quarantine circuit breaking, cleans up entire process groups (`PGID`) on shutdown, captures 200-line scrubbed `stderr` ring buffers, and serves Control Bus Request-Reply RPCs on `<ns>.ext.ctrl.<name>.<op>` (`restart`, `unquarantine`, `logs`, `health`, `drain`, `dlq_replay`, `dlq_purge`).
- **Polyglot container deployment**: The default `ghcr.io/helms-ai/agent-bus` image (`deploy/Dockerfile.goreleaser` and root `Dockerfile`) bundles the static Go binary with **Node 24 LTS** and **Python 3** as non-root `65532:65532` so Go/native, Node.js, and Python extensions run out of the box in one deployable unit (`deploy/Dockerfile.distroless` remains available for lean Go-only deployments).
- **Lifecycle & supervisor commands**: `extension install`, `extension installed`, `extension config` (`--mode`, `--rooms`/`--clear-rooms`, `--markers`/`--clear-markers`, `--env-vars`/`--clear-env-vars`), `extension upgrade` (preserving overrides and garbage-collecting superseded blobs/caches), `extension uninstall [--purge-data]`, `extension enable`, `extension disable`, `extension supervisor`, `extension restart`, `extension unquarantine`, and `extension logs [--lines N]` (plus matching MCP tools `extension_install`, `extension_installed`, `extension_update_config`, `extension_upgrade`, `extension_uninstall`, `extension_enable`, `extension_disable`, `extension_supervisor_status`, `extension_restart`, `extension_unquarantine`, and `extension_logs`).
- **Extension Marketplace & Signed Index (`agent-bus.helms.ai/marketplace`)**: Community and official deployable extension packages are published and scanned via [Agent Bus Extension Marketplace](https://agent-bus.helms.ai/marketplace) (`Helms-AI/agent-bus-marketplace`), distributing Ed25519-signed `https://agent-bus.helms.ai/marketplace/index.json` + `.sig`, signed `revocations.json`, and content-addressed Cloudflare R2 tarball mirrors.

---

## 6. Using `InterceptorPipeline` & `BusEventBus` Safely

### Named-Slot `InterceptorPipeline`

`InterceptorPipeline` (`internal/interceptors/interceptors.go` and `lib/interceptors.mjs`) implements a security-hardened Chain of Responsibility with explicit named slots:

- **`ROUTER_OUTBOUND_SLOTS`:** `before_validate` (mutable), `core_validate`, `core_secret_scan`, `core_protocol`, `after_validate` (mutable), `before_deliver` (mutable), `core_deliver`, `after_deliver` (mutable).
- **`ROUTER_INBOUND_SLOTS`:** `before_accept` (mutable), `core_validate`, `core_auth`, `core_protocol`, `after_accept` (mutable).
- **`EXTENSION_OUTBOUND_SLOTS`:** `core_pause`, `core_gate`, `core_loop`, `before_filter` (mutable), `core_filter`, `core_scrub`, `before_deliver` (mutable), `core_deliver`, `after_deliver` (mutable).
- **`EXTENSION_INBOUND_SLOTS`:** `core_pause`, `core_gate`, `core_validate`, `core_loop`, `core_filter`, `core_scrub`, `before_publish` (mutable), `core_publish`, `after_publish` (mutable).

#### Security Invariants

1. **Immutable core slots:** Registering a user interceptor into any `core_*` slot fails with `bad_config`. Core validation, secret scanning (`subject`/`body`/`refs[]`), protocol enforcement, and delivery stages are bound exclusively at construction.
2. **No silent bypass:** A mutable interceptor must call `next()`, return an explicit error, or return a veto. Returning without calling `next()` fails closed with `interceptor_bypass`.
3. **No swallowing downstream security failures:** Catching and discarding an error or veto from a downstream stage is detected and blocked automatically.

### Subscribing to `BusEventBus`

When listening to `BusEventBus` topics (`message.*`, `room.*`, `protocol.*`, `security.*`, or `*`):

- Treat received events as immutable, read-only, secret-scrubbed projections.
- Keep listeners fast and non-blocking; offload I/O to bounded queues or a `BackboneExtension` with durable checkpoints.
- Monitor `security.*` / router alerts (`protocol.rewind_detected`, `identity.takeover`, `enroll.refused`, `enroll.revoked`, `message.secret_blocked`, `room.secret_blocked`).
- Always invoke the returned unsubscribe handle on shutdown.

---

## 7. Building a Custom `Adapter` or `ProtocolSource`

### Custom Transport `Adapter`

For in-tree Go changes, follow the `Adapter` and optional `RoomCapable` interfaces in `internal/adapters/adapter.go`. In Node.js, subclass `Adapter` from `agent-bus/adapters` and follow these steps.

1. Declare complete `capabilities()` (`rooms`, `private_rooms`, `invite`, `archive`, `threads`, `edit`, `push`, `max_size`, `rate_limit`, `retention`, `formatting`, `shared_identity`, `agent_id_addresses`).
2. Implement messaging and room operations: `send`, `subscribe`, `history`, `identity`, `createRoom`, `updateRoom`, `invite`, `join`, `leave`, `archive`, `members`, `listRooms`.
3. Implement the four enrollment contract hooks (`credentialSpec`, `issue`, `onEnroll`, `onRevoke`).
4. Validate against the adapter conformance suites (`internal/adapters/` tests and `test/helpers/conformance.mjs`).

> If you only need to replicate or bridge messages to an external product alongside NATS JetStream, prefer a **`BackboneExtension`** (or Tier 3 `SubprocessExtension`) over a primary `Adapter`.

### Custom `ProtocolSource`

The Node SDK exports `ProtocolSource` through `agent-bus/protocol`. Implement `type`, `compile` and `render`. The built-in `markdown` and `confluence` sources are registered in `lib/protocol-sources.mjs`. Go handles both in `internal/protocol/markdown.go`. The caller supplies the text. Compilation produces a validated bundle, and publication signs it. See [protocol publication](../protocol/session-and-protocol.md).

See also [Go v2 Runtime Architecture](go-runtime-rfc.md), [NATS JetStream Backbone](../backbone/nats-jetstream.md), [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md), and [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md).
