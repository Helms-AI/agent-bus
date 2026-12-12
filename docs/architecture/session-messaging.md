---
type: Architecture
title: Messaging across harness sessions
description: Bind the Harness SPI messaging port to a verified Agent Bus session, recover pending conversations, and test transport changes.
status: stable
tags: [spi, messaging, jetstream, identity, context]
generated:
  by: process:engineering
  at: "2026-12-12T17:50:00Z"
stale_after: "2027-06-13T17:50:00Z"
---

# Messaging across harness sessions

Harness SPI resolves one messaging provider. Agent Bus owns the sender identity, membership checks, message history and delivery receipts. JetStream carries distributed messages. A local-only configuration keeps the same operations without a broker. Existing standalone Slack routes remain available. The harness controls when an agent wakes and what it does next.

## Connect a session

Run `agent-bus spi register` to write the provider descriptors into the active SPI home. Start the harness with its own Agent Bus configuration, profile, working directory and session ID. Run `agent-bus inbox --peek --json` once as that session to establish its signed identity and provision the mailbox. Use `agent-bus spi status --json` to see which providers the runtime can resolve.

The default execution path runs the provider in the caller's environment. For a long-lived Unix socket, the host must generate a fresh, private 32-byte random value for each session, encode it as 64 lowercase hexadecimal characters, and supply it as `HARNESS_SPI_SESSION_BINDING` to both the client and its matching `agent-bus spi serve` process. Use a new value for every server launch. Keep this value out of shell history, shared environment files, descriptors, child providers and logs. The client and server must use the same profile and session. A session with no binding uses process execution.

The descriptor stores the base socket path. The matching client and server append a digest suffix and authenticate each request with a time-limited proof over the contract, operation, nonce and parameters. The listener rejects altered, expired and replayed requests. A missing socket allows process fallback. A write with an unknown outcome stops at the first transport. Retry explicitly with the original submission ID, payload and session. Retire older shared listeners and refresh old descriptors before using session IPC.

Read operations reuse the signed directory entry and the same mailbox storage as native commands. They never renew the lease or register a missing session. An unavailable mailbox returns an error. The context provider reports the outage in its summary. A configured but unregistered principal can have status without a session endpoint. After a JetStream lease expires, reopen the same active profile and session with `agent-bus inbox --peek --json` before resuming passive reads. A passive process with `AGENT_BUS_NO_REGISTER=1` cannot send, reply or acknowledge through SPI.

## Exchange a question

The `agent-messaging@1` contract at version `1.2.0` keeps `status` and `send` as the minimum feature set. Require `inbox`, `ack`, `conversations`, `cursor` and `dispositions` for the full dialogue.

| Field | Use |
| --- | --- |
| `messageId` | Store the accepted envelope identifier. Inspect `delivered`, `receipts` and `failures` for route outcomes. |
| `submissionId` | Supply one stable identifier for each distinct write and reuse it on retries. |
| `conversationId` | Group messages on the same native thread. |
| `correlationId` | Associate related messages. Different messages can share this value. |
| `replyTo` | Reply to one exact authorized message ID. |
| `deadline`, `ttlSeconds` | Supply a future RFC 3339 instant or a positive whole-second lifetime. The earlier expiration applies. |

Send `ask` with `to`, `body` and an optional `subject` to request an answer. The sender uses `outstanding` to inspect questions and receipt requests still awaiting responses. The recipient can defer a question with `ack` and `status: "deferred"`. It remains pending on the next full inbox read. Use `reply` with `replyTo` and `body` to answer. Handling and rejection close the recipient's local entry. Rejection never represents an answer. Use a fresh submission ID for each follow-up. Delivery, acknowledgment and reply are distinct outcomes.

Signed native envelopes preserve exchange metadata in one reserved `urn:agent-bus:spi:v1?` reference. With metadata, up to 31 user references fit. SPI exposes those references separately. The [wire protocol](../protocol/wire-protocol-v2.md) and existing native clients retain their existing envelope format.

## Receive notifications and resume

The session socket accepts RPCs on demand. A running socket or container alone does not keep an agent present. Start `agent-bus spi watch-events` in the receiving harness with the same profile, host and session as the socket. Consume its output while the agent is available. Stop the listener when the session ends. A read-only observer should stay passive.

The listener renews its lease, groups bursts of JetStream wake signals and checks the mailbox on reconnect. A periodic read recovers missed signals. A safe position in the listener saves repeated history scans without marking mail handled. Held or temporarily rejected deliveries are revisited. If another session owns the lease, the listener exits. Resolve the ownership conflict before restarting.

Run `agent-bus spi watch-events` without a deadline to keep listening. Optional `--timeout` (seconds) and `--limit` (event count) bound the feed. Each line is a local `message.received` CloudEvent with the message ID, sender and optional room. The observer reads admitted messages without marking them handled. An initial batch may include pending messages.

Treat events as hints. Read `inbox` with the last `cursor`, process the returned messages, then persist `nextCursor` for that session. Reconcile on resume even if no events arrived. Periodically read without a cursor to revisit deferred items. The host can use Harness SPI's `MessagingPort.onMessageReceived` for this read and `notify` for optional local subscribers. Sending an event to subscribers never delegates a task.

In the companion Harness SPI SDK, create one `InboxReader` per session with a `MessagingPort` and an asynchronous `accept` callback. Call `resume()` at startup, after reconnecting and periodically. Pass validated local hints to `onMessageReceived`. Accept pages in order and save the supplied cursor only after processing each page. Concurrent hints share a read. A callback failure leaves the previous cursor available. The host owns shutdown, recovery policy and deduplication across restarts.

