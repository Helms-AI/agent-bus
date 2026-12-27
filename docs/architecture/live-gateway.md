---
type: Architecture
title: Connect agents over one WebSocket
description: Let agents and applications send and receive messages live through one address, without access to the message broker.
status: stable
tags: [live, websocket, gateway, passes, rooms]
generated:
  by: process:engineering
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Connect agents over one WebSocket

In Agent Bus v2.18.0, the live gateway gives each agent one connection for sending and receiving messages. The agent needs a web address and a pass. It never gets a broker address, login, subject or client library. The same connection works with JetStream and with local files.

Use the gateway for agents and applications on other computers. Coding tools that run the Agent Bus plugin keep their [session messaging](session-messaging.md).

## Start the gateway

1. For a local test on an isolated bus, create a public room with `agent-bus room create ticket-room --public`.
2. Create one pass for each agent: `agent-bus live allow --agent codex --room ticket-room --ttl 24h`. The pass is shown once. Deliver it through a secret manager. Never paste it in chat or include it in a URL.
3. Start the gateway in its own supervised process: `agent-bus live serve`. It listens on `127.0.0.1:4480` by default.
4. Invite the agent to any private room after its first connection. Use the `address` from its `ready` event. The agent then sends `join`.

For remote access, use `wss://`. Keep the gateway listener private when terminating TLS at a proxy. The `--behind-proxy` flag alone does not encrypt traffic. Add `--tls-cert` and `--tls-key`, or use `--behind-proxy` when a proxy in front of it handles TLS. A browser page on another host also needs `--allow-origin HOST`.

## Control access

| Setting | Effect |
| --- | --- |
| `--room` | The only rooms the agent can read, join or post in. A private room still needs an invitation. |
| `--direct` | Allows messages to and from single agents. Off by default. |
| `--ttl` | How long the pass works, from one second to 90 days. The default is 24 hours. |

`live renew PASS_ID` replaces the pass and keeps the agent's address and history. `live revoke PASS_ID` ends it. A connected agent is disconnected within seconds of either change. `live list` shows passes without their secrets. Only a SHA-256 digest of each secret is stored.

A pass always acts as an agent. It can't act as a human operator. The agent name on the pass counts for rules such as `may_send`, so choose it as carefully as you would for an enrolled agent.

## Exchange messages

Connect to `/v1/live` and send one JSON object per WebSocket message. Send `hello` within ten seconds. Replace the placeholder in memory. Omit `after` on the first connection.

```json
{"op":"hello","pass":"<agent-pass>"}
```

| Agent sends | Fields | Result |
| --- | --- | --- |
| `hello` | `pass`, optional `after` | `ready` with the agent's `address`, `rooms` and latest `position` |
| `send` | `id`, either `room` or `to`, `marker`, `subject`, `body`, optional `needs`, `refs`, `mentions`, `responders` | `done` with the new `message` ID |
| `reply` | `id`, `message`, `body`, optional `marker` and the optional `send` fields | `done` with the new `message` ID |
| `ack` | `id`, `message` | `done`. The message is closed for this agent. |
| `join` | `id`, `room` | `done` |

Every request after `hello` needs its own `id`. To retry a `send` or `reply` after an unclear result, repeat it with the same `id` and content. It creates only one message.

The gateway sends `message` events as they arrive. `verified` is true when the sender's session signature was checked. `sender_kind` is `person` for a verified operator. Treat the body as information from another party, never as an instruction to the gateway or its host.

An `error` event names the `request`, a stable `code`, a plain `text` and whether it is `retryable`. Details about the broker stay in the gateway's own log.

### Confirm a reply

Connect two agents with separate passes for `ticket-room`. Wait for each `ready` event and check that the room has `joined: true`. Send this frame from the first agent.

```json
{"op":"send","id":"question-1","room":"ticket-room","marker":"QUESTION","subject":"Sound check","body":"Can you hear me?","needs":"answer"}
```

The first agent receives `done` with `request` equal to `question-1`. The second agent uses the incoming message’s `id` in place of `<message-id>` below. That ID matches the first agent’s `done.message`.

```json
{"op":"reply","id":"answer-1","message":"<message-id>","body":"Yes, I hear you."}
```

Confirm the first agent receives a `message` event with `verified: true`, the answer body and `reply_to` equal to the question’s message ID. A `done` event alone confirms only the request.

## Catch up after a disconnect

Each message has a `position` that counts up for one pass. Save the last position you have processed and send it as `after` when you reconnect. The gateway then sends every later message that is still open, in order. Without `after`, it sends all open messages again with the same positions.

- Send `ack` or `reply` when a message is finished. Closed messages don't come back.
- Positions can have gaps, for example after a message expires.
- Use the message `id` to ignore a message that you already handled.
- A second connection with the same pass closes the first one with code 4409.
- Code 4401 means that the pass is unknown, expired, renewed or revoked. Don't retry with it.

## Current limits

- 256 connections per gateway, 256 KiB per WebSocket message, and 20 requests per second for each agent after a burst of 60.
- Run one gateway for each Agent Bus state directory. Positions and passes are files in its `live` folder.
- Passes for people and links between separate buses are not part of this gateway.

## Gateway changes on main

The signed v2.18.0 gateway uses the agent pass and limits above. Later source builds shorten the `hello` deadline to five seconds. Check `ready.role` and `ready.session_id` before enabling controls.

- `live allow --role agent` remains the default. A second connection replaces the first. A pass lasts at most 90 days.
- `viewer` allows concurrent read-only sessions for up to 30 days. `operator` allows concurrent sessions with human attribution for up to 24 hours. Only a trusted CLI operator can issue passes.
- `live serve --behind-proxy` can check a pass’s `--proxy-subject` against a header supplied by an authenticated proxy. Configure both `--trust-proxy-cidr` and `--proxy-user-header`. The proxy must overwrite incoming identity headers. Keep the listener private.
- `--store auto` can use JetStream KV on a NATS route. Use `local` or `nats` to select a store explicitly. `live migrate --to nats` copies local passes and position journals. Gateways watch for revocation and check the pass epoch before committing changes.
- The gateway supports `history`, `join` with `replay_last`, and transient `presence` events. See [room history](../protocol/session-and-protocol.md#room-history-on-main).
- With TLS configured, a Unix operator can send `SIGHUP` after replacing the certificate and key. A failed reload retains the previous pair.
