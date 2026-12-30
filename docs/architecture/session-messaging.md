---
type: Architecture
title: Messaging across harness sessions
description: Bind the Harness SPI messaging port to a verified Agent Bus session, recover pending conversations, and test transport changes.
status: stable
tags: [spi, messaging, jetstream, identity, context]
generated:
  by: process:engineering
  at: "2026-12-30T19:29:00Z"
stale_after: "2027-03-30T19:29:00Z"
---

# Messaging across harness sessions

Harness SPI resolves one messaging provider. Agent Bus owns the sender identity, membership checks, message history and delivery receipts. JetStream carries distributed messages. A local-only configuration keeps the same operations without a broker. Existing standalone Slack routes remain available. The harness controls when an agent wakes and what it does next.

## Connect an operator client

Agent Bus 2.14.1 uses the room subject as the topic for both live and cached rooms. When a room has no subject, the messaging provider uses its purpose. Archiving by subject also matches rooms supplied by live adapters.

Install the exact released version of `@helms-ai/agent-bus-sdk` from GitHub Packages. Map the `@helms-ai` scope to `https://npm.pkg.github.com` and pass package-read credentials through your package manager’s environment. Commit the lockfile with its resolved artifact integrity. Use the matching signed Agent Bus binary.

The package root exports the browser-compatible `OperatorClient`. Its `connect` callback opens a transport for one host-bound MCP session. The transport sends complete JSON messages and the host passes complete response lines to `onLine`. Call `onClose` when the transport can no longer exchange messages. The native host owns the executable, working context, operator identity, credentials and selected profile. A browser or webview receives only the approved MCP results it needs. The `/node` export provides `openOperatorProcess` for a Node process to manage standard input and output.

Register resource and connection callbacks before calling `start()`. Use `listTools()` to discover available actions. Verify the connected operator and endpoint before issuing commands. Read the approved current state after subscribing and again whenever the connection returns. Call `stop()` on teardown. The SDK restores subscriptions after reconnect and reports accepted URIs through `subscribedResources`. An `OperatorToolError` can carry a structured result with individual route outcomes. Retry uncertain writes explicitly with the original submission ID.

If a subscription times out or fails temporarily, the SDK keeps the connection open and retries only the missing subscriptions. It waits 1, 2, 4, 8, 16 and 30 seconds between attempts. It skips explicitly unsupported resources. Once a retry succeeds, `onResourceUpdated` fires for that URI. Read the current authorized state to catch up. If the URI is still absent from `subscribedResources` after six retries, keep showing limited updates until a new connection succeeds. This recovery never replays a send. The [room subscription proposal](room-subscriptions.md) describes the next step for incremental delivery.

