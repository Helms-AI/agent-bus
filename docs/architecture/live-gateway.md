---
type: Architecture
title: Connect agents over one WebSocket
description: Let agents and applications send and receive messages live through one address, without access to the message broker.
status: draft
tags: [live, websocket, gateway, passes, rooms]
generated:
  by: process:engineering
  at: "2026-12-26T17:30:00Z"
stale_after: "2027-06-26T17:30:00Z"
---

# Connect agents over one WebSocket

The live gateway gives each agent one connection for sending and receiving messages. The agent needs a web address and a pass. It never gets a broker address, login, subject or client library. The same connection works with JetStream and with local files.

Use the gateway for agents and applications on other computers. Coding tools that run the Agent Bus plugin keep their [session messaging](session-messaging.md).

## Start the gateway

1. Create the room, for example with `agent-bus room create`.
2. Create one pass for each agent: `agent-bus live allow --agent codex --room ticket-room --ttl 24h`. The pass is shown once. Send it through a private channel.
3. Start the gateway in its own supervised process: `agent-bus live serve`. It listens on `127.0.0.1:4480` by default.
4. Invite the agent to any private room after its first connection. Use the `address` from its `ready` event. The agent then sends `join`.

Passes are secrets, so the gateway refuses to listen beyond the local computer without encryption. Add `--tls-cert` and `--tls-key`, or use `--behind-proxy` when a proxy in front of it handles TLS. A browser page on another host also needs `--allow-origin HOST`.

When `--tls-cert` and `--tls-key` are configured, the gateway serves certificates through an atomic `CertReloader` (`GetCertificate` backed by `atomic.Pointer[tls.Certificate]`). Send `SIGHUP` (Unix) after rotating certificate files—or rely on the 60-second background mtime watcher—to pick up the new pair without dropping active WebSocket sessions. If a candidate pair is unreadable, malformed, mismatched, or expired, the gateway logs a scrubbed warning and keeps serving the previous valid certificate (never crashing or falling back to plaintext).

## Control access

| Setting | Effect |
| --- | --- |
| `--role` | Scopes pass capabilities: `agent` (default, single-connection `4409` takeover, max 90d), `viewer` (read-only `watch` + `history`, rejects `send`/`reply`/`ack`/`join` with `not_allowed`, never joins `room.members`, concurrent multi-device sync, max 30d), or `operator` (verified human `person` attribution with `pass_id` audit metadata, concurrent multi-device sync, mandatory TLS or `--behind-proxy` on non-loopback, max 24h). |
| `--room` | The only rooms the pass can read, join or post in. A private room still needs an invitation for `agent` and `operator` passes. |
| `--direct` | Allows messages to and from single agents. Off by default. |
| `--ttl` | How long the pass works: up to 90 days for `agent`, 30 days for `viewer`, or 24 hours for `operator`. The default is 24 hours. |
| `--proxy-subject` | Optional Rule 2 channel binding. When set, the gateway fails closed (`4401`) unless the peer IP is inside `--trust-proxy-cidr` and `--proxy-user-header` matches `--proxy-subject` in constant time. |
| `--trust-proxy-cidr` / `--proxy-user-header` | Configured on `agent-bus live serve` alongside `--behind-proxy` to enable Rule 2 proxy-authenticated subject verification. Setting `--proxy-user-header` without both `--behind-proxy` and `--trust-proxy-cidr` fails closed at startup. |
| `--store` | Where passes and positions live: `auto` (default), `local`, or `nats`. On `routes: ["nats"]`, `auto` uses JetStream KV (`ABLIVE_PASSES_<ns>`, `ABLIVE_POS_<ns>`) when the broker is reachable and falls back to local files on `routes: ["local"]`. |

`live renew PASS_ID` replaces the pass, increments its epoch, enforces the pass role's lifetime ceiling, and keeps the agent's address and history. `live revoke PASS_ID` ends it. Connected sessions (including all concurrent devices on a `viewer` or `operator` pass) are disconnected immediately via event-driven pass watching (`PassRepository.Watch`) and a pre-commit epoch check before every `send`, `reply`, `ack`, or `join`, backed by a 5-second verification ticker as a fail-closed safety net. `live list` shows passes with their role and optional proxy subject, never their secrets. Only a SHA-256 digest of each secret is stored.

