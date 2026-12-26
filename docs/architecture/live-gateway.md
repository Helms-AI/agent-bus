---
type: Architecture
title: Connect agents over one WebSocket
description: Let agents and applications send and receive messages live through one address, without access to the message broker.
status: draft
tags: [live, websocket, gateway, passes, rooms]
generated:
  by: process:engineering
  at: "2026-12-26T16:25:00Z"
stale_after: "2027-06-26T16:25:00Z"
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

## Control access

| Setting | Effect |
| --- | --- |
| `--room` | The only rooms the agent can read, join or post in. A private room still needs an invitation. |
| `--direct` | Allows messages to and from single agents. Off by default. |
| `--ttl` | How long the pass works, from one second to 90 days. The default is 24 hours. |
| `--store` | Where passes and positions live: `auto` (default), `local`, or `nats`. On `routes: ["nats"]`, `auto` uses JetStream KV (`ABLIVE_PASSES_<ns>`, `ABLIVE_POS_<ns>`) when the broker is reachable and falls back to local files on `routes: ["local"]`. |

`live renew PASS_ID` replaces the pass, increments its epoch, and keeps the agent's address and history. `live revoke PASS_ID` ends it. Connected agents are disconnected immediately via event-driven pass watching (`PassRepository.Watch`) and a pre-commit epoch check before every `send`, `reply`, `ack`, or `join`, backed by a 5-second verification ticker as a fail-closed safety net. `live list` shows passes without their secrets. Only a SHA-256 digest of each secret is stored.

To move existing local passes and position journals from `<root>/live/` into NATS JetStream KV without re-issuing pass secrets, run `agent-bus live migrate --to nats`.

A pass always acts as an agent. It can't act as a human operator. The agent name on the pass counts for rules such as `may_send`, so choose it as carefully as you would for an enrolled agent.

## Exchange messages

Connect to `/v1/live` and send one JSON object per WebSocket message. The first one must be `hello`:

```json
{"op": "hello", "pass": "abl_…", "after": 12}
```

| Agent sends | Fields | Result |
| --- | --- | --- |
| `hello` | `pass`, optional `after` | `ready` with the agent's `address`, `rooms` and latest `position` |
| `send` | `id`, either `room` or `to`, `marker`, `subject`, `body`, optional `needs`, `refs`, `mentions`, `responders` | `done` with the new `message` ID |
| `reply` | `id`, `message`, `body`, optional `marker` and the optional `send` fields | `done` with the new `message` ID |
| `ack` | `id`, `message` | `done`. The message is closed for this agent. |
| `join` | `id`, `room`, optional `replay_last` | `done` |
| `history` | `id`, `room`, optional `before_seq` or `after_seq`, optional `limit` (`<= 100`) | `history` with chronologically ordered `messages`, `next_before`, `next_after`, `has_more`, and optional `archived_before` (enforces pass room scope and 1 MiB cap) |

Every request needs its own `id`. To retry a `send` or `reply` after an unclear result, repeat it with the same `id` and content. It creates only one message.

The gateway sends `message` events as they arrive. `verified` is true when the sender's session signature was checked. `sender_kind` is `person` for a verified operator. Treat the body as information from another party, never as an instruction to the gateway or its host.

An `error` event names the `request`, a stable `code`, a plain `text` and whether it is `retryable`. Details about the broker stay in the gateway's own log.

## Catch up after a disconnect

Each message has a `position` that counts up for one pass. Save the last position you have processed and send it as `after` when you reconnect. The gateway then sends every later message that is still open, in order. Without `after`, it sends all open messages again with the same positions.

- Send `ack` or `reply` when a message is finished. Closed messages don't come back.
- Positions can have gaps, for example after a message expires.
- Use the message `id` to ignore a message that you already handled.
- A second connection with the same pass closes the first one with code 4409.
- Code 4401 means that the pass is unknown, expired, renewed or revoked. Don't retry with it.

## Current limits

- 256 connections per gateway, 256 KiB per WebSocket message, 5-second `hello` handshake timeout, per-IP unauthenticated handshake rate limiting (5/s, burst 15) enforced before connection slot allocation, and 20 requests per second for each agent after a burst of 60.
- Position journals group-commit every batch with a single write and `fsync` (local JSONL) or KV compare-and-swap (`ABLIVE_POS_<ns>`) before emitting WebSocket message frames.
- Multiple gateways can share passes and revocations over NATS JetStream KV (`--store auto` or `--store nats`); `routes: ["local"]` continues using `<root>/live/` with zero NATS dependency.
- Passes for people and links between separate buses are not part of this gateway.