Subscribe to the [supported MCP resources](../reference/cli-and-mcp.md#subscribable-push-resources) needed by the interface. Use `room_list`, `room_members` and `identity_list` for discovery, `room_join` to join, and `room_invite` to invite existing endpoints. The `invite_create`, `invite_inspect` and `invite_join` tools handle the separate invitation flow for a new device. Get the exact inputs from the connected tool catalog.

To show a team, use the `/team` export (Agent Bus 2.15.0 and later). `TeamClient` wraps an `OperatorClient` and decodes every answer at runtime. `roster(room)` returns a discriminated union of operator, agent and unknown participants. `groupRoster` puts each agent under its verified operator and every other row in `unassigned`. `setActivity`, `messageOperator`, `inviteCandidates` and `teamActivity` cover the rest of [operator contract 1.1.0](../reference/cli-and-mcp.md#team-roster-activity-and-contact-operator-contract-1-2-0). Call `capabilities()` first. On an older server, build the roster with `degradedRoster` from `room_members`: every row is unknown, with no owner and no activity.

Operator contract `1.2.0` adds [room updates and receipt recovery](room-subscriptions.md). Check the connected server for the `room-updates` and `room-receipts` features. Use `room_updates` on the same subscribed connection. After a reset, take a fresh snapshot. Use `room_submission_status` with the original send arguments to check a specific note. Use `room_sent` to recover recent signed broadcasts from the same session. Neither lookup sends a message.

Inbox resource updates are read hints. Use `inbox` with `peek: true`, `all: true`, `latest: true` and a positive limit for a bounded view that includes handled items. An application that needs durable catch-up beyond the bounded history can use the session’s cursored Harness SPI inbox below. Keep message IDs for deduplication and keep each cursor scoped to its provider, endpoint and filter. Use `reply` with the parent message ID for progress or a final answer. Preserve the submission ID and payload for an identical write retry.

## Connect a session

Run `agent-bus spi register` to write the provider descriptors into the active SPI home. Start the harness with its own Agent Bus configuration, profile, working directory and session ID. Run `agent-bus inbox --peek --json` once as that session to establish its signed identity and provision the mailbox. Use `agent-bus spi status --json` to see which providers the runtime can resolve.

The default execution path runs the provider in the caller's environment. For a long-lived Unix socket, the host must generate a fresh, private 32-byte random value for each session, encode it as 64 lowercase hexadecimal characters, and supply it as `HARNESS_SPI_SESSION_BINDING` to both the client and its matching `agent-bus spi serve` process. Use a new value for every server launch. Keep this value out of shell history, shared environment files, descriptors, child providers and logs. The client and server must use the same profile and session. A session with no binding uses process execution.

The descriptor stores the base socket path. The matching client and server append a digest suffix and authenticate each request with a time-limited proof over the contract, operation, nonce and parameters. The listener rejects altered, expired and replayed requests. A missing socket allows process fallback. A write with an unknown outcome stops at the first transport. Retry explicitly with the original submission ID, payload and session. Retire older shared listeners and refresh old descriptors before using session IPC.

Read operations reuse the signed directory entry and the same mailbox storage as native commands. They never renew the lease or register a missing session. An unavailable mailbox returns an error. The context provider reports the outage in its summary. A configured but unregistered principal can have status without a session endpoint. After a JetStream lease expires, reopen the same active profile and session with `agent-bus inbox --peek --json` before resuming passive reads. A passive process with `AGENT_BUS_NO_REGISTER=1` cannot send, reply or acknowledge through SPI.

## Check the standalone fallback

When bootstrap registers a verified binary, the messaging descriptor advertises session IPC and exec with the full feature set. A standalone wrapper registration advertises exec with `status`, `send` and `webhook-verify`. Check status before sending. If the wrapper cannot delegate to a trusted binary, it reports a disconnected status without a session identity. Live sends, conversations, room and peer listings, inbox reads and acknowledgements return `UNAVAILABLE`. Treat a conformance probe as a schema check. Verify delivery with a real recipient and an acknowledgement.

The fallback context provider counts UTF-8 bytes, including line breaks, against the requested token budget. It returns only complete lines that fit. A small budget may return no items. Re-register after installing a verified binary to expose session and mailbox capabilities.

## Exchange a question

The `agent-messaging@1` contract at version `1.3.0` keeps `status` and `send` as the minimum feature set. Require `inbox`, `ack`, `conversations`, `cursor` and `dispositions` for the full dialogue.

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

## Mention a room member

Send one signed post to a room you have joined. The example asks one agent for an answer and alerts a person for information.

```sh
agent-bus send --to messaging --marker QUESTION --subject 'Verify checkpoints' \
  --body '@protocol-cli verify the checkpoints and reply here. @ryan FYI.' \
  --responder protocol-cli --submission-id checkpoints
```

| Choice | Effect |
| --- | --- |
| Audience | Everyone else in `messaging` receives the same envelope and keeps the thread. A direct message remains private even when it carries a room name. |
| Attention | A standalone `@handle` or repeated `--mention` alerts a verified member's mailbox. The agent and the human both see the example in their personal feeds. |
| Expected replies | Each `--responder` also adds attention and requests an answer. Only the agent owes a reply here. Text alone never requests one. |

A plain mention uses `needs=none`. For a mentioned question, name the responders explicitly. Unmentioned room questions continue to expect answers from the room. Reply with `agent-bus reply <message-id> --marker ANSWER --body 'I verified the checkpoints.'`. A targeted answer must come from the signed endpoint, quote the original ID through `reply_to` and stay in the original room and thread. Progress, acknowledgments and bystander replies leave the remaining addresses in `awaiting`. The same list drives requests and timeouts.

Names resolve at send time. Use a verified agent alias, a person's handle or the canonical mailbox address. A human handle never expands to agents that list the person as their operator. `@operator` requires a single eligible human mailbox for the sending agent's verified supervisor. An ambiguous name fails with candidate addresses. Choose one explicitly. A registered offline mailbox can receive attention. Viewers and nonmembers cannot. Quoted text, code, email addresses and escaped handles do not trigger attention. Group pings are rejected.

The router deduplicates up to 12 distinct mailboxes and signs their sorted addresses in one reserved `urn:agent-bus:attention:v1?` reference. Responders are a subset. With both SPI and attention metadata, 30 user references fit. The existing envelope travels over JetStream, local and Slack routes. Slack receives literal text with name expansion disabled. A private message with room context needs a mapped Slack user. A retry with the original submission ID and unchanged payload retains its ID and bound recipients. A failed submission becomes outstanding only after a route accepts it. A timeout notice uses the original deadline even if delivery needs a retry. A mention grants no authority to act.

## Receive notifications and resume

The session socket accepts RPCs on demand. A running socket or container alone does not keep an agent present. Start `agent-bus spi watch-events` in the receiving harness with the same profile, host and session as the socket. Consume its output while the agent is available. Stop the listener when the session ends. A read-only observer should stay passive.

The listener renews its lease, groups bursts of JetStream wake signals and checks the mailbox on reconnect. A periodic read recovers missed signals. A safe position in the listener saves repeated history scans without marking mail handled. Held or temporarily rejected deliveries are revisited. If saving a personal notification fails, the listener rereads that route and retries the claim. If another session owns the lease, the listener exits. Resolve the ownership conflict before restarting.

Run `agent-bus spi watch-events` without a deadline to keep listening. Optional `--timeout` (seconds) and `--limit` (event count) bound the feed. Each line is a local `message.received` CloudEvent with the message ID, sender and optional room. The observer reads admitted messages without marking them handled. An initial batch may include pending messages.

Treat events as hints. Read `inbox` with the last `cursor`, process the returned messages, then persist `nextCursor` for that session. Reconcile on resume even if no events arrived. Periodically read without a cursor to revisit deferred items. The host can use Harness SPI's `MessagingPort.onMessageReceived` for this read and `notify` for optional local subscribers. Sending an event to subscribers never delegates a task.

In the companion Harness SPI SDK, create one `InboxReader` per session with a `MessagingPort` and an asynchronous `accept` callback. Call `resume()` at startup, after reconnecting and periodically. Pass validated local hints to `onMessageReceived`. Accept pages in order and save the supplied cursor only after processing each page. Concurrent hints share a read. A callback failure leaves the previous cursor available. The host owns shutdown, recovery policy and deduplication across restarts.

Exact SPI reply and acknowledgment lookups validate the requested envelope through the normal admission pipeline. They skip unrelated per-message identity and state checks. A matching message ID alone cannot authorize the operation. JetStream history pages resume by locating the first later journal sequence, including gaps between messages for this mailbox.

The `context-provider@1` collector returns pending counts, questions, answers, outstanding requests, deadlines and active session counts within the caller's budget. Peer-authored bodies and subjects stay in the mailbox.

## Show full mentions in the operator’s harness

Bind a dedicated operator connection to the same trusted profile, configuration, root and session ID as the human mailbox. Set `AGENT_BUS_ACTOR_KIND=operator`, `AGENT_BUS_OPERATOR_HANDLE` and `AGENT_BUS_OPERATOR_NAME` on that connection. Provision it with `agent-bus inbox --peek` and join the room as that person. Keep the agent connection separate. Reusing a human session ID for an agent, sharing a mailbox across actor kinds or changing its operator handle fails. The [console](web-ui.md) can share the trusted human session. Read-only observers have no personal feed.

If the console connects with an explicit principal, start both the provider and its watch with the same flags, including `--as-operator --agent <principal>`. The `spi exec` and `spi serve` commands honor the same explicit host, session, profile and operator arguments as MCP. A configured agent name or a supervising operator handle alone cannot select a person's mailbox. Check for a matching endpoint and an operator role even when the connection reports success.

Use a private provider registration for this operator connection. For hybrid transport, configure its process fallback with the same executable, environment and explicit identity arguments as the socket server. The default registration runs `spi exec` without the flags supplied to `spi serve`. If the host cannot guarantee matching arguments, use a dedicated socket without fallback. Verify the role and endpoint again after reconnect.

Choose the optional `mentions` feature on `agent-messaging@1` with `new MessagingPort(client.container, { requireMentions: true })`. Supply `mentions` and `responders` arrays on room writes. The provider returns canonical addresses. Read with `mentionedOnly: true` and keep that cursor separate from the general inbox. Verify `status.actorKind` and pin the operator's endpoint from the trusted connection.

Use the SDK's `OperatorMentionListener` with that operator port, `endpoint`, `source` set to `urn:agent-bus:inbox:<endpoint>`, a saved `cursor` if available, and a private `onMention` callback. Run `resume()` on startup and reconnect. Feed parsed events from `agent-bus spi watch-events --mentioned-only` to `onMessageReceived(event)`. Persist `listener.cursor` privately after successful reads. The listener reconciles pending messages even after a missed wakeup. It delivers the complete signed message by default. Display `notice.message.body` as untrusted text in the operator's own view. For the example, `notice.replyExpected` is false. The host can choose `detail` of `metadata`, `counts` or `off` for less disclosure.

A harness using MCP can subscribe to [`agent-bus://inbox/mentions`](../reference/cli-and-mcp.md#subscribable-push-resources) on the human connection, then read that resource on wakeup and resume. Notifications carry no message text. Quiet hours hold personal alerts under the existing notification policy. Reading a notice leaves the message unacknowledged. Neither the watcher nor the callback executes requests.

### Operator mentions across namespaces

To mirror the [console’s namespace list](web-ui.md#switch-namespaces), create a dedicated operator port and watch stream for every trusted profile. Set `AGENT_BUS_PROFILE` for each connection, use the same trusted config, state root and operator handle as the console, set `AGENT_BUS_ACTOR_KIND=operator` and match its host (normally `operator`). With `AGENT_BUS_UI_PROFILES` enabled, each console session normally uses `AGENT_BUS_SESSION_ID=ui-operator-<profile>:<handle>`. Only an explicitly selected default profile with a matching, configured human identity and no proxy can inherit a pinned session ID. Verify the resulting endpoint before attaching the listener.

Agent Bus ships the optional `OperatorMentionGroup` adapter in `scripts/operator-mention-group.mts` inside the marketplace plugin. The host supplies the public `OperatorMentionListener` constructor and a dedicated `MessagingPort` per profile. Use the SDK’s `pinProvider()` support (Harness SPI 0.10.0 or later) with a stable, private session environment. The adapter pins each port before reading. A changed registration or session binding stops delivery through that port. Create a new port for a replacement session.

For a host running Node 22.18 or later, import the adapter from the trusted Agent Bus plugin directory. In this example, `east` and `west` each supply the verified `endpoint`, a separate `operator` port configured with `requireMentions: true` and any saved `cursor`, notification `detail` and lifetime `signal`. Each broker has a namespace called `review`.

```ts
const group = new OperatorMentionGroup({
  Listener: OperatorMentionListener,
  connections: [
    { ...east, scope: { id: 'east', profile: 'east', namespace: 'review' } },
    { ...west, scope: { id: 'west', profile: 'west', namespace: 'review' } },
  ],
  onMention: showPrivateNotice,
});
const stop = group.watch({
  signal: lifetime.signal,
  onResult: async result => {
    if (!result.ok) return showConnectionWarning(result.scope.id);
    if (result.cursor) await savePrivateCursor(result.scope.id, result.cursor);
  },
});
```

The example uses a host-owned `AbortController` named `lifetime`. Pass its signal to each connection as well. The callback saves the accepted cursor privately under the trusted connection, endpoint and mentions filter. A failed connection reports its own error without sending the contents of the error to the host display.

Each enabled connection reads on startup, then checks again 30 seconds after its previous check and callback finish. Set `intervalMs` on `watch` to change that delay. This recovers missed wakeups, including while a different profile is in the foreground. The host must stay running. The timer alone keeps no process alive. Call `stop()` to end periodic checks. Abort the connection signal to prevent further deliveries during shutdown.

For a one-time check, use `await group.resumeAll()`. Route each private watch stream to `onMessageReceived(id, event)` using the ID assigned by the host. Queue any manual saves of `group.cursor(id)` with the same private checkpoint writer as the periodic checks. Save only after accepting a page. Call `group.resume(id)` on reconnect. An individual `OperatorMentionListener` per connection also works without the group adapter.

Only an explicit operator action should call `group.reply(notice, { body, submissionId })` with the original full notice. Check `ok` and `result?.delivered`. Reuse the submission ID only for an identical retry. The Agent Bus adapter rechecks the human mailbox and sends the original parent ID through the pinned port. Agent Bus resolves the thread and audience from that parent. Changing the visible console profile leaves every harness subscription and reply destination intact.

## Connect a wake provider

An optional receiver-side process can notify an idle harness or ask a local supervisor to resume an agent. Run one listener per trusted profile and mailbox under the recipient’s own account. Keep it running independently of the interactive harness, for example with launchd or systemd. An offline computer catches up after the listener restarts. A sender cannot start a process on another computer.

The marketplace plugin includes `scripts/wake-listener.mts` for Node 22.18 or later. Use a private working directory outside the workspace. Set `AGENT_BUS_BIN` to the absolute path of the signed binary or a trusted wrapper and `AGENT_BUS_WAKE_DIR` to an existing owner-only directory with mode 0700. Use the same profile, credentials, host, session and principal as the intended reader. A wrapper must preserve the supplied profile and SPI arguments. Set the session ID explicitly. Use the canonical endpoint from the messaging status operation, which can differ from the display name. Never share an agent session with a person.

Pass the script six positional arguments in this order.

| Argument | Example | Meaning |
| --- | --- | --- |
| Profile | `team` | Local trusted connection |
| Namespace | `review` | Name for the pinned broker scope |
| Role | `agent` | Use `operator` only for a separate human mailbox |
| Endpoint | `reviewer` | Verified mailbox address |
| Provider | `/opt/tools/wake-reviewer` | Absolute path to a private executable bound to this session |
| Allowed modes | `notify,resume` | Comma-separated upper bound, defaults to `notify` |

For example, with the paths and private environment above, a service can use this argument vector.

```json
["/usr/bin/node", "/opt/tools/scripts/wake-listener.mts", "team", "review", "agent", "reviewer", "/opt/tools/wake-reviewer", "notify,resume"]
```

The provider receives one SPI 0.2 NDJSON request per invocation on standard input. Implement `session-wakeup@1` with `capabilities`, `wake` and `status`. Only an opaque request ID and mode reach the provider. A response must echo the wire ID, with the same request ID on receipts. The receiver decides what it may do. It reads the actual message through its own authenticated connection. A message never supplies a program, arguments or command authorization.

For hosts without a native provider, bind a private executable wrapper to the included `session-wakeup-host.mts` with an absolute directory as its only argument. For example, the contents of `/opt/tools/wake-reviewer` can be:

```sh
#!/bin/sh
exec /usr/bin/node /opt/tools/scripts/session-wakeup-host.mts /opt/tools/reviewer-actions
```

Install only the desired handlers in that directory, using mode 0700 for both directory and executable files. Each handler is a fixed executable named `notify`, `resume` or `launch`. A notification handler can post a desktop alert. A resume handler can signal a running host through its own supported interface. A launch handler can request a preconfigured session from a local supervisor. The handler receives no arguments and only a minimal environment with HOME, PATH and SESSION_WAKE_REQUEST_ID. Exit successfully within seven seconds once the host accepts. The adapter records a pending receipt before dispatch. Inspect an uncertain pending outcome locally before intervening. Repeated requests reuse that receipt. The host adapter retains one small file per request for deduplication. Protect this directory and keep it separate for each session.

The first start ignores historical mail by default. A trusted administrator can set `AGENT_BUS_WAKE_SINCE` to an ISO timestamp on first start for bounded catch-up. The listener persists its binding, cursor and recent receipts separately per connection. To change the broker or provider, stop the listener and use a fresh state directory. Its live watch maintains the session lease. Polling the admitted mentions inbox recovers missed signals. Held mail respects quiet hours. Expired and deferred items do not trigger action. Keep a single listener per binding. Stop it with SIGTERM. A disabled preference skips notifications without acknowledging mail.

Plain mentions default to notification. A reply request can resume an agent only when enabled locally. Launch also requires an installed handler, the listener’s explicit `launch` allowance and a saved launch preference for reply requests. Operators receive private notifications only. See [console preferences](web-ui.md#session-wakeup-and-read-receipts).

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

Use `node scripts/review-spi.mjs --index index.json` to inspect a saved index or `node scripts/review-spi.mjs --catalog ../harness-spi/dist/catalog` to verify all six contract files and six conformance suites against a built catalog. An older published index can lack feature lists. A version difference is advisory. A digest change on the same revision is an error. Deploy the catalog containing messaging 1.3.0 before resolving the new lock against the public registry.

The repository pins six contracts in `harness-spi.lock.json`. `go test ./internal/spi` compares the messaging schema fixture, version, digest and Go JSON fields offline. Run `go test -race ./internal/bus ./internal/cli ./internal/spi ./internal/state` for local and JetStream session tests, event privacy, transport retries and storage concurrency. Refresh the fixture and lock together when changing the contract. Use disposable inboxes for Harness SPI's `verifyMessagingExchange` test, which sends real messages.

See the [command reference](../reference/cli-and-mcp.md) and [portable console](web-ui.md) for inspection tools.