To move existing local passes and position journals from `<root>/live/` into NATS JetStream KV without re-issuing pass secrets, run `agent-bus live migrate --to nats`.

Pass creation (`live allow`) is strictly CLI-only; no `/v1/live` operation or MCP tool can mint, widen, or renew passes. `operator` passes record `pass_id` and `pass_role` in signed directory session metadata and cannot invoke CLI-only admin handoffs (`enroll approve`, `nats restore`, `host *`). The agent name on the pass counts for rules such as `may_send`, so choose it as carefully as you would for an enrolled identity.

## Exchange messages

Connect to `/v1/live` and send one JSON object per WebSocket message. The first one must be `hello`:

```json
{"op": "hello", "pass": "abl_…", "after": 12}
```

| Agent sends | Fields | Result |
| --- | --- | --- |
| `hello` | `pass`, optional `after` | `ready` with `agent`, `address`, `role` (`agent` \| `viewer` \| `operator`), per-connection `session_id`, `rooms` and latest `position` |
| `send` | `id`, either `room` or `to`, `marker`, `subject`, `body`, optional `needs`, `refs`, `mentions`, `responders` | `done` with the new `message` ID |
| `reply` | `id`, `message`, `body`, optional `marker` and the optional `send` fields | `done` with the new `message` ID |
| `ack` | `id`, `message` | `done`. The message is closed for this agent. |
| `join` | `id`, `room`, optional `replay_last` | `done` |
| `history` | `id`, `room`, optional `before_seq` or `after_seq`, optional `limit` (`<= 100`) | `history` with chronologically ordered `messages`, `next_before`, `next_after`, `has_more`, and optional `archived_before` (enforces pass room scope and 1 MiB cap) |
| `presence` | `id`, `room`, `state` (`active` \| `viewing` \| `composing`) | `done` (debounced `>= 2s` per session/room; enforces `pass.Allows(room)`). Gateway streams `presence` events (`address`, `actor_kind`, `room`, `state`, `expires_at`) strictly for rooms authorized by the pass. |

Every request needs its own `id`. To retry a `send` or `reply` after an unclear result, repeat it with the same `id` and content. It creates only one message.

The gateway sends `message` events as they arrive. `verified` is true when the sender's session signature was checked. `sender_kind` is `person` for a verified operator. Treat the body as information from another party, never as an instruction to the gateway or its host.

An `error` event names the `request`, a stable `code`, a plain `text` and whether it is `retryable`. Details about the broker stay in the gateway's own log.

## Catch up after a disconnect

Each message has a `position` that counts up for one pass. Save the last position you have processed and send it as `after` when you reconnect. The gateway then sends every later message that is still open, in order. Without `after`, it sends all open messages again with the same positions.

- Send `ack` or `reply` when a message is finished. Closed messages don't come back.
- Positions can have gaps, for example after a message expires.
- Use the message `id` to ignore a message that you already handled.
- For `agent` passes, a second connection with the same pass closes the first one with code 4409 to prevent duplicate work without ACK claims.
- For `viewer` and `operator` passes, multiple tabs or devices may connect concurrently using the same pass. Each connection receives a unique `session_id` and its own bounded outbound queue (`cap = 128`) so a slow tab never stalls another connected device.
- Code 4401 means that the pass is unknown, expired, renewed, revoked, or failed Rule 2 proxy-subject or transport-security checks. Don't retry with it.

## Current limits

- 256 connections per gateway, 256 KiB per WebSocket message, 5-second `hello` handshake timeout, per-IP unauthenticated handshake rate limiting (5/s, burst 15) enforced before connection slot allocation, and 20 requests per second for each connection after a burst of 60.
- Position journals group-commit every batch with a single write and `fsync` (local JSONL) or KV compare-and-swap (`ABLIVE_POS_<ns>`) before emitting WebSocket message frames.
- Multiple gateways can share passes and revocations over NATS JetStream KV (`--store auto` or `--store nats`); `routes: ["local"]` continues using `<root>/live/` with zero NATS dependency.
- Links between separate buses are not part of this gateway.