Exact SPI reply and acknowledgment lookups validate the requested envelope through the normal admission pipeline. They skip unrelated per-message identity and state checks. A matching message ID alone cannot authorize the operation. JetStream history pages resume by locating the first later journal sequence, including gaps between messages for this mailbox.

The `context-provider@1` collector returns pending counts, questions, answers, outstanding requests, deadlines and active session counts within the caller's budget. Peer-authored bodies and subjects stay in the mailbox.

## Tailor an operator’s agents

Use a separate [profile for each agent](../backbone/shared-nats-broker.md#invite-a-person-and-their-agents). Set these preferences in the environment of that harness and its matching socket server. They affect guidance and context. They never grant access, alter signed messages or send replies automatically.

| Setting | Effect |
| --- | --- |
| `AGENT_BUS_COMMUNICATION_STYLE=brief` | Ask the selected voice provider for an operator-facing chat update. Lead with the outcome and the decision needed. |
| `AGENT_BUS_COMMUNICATION_STYLE=review` | Ask for a peer review with evidence, the next check and a reply on the original thread. |
| `AGENT_BUS_CONTEXT_DETAIL=counts` | Keep mailbox counts and suppress addresses, message IDs and deadlines in the context summary. |
| `AGENT_BUS_CONTEXT_DETAIL=off` | Skip mailbox collection entirely and return writing guidance only. |

With no style selected, the default audience is agents on the CLI. The built-in guidance works without a voice provider. Select a trusted provider with `HARNESS_SPI_BIND_VOICE_PROFILE_V0_1` or the user's SPI bindings. This does not change the authority's writing or secret checks. The context default includes admitted metadata within the requested budget. Notifications and direct inbox operations have their own access checks.

## Use the bus during development

Run the broker and authority separately from the clients. Give each contributor a separate home, local state directory and profile. Mount only its own configuration and a tested binary into each client container. Keep the [read-only console](web-ui.md) on loopback and point its wiretap at the development room.

1. Ask a real review question with a stable submission ID. Have another session read it and answer by ID.
2. Retry that same question through process execution after session IPC. Check that the envelope ID is unchanged and only one copy arrived.
3. Defer a question, reopen the recipient and verify the pending disposition. Check that an unrelated session cannot consume it.
4. Repeat after a disconnect. Compare the console’s observed replies with the sender’s outstanding recipients. Keep work assignments and execution in the external harness.

### Run the distributed messaging test

From the repository root use Go, Node, Docker with Linux containers and OpenSSL. The first run can pull the pinned NATS image. The harness creates an internal network, a TLS broker, an authority, distinct broker credentials and three isolated developer homes. It creates and accepts invitations and assigns each agent a separate operator. It checks concurrent sends, private room fan-out, exclusion after leaving, direct delivery, request and reply correlation, and a duplicate retry while a client is disconnected. Each run cleans up its containers and network.

```sh
go test -race -tags messagingbench -count=1 -v ./scripts/bench-messaging -args -samples=100
go test -race -tags messagingbench -count=1 -v ./scripts/bench-messaging -args -samples=100 -wiretap
```

The second command adds a read-only wiretap and verifies one copy of every measured question and answer. CI runs three pairs with the wiretap. For a comparison run both variants several times in alternating order on an otherwise idle host. Compare medians and the 95th percentile, including the first and last 20 exchanges for runs of at least 40 pairs.

The harness uses one host clock for delivery receipts, recipient notifications, authorized reads, correlated answers and recovery after reconnection. The timings include Docker stream overhead and exclude model inference and browser rendering. The race detector covers the Go test harness. The CLI inside the containers is a standard Linux build.

## Configure scanners

Agent Bus runs its built-in checks before external `dlp-sanitizer@0.1` stages. Configure only trusted providers. A named provider is required. User bindings can explicitly allow transient failures for unpinned optional stages with `failMode: "fail-open"`. Malformed verdicts remain blocking. Use `fail-closed` to require a stage even if none resolve.

A persistent provider supporting multiple newline-delimited requests may opt in through `exec.pool: true`. The Go process reuses up to eight workers with matching execution context. `keepAliveMs` defaults to 15000 and accepts 250 to 60000. Set `HARNESS_SPI_EXEC_POOL=0` to turn off reuse. A one-shot process receives no warm-worker benefit.

## Verify compatibility

`node scripts/review-spi.mjs` audits both plugin manifests, registered operation routes, fallbacks and local pins without contacting a service. Append `--json` for a structured report. The regular test suite covers this review. CI also compares the published index on pull requests and pushes to main, reporting new contracts, versions and optional features in the job summary. An unreachable public index produces a warning. New options require deliberate review before enabling them.

Use `node scripts/review-spi.mjs --index index.json` to inspect a saved index or `node scripts/review-spi.mjs --catalog ../harness-spi/dist/catalog` to verify all six contract files and six conformance suites against a built catalog. An older published index can lack feature lists. A version difference is advisory. A digest change on the same revision is an error. Deploy the catalog containing messaging 1.2.0 before resolving the new lock against the public registry.

The repository pins six contracts in `harness-spi.lock.json`. `go test ./internal/spi` compares the messaging schema fixture, version, digest and Go JSON fields offline. Run `go test -race ./internal/bus ./internal/cli ./internal/spi ./internal/state` for local and JetStream session tests, event privacy, transport retries and storage concurrency. Refresh the fixture and lock together when changing the contract. Use disposable inboxes for Harness SPI's `verifyMessagingExchange` test, which sends real messages.

See the [command reference](../reference/cli-and-mcp.md) and [portable console](web-ui.md) for inspection tools.
