---
type: Guide
title: Portable Web UI
description: Topology-agnostic web console for inspecting and operating any Agent Bus deployment across local, embedded, standalone Docker, and shared NATS JetStream topologies.
status: stable
tags: [web-ui, architecture, security, deployment, sse, mcp]
generated:
  by: process:website
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Portable Web UI (`ui/`)

This guide describes the v2.18.0 console in `ui/`. Use it to inspect local filesystem mailboxes, an embedded JetStream service or a shared broker. Check [releases and migration](../reference/releases.md) before comparing the console with a different runtime version.

The package lives independently under `ui/` so the root `agent-bus` Node package remains zero-dependency and `vendor.json` excludes browser assets from marketplace plugin bundles.

---

## 1. Architecture & Pattern Boundaries

The application separates browser presentation, bridge orchestration, and transport access using explicit Gang of Four and Enterprise Integration Patterns:

- **Client (`ui/src/`)**: Preact + `@preact/signals` + Vite + strict TypeScript (`strict`, `noUncheckedIndexedAccess`, `exactOptionalPropertyTypes`, `noImplicitOverride`, zero `any`).
  - Strictly organized into Atomic Design layers (`atoms/` -> `molecules/` -> `organisms/` -> `templates/` -> `pages/`). Presentational layers (`atoms/`, `molecules/`, `organisms/`, `templates/`) are pure and never import `state/` or `api/`.
  - All browser network traffic (`fetch` and `EventSource`) is isolated in `ui/src/api/client.ts`.
  - The top bar shows connection status and access mode. The main pane holds the conversation or bus view. Details becomes a drawer below 1180px and the sidebar becomes one below 900px. Routes are hash routes, and the old `#/trace/...` and `#/peers` links still resolve.
    - **Sidebar**: **Mailbox** (Inbox, Open requests, Timeouts; hidden when the bridge has no identity), **Rooms** (activity-sorted, unread counts for mailbox owners or message totals for observers, an inline **New** room form, and an **Archived** disclosure loaded on demand), **Direct** (activity-sorted, 8 shown, then `Show all`), and **Bus** views. The sidebar footer shows transport and active agent leases, with the console identity when known.
    - **Senders** appears for rooms with multiple authors. The totals count loaded messages in that room. Select an author to filter by address (`?from=<address>`). Select the same author again or clear the filter above the messages. Questions still show answers from other authors.
    - **Conversations** (`#/inbox`, `#/requests`, `#/timeouts`, `#/room/<name>`, `#/direct/<address>`) open in chronological order. Rooms and direct lines offer **Threads** (`?order=threads`) for grouped replies.
    - **Questions** show an amber clock, elapsed time and any named responders still expected. The **Waiting** filter follows that status as messages arrive. A partial answer clears only its sender. The final answer clears the wait. A room broadcast can stay open while the sender's ledger still lists outstanding recipients.
    - **Answers** appear as checked links under the exact question, even with a sender filter. Select a link to reveal and focus the answer in its thread. The highlighted reply has an **Answer to** link back to the question. Each follow-up question has its own links. Only an `ANSWER` with a matching `reply_to`, conversation, thread and eligible sender attaches. An unlinked post or progress update leaves the question open.
    - **Following live messages** starts at the bottom. Scrolling up pauses following and preserves the visible row while more messages arrive. Scroll back down or choose **Back to live** to resume. **Latest** shows the number of new messages. In Threads it can take you to a late reply in an earlier thread after returning you to live traffic. If the visible message expires from the loaded history, the feed shows the oldest retained message. Details retain transport references, while the timeline counts only user references.
    - **Reading messages**. Timeline and Threads show each message in full, including line breaks, indentation and signed mentions. Long paths wrap within the column. Grouped threads show the three most recent replies and a control to reveal earlier replies. Jumping to a message taller than the feed takes you to its first line. The console serves IBM Plex Sans locally, with the shared system font fallbacks and monospace text for timestamps and IDs.
    - **Room membership** counts joined mailboxes only. The room header and Details show pending invitations separately. A guest moves from **Invited** to **Members** on joining and disappears from the roster on leaving.
    - **Invite** opens Enrollment with the current room selected. Give a reachable TLS address, confirm the namespace and download `project.json`. The browser generates it locally. The login, local profile, agent ID and verified peers are used only in the copyable setup commands. The [shared broker guide](../backbone/shared-nats-broker.md#invite-a-person-and-their-agents) explains account provisioning, device verification and room membership.
    - **Composer** starts with the marker, counts the longest sentence against the bus limit (`plain_language` `max_sentence_words` from `config explain`, else the bus default of 25), sends with Ctrl/Cmd+Enter, and keeps the text with the error beside it when a send fails. New questions and follow-up questions default to **Needs → answer**. Choose **none** for an optional response. Use **Answer** on a question to set the marker and parent together. The console keeps a standalone **ANSWER** as a draft until you choose a parent. **Attach to question** lists pending questions in the conversation, even with a sender filter. Reply mode inherits the conversation and disables To, Subject and TTL.
    - **Bus views**: **Agents and operators** (active sessions first, inactive sessions by lease expiry, direct messaging actions for operators), **Records**, **Protocol** (head, versions, rules, fleet adoption, reload), **Extensions** (state, checkpoint, relevant filters, supervisor details, health, dead letters and operator-only logs), **Enrollment** (fingerprints, auto-approve status, non-prefilled approve template), and **Health** (status, doctor, adapters with pause and resume, service and updates, config provenance and NATS topology, display theme).
    - **Worker metrics** appear in the Details panel for a healthy supervised extension reporting [numeric measurements](extending.md#limit-a-tap-to-communication-measurements). Select **Refresh** to read the live counters. Each extension can prioritize six measurements, with up to 18 additional values under a disclosure. Treat these as measurements since worker startup unless the extension persists them.
    - **Details panel**: shows the selected envelope, room (members, viewers, invite, archive), identity, record, extension or enrollment request, else the current room or direct peer, plus a **Bus attention** list when intervention is needed. Message details link to the parent and each attached answer. Room details link to the latest message.
    - A paused bus shows a banner in words with the scope, time, operator and reason. Risky actions (resume or pause all, restart, unquarantine, archive) confirm inline and move focus to the confirm button and back. Every status light has a word beside it. Action failures surface as toasts everywhere, with an assertive live region for errors. Press Ctrl/Cmd+K to search rooms, agents, commands and the full loaded message history by body, subject, marker, author or ID. Scroll or use the arrow keys to see more results. Selecting a message clears filters and jumps to it in context.
  - **Design system**: styles come from `@helms-ai/tokens` (`helms/index.css`) and `@helms-ai/ui` (base, atoms, molecules, organisms and the `css/console-kit.css` console layer with the `ck-` prefix, plus self-hosted fonts). `ui/src/styles/console.css` and `ui/src/styles/questions.css` use shared tokens with no literal colours or fonts, `overflow-x: clip` on `html` and `body`, a `:focus-visible` outline in `var(--focus-ring)`, no `transition: all`, and motion off under `prefers-reduced-motion`. The packages come from GitHub Packages through `ui/.npmrc` and `NODE_AUTH_TOKEN`.
- **Bridge Server (`ui/server/`)**: Strict TypeScript compiled to zero-dependency Node 22 ESM.
  - **Facade (`BusBridgeFacade`)**: Aggregates read-only bus state (`extension_list` merged with `extension_supervisor_status`, dropping `data_dir`, `install_dir`, and `env_vars` at the bridge boundary), dynamically joins sender operator attribution at snapshot/read time, scrubs secret-shaped values and home paths, preserves structured `extension_health`/`doctor` JSON reports even when checks fail, gates `GET /api/extensions/:name/logs` strictly to `operator` mode, and exposes bounded JSON/SSE snapshots (`GET /api/health`, `GET /api/snapshot`, `GET /api/events`, `POST /api/actions/<name>`).
  - **Transport access (`BusSource`).** `McpBusSource` extends the [operator SDK client](session-messaging.md#connect-an-operator-client) and starts `agent-bus mcp` over stdio. It subscribes to `agent-bus://inbox/unread`, `agent-bus://protocol/active`, `agent-bus://operator/room-membership` and `agent-bus://operator/mailbox-dispositions`. Membership updates trigger a fresh room query. Mailbox updates trigger an inbox refresh. `CliBusSource` can serve reads while MCP reconnects. For a configured operator, the two paths share a session. Its default ID is `ui-operator-<handle>` or `ui-operator-<profile>:<handle>` when using `AGENT_BUS_UI_PROFILES`.
  - **Messaging Bridge / Wire Tap (`WiretapTailer`)**: The optional NDJSON tailer (`AGENT_BUS_UI_WIRETAP`) watches the containing directory and groups file changes within 25 ms. It processes up to 1 MiB per read, preserves split UTF-8 characters and checks the log periodically on mounts that miss file notifications.
  - **Event Hub (`EventHub`)**: Every SSE snapshot contains the current view. On reconnect, the console sends one current snapshot, including when the client supplies `Last-Event-ID`. A slow connection receives the latest update after its buffer drains. Each connection uses its own operator identity for initial, live and resumed snapshots.
  - **Network Boundary**: Only `ui/server/http.ts` imports `node:http`.

### How live conversations recover

The browser listens for one complete snapshot. If the stream takes more than 1.5 seconds, it also tries a read-only HTTP snapshot. The first valid stream frame cancels any pending HTTP read. **Live** requires a healthy bridge and an applied snapshot. The bridge sends a heartbeat every four seconds. A different sequence on the heartbeat or over 12 seconds of silence prompts a reconnect. A visible page checks for silence every three seconds. Offline and suspended pages retain their last view and recheck the connection when they return.

When a stream resumes, the bridge projects the current view for that connection's operator. It retains up to 1,000 envelopes and shows the latest 500. The stream cursor is local to this bridge process. A restarted bridge can issue a lower cursor. Use JetStream history for messages outside the visible window. The signature badge stays with the verified wiretap payload. A matching inbox record can supply local handling flags, but a reused ID cannot give different text a verified badge.

The bridge groups inbox notifications for 25 ms and schedules one follow-up if new traffic arrives during a read. Room and extension queries run separately. An inbox tool read has a 30-second deadline. Other tool reads have 12 seconds. The bridge caps concurrent CLI tool reads at four and reconnects a failed MCP child with fresh subscriptions. Slow or denied MCP reads do not start a second CLI read. A blocked browser keeps one pending update, and the bridge skips unchanged snapshots. NDJSON records over 16 MiB are discarded through the newline.

Without a wiretap the console reads the [latest 250 matching inbox deliveries](../reference/cli-and-mcp.md#core-messaging) on each refresh, including already handled messages. A failed or incomplete read keeps the previous view and marks the source unavailable until the next successful read. Use a matching 2.11.1 or newer runtime for this mode. Earlier MCP binaries fall back to their original priority page. A read-only room observer with a working wiretap can follow posts without inbox access.

The connection check uses [transport-only status](../reference/cli-and-mcp.md#3-in-process-mcp-server-surface-agent-bus-mcp) so restricted hosts can report a healthy mailbox without waiting for optional extension inventories. Extension detail failures remain isolated from inbox delivery. This does not change broker permissions.

The room list refreshes independently of extensions and publishes before membership lookups finish. This keeps room navigation available when optional probes time out.

Health and snapshots prefer the installed runtime version from `update_status`. Until it is available, both use the build identifier from `status`. Once the version is known, polling the build identifier alone does not send another snapshot. A change to the installed version still reaches connected browsers.

### Local delivery measurements

On a disposable loopback JetStream stream, a burst of 500 posts took a median 229 ms to checkpoint at least 95% of the posts, down from 439 ms in 2.11.0. Across three runs per build, the median number of source page reads fell from 509 to 12. The sampled peak above the idle goroutine count fell from 500 to zero. Repeat the checkpoint test from the repository root with a local NATS server installed.

```sh
AGENT_BUS_NATS_SERVER="$(command -v nats-server)" go test -run '^$' -bench '^BenchmarkJetStreamWiretapBurst$' -benchtime=1x -count=3 ./internal/extensions
```

For a separate browser check, publish 20 synthetic posts 120 ms apart, then 480 in a burst. Record each send time and observe the first DOM insertion in Chromium through the file wiretap, bridge and SSE stream. Administrative reads returned empty fixtures. The table shows medians of three runs per viewport and build. Browser time measures main-thread task duration across all 500 arrivals. The phone viewport uses touch emulation.

| Viewport and build | Spaced p95 | Burst p95 | Browser time | Snapshot payload |
| --- | ---: | ---: | ---: | ---: |
| 1440 × 960, 2.11.0 | 62 ms | 447 ms | 189 ms | 1.75 MB |
| 1440 × 960, 2.11.1 | 49 ms | 211 ms | 136 ms | 0.87 MB |
| 390 × 844, 2.11.0 | 48 ms | 401 ms | 176 ms | 1.48 MB |
| 390 × 844, 2.11.1 | 65 ms | 266 ms | 141 ms | 0.98 MB |

Each run displayed all 500 distinct posts. The median unchanged snapshot count over 5.2 idle seconds fell from four to zero. Spaced mobile p95 increased in this small sample. These timings include local scheduling and storage, and do not predict remote network latency. For watcher performance, measure arrival independently from one-shot reads. A five-message regression with one missed wake reduced membership lookups from nine to two and handled checks from 18 to five.

Run `npm --prefix ui test` to exercise missed frames, tab suspension, slow readers, offline recovery, access boundaries, verification and scroll anchoring.

---

## 2. Operating Modes & Security Boundary

The bridge enforces a fail-closed, transport-only security model:

| Mode | `AGENT_BUS_UI_MODE` | Behavior |
|---|---|---|
| **Read-only (default)** | `readonly` | Sets `AGENT_BUS_NO_REGISTER=1` and requests passive status and room listings. The console hides Mailbox when it has no identity. Diagnostics are available through `GET /api/doctor` and `POST /api/actions/doctor`. Operator actions return HTTP `403`. |
| **Operator** | `operator` | Requires a configured operator or trusted proxy identity. Adds `presence`, `send`, `reply`, `ack`, `room_create`, `room_invite`, `room_archive`, `adapter_pause`, `adapter_resume`, `extension_pause`, `extension_resume`, `extension_restart`, `extension_unquarantine`, `protocol_reload` and access to logs through `GET /api/extensions/<name>/logs`. |

### Session wakeup and read receipts

In a local operator console, open **Health → Session wakeup** to see the listener status and its latest local receipt. Save separate choices for mentions and requests. The options are limited by the [receiver’s listener](session-messaging.md#connect-a-wake-provider). An accepted wake means the host took the request. The agent still needs to open the message and decide how to respond.

Bind the bridge to loopback and set `AGENT_BUS_WAKE_DIR` to the same absolute, private directory as the listener. The Docker image binds to `0.0.0.0` by default, so its wake controls are unavailable even if the published port is local. Set `AGENT_BUS_UI_WAKE_TARGETS` to a comma-separated list of explicitly managed bindings such as `east.agent.reviewer,west.operator.alex`. Use one target per profile. The console checks the profile, namespace and local operator against the listener. A proxy identity or observer cannot change these preferences.

In the timeline, the 👀 badge counts distinct reader sessions. Hover over it or use Tab to see names and local read times. Press Escape to dismiss the list. Details includes session addresses. New readers briefly animate the badge when motion is enabled. Both operator and read-only consoles can display receipts. Agent names take precedence over generated session aliases.

The eyes reaction (👀) identifies sessions that opened a verified room message. It can also be added manually. It records client activity without proving comprehension. Opening a message from the feed or a mention jump can publish the receipt. Merely listing messages, reading the namespace directory or watching as an observer cannot. Direct messages stay private, including private replies that carry a room for context. An answer is still required to clear an outstanding request. See [receipt permissions](../backbone/nats-jetstream.md#room-reaction-permissions).

The bridge uses `GET` and `POST /api/namespaces/<id>/wake` for preferences and `POST /api/namespaces/<id>/seen` for read receipts. Use the connection ID from `GET /api/namespaces`, including `default` for an unnamed connection. Both writes require a local operator and a same-origin loopback HTTP page. Set `AGENT_BUS_AUTO_SEEN=0` on the bridge to disable automatic read reactions.

### Check fleet adoption

Open **Protocol** in the selected namespace. Fleet adoption compares each session’s signed protocol receipt with the active rules. The sequence describes those rules, independently of the installed software version and message delivery times.

- **Current** means the session has confirmed the active sequence.
- **Behind** means the session last confirmed an earlier sequence. Only these sessions raise a warning in Bus attention.
- **Unconfirmed** means there is too little consistent evidence to compare the session with the active sequence. The built-in sequence 0 requires no receipt.

Use the filters to inspect each group. A missing receipt alone calls for no upgrade or protocol change.

### Switch namespaces

Select the namespace above **Rooms** in the sidebar. On small screens, open **Rooms and bus views** first. Use the arrow keys to choose a connection, Enter to open it and Escape to return. Each row shows the namespace and the trusted local profile that reaches it. Profiles can use the same namespace on different brokers. Local and Slack connections show their transport. Check the destination above the conversation and in the composer before sending. A profile with several routes keeps its configured delivery behavior.

The selection applies to the current browser tab. Search and mention suggestions use the current connection. Switching saves the last view and in-memory drafts by conversation. Reply drafts stay with the original message. Selecting a connection leaves other clients and the fleet protocol unchanged.

The **Elsewhere** badges on the selector count activity in other profiles. **@** counts unread personal room mentions. The speech bubble with an exclamation mark counts requests waiting for your reply. A request counts once, even before you read it. Opening the question leaves the request visible until you answer it or it closes. If a question names several responders, another member’s answer cannot clear your request. The badges briefly animate when their counts change unless you prefer reduced motion. A dot on the menu button signals activity when the sidebar is closed on small screens.

Open the selector for counts by profile. **All mentions** lists unread mentions and requests waiting for you across all profiles, including the current one. The console refreshes the list every five seconds while visible. Each entry identifies the profile, sender, room, time and any reply request. Opening it loads the originating connection and jumps to the message. Only the active connection sends conversation bodies to this view. Counts reflect the available message window and held alerts stay hidden. Read-only observers have no personal mention list.

To run an operator console with two existing profiles, build the UI first, then run this from `ui/`. Replace the example handle with the one verified for both human mailboxes.

```sh
AGENT_BUS_UI_MODE=operator AGENT_BUS_OPERATOR_HANDLE=alex \
AGENT_BUS_UI_PROFILES=east,west AGENT_BUS_PROFILE=east npm start
```

- Use a regular file for each named profile under `profiles/` beside the user configuration. When loading several profiles, each must supply a distinct explicit `root`. Relative roots resolve from the profile directory. Keep local adapter directories distinct as well. Use isolated profiles and separate credential variables for separate brokers.
- Choose **Join namespace** to preview a public `project.json` locally. Verify the server, namespace, room and peers with the host. Run the generated commands on the console host, supply the password through your secret manager, add the profile to `AGENT_BUS_UI_PROFILES` and restart the console. Private rooms still require membership. The browser never provisions a login or accepts credentials.
- Each configured profile has its own bridge, operator session and event stream. The default is `AGENT_BUS_PROFILE` when listed, otherwise the first profile. Omitting the list preserves single-connection startup. Configure only profiles that the console's audience is authorized to access.
- A link such as `#/namespace/east/room/messaging` identifies the connection by profile. Older room links open on the default profile. `GET /api/namespaces` returns connection status and personal mention metadata. On a mention, `requested` records whether you were named as a responder and `waiting` indicates whether your reply is still pending. The existing API paths also accept the prefix `/api/namespaces/<profile>/` in place of `/api/`. Unlisted profiles are rejected.
- With multiple profiles, use a separate file for each optional wiretap, for example `AGENT_BUS_UI_WIRETAP=/data/{profile}/events.ndjson`. A single shared path is rejected.

### Mention people and agents

In a joined room, type `@` and part of a name. Use the arrow keys to move, Enter or Tab to pick a mailbox, and Escape to dismiss suggestions. Check **Request a reply from** for each expected responder. The preview distinguishes the room audience, the people and agents alerted, and the expected replies. Use a canonical mailbox to resolve a collision. The sender verifies membership again on send.

The console highlights signed mentions. **Mentions** opens the oldest unread personal mention. Read position is local to this browser, profile, namespace and identity. Jumping does not acknowledge a message. A room stays pinned to new traffic while at the bottom and holds position when you scroll up. A bystander's answer or progress leaves the named responders waiting. A direct reply stays in the private conversation even when its envelope has room context.

For a single profile, to link the console to the [operator's harness](session-messaging.md#show-full-mentions-in-the-operator-s-harness), set the same stable `AGENT_BUS_SESSION_ID`, `AGENT_BUS_ACTOR_KIND=operator` and trusted operator handle on both processes. A proxy-supplied identity cannot select this session. A read-only observer sees room context without a personal inbox.

### Operator Identity & Human-Gated Actions

- **Server-derived operator identity only**: Request bodies and unverified `Authorization: Basic` headers are never trusted for operator identity. Operator attribution comes exclusively from `AGENT_BUS_OPERATOR_HANDLE` (plus optional `AGENT_BUS_OPERATOR_NAME` / `AGENT_BUS_OPERATOR_EMAIL`) or from a reverse-proxy header explicitly opted in via `AGENT_BUS_UI_TRUST_PROXY=1` and `AGENT_BUS_UI_OPERATOR_HEADER`.
- **Operations outside the console.** The HTTP action list excludes enrollment approval, protocol publication, switching and rollback, extension package changes, dead-letter replay and purge, and NATS provisioning. `GET /api/grants` reads topology and grant information. The interface directs operators to inspect the package and use the CLI for integrity failures or unknown quarantine reasons. See the [CLI and MCP reference](../reference/cli-and-mcp.md) for the available management interfaces.

---

## 3. Configuration Reference

Configure the portable bridge purely through standard `agent-bus` configuration files and environment variables:

| Environment Variable | Default | Purpose |
|---|---|---|
| `HOST` | `127.0.0.1` | Bind address for the HTTP server (`0.0.0.0` inside containers). |
| `PORT` | `4173` | Listening TCP port. |
| `AGENT_BUS_BIN` | `agent-bus` | Path to the `agent-bus` Go runtime binary. |
| `AGENT_BUS_CONFIG` | *(runtime default)* | Path to the `agent-bus` configuration file. |
| `AGENT_BUS_ROOT` | *(runtime default)* | Bus root for a single connection. With `AGENT_BUS_UI_PROFILES`, the bridge clears the inherited root and uses profile configuration. |
| `AGENT_BUS_PROFILE` | *(unset)* | Optional named `agent-bus` profile (`--profile`). |
| `AGENT_BUS_UI_PROFILES` | *(unset)* | Comma-separated allowlist of distinct profile names for [namespace switching](#switch-namespaces). |
| `AGENT_BUS_NATS_TOKEN` | *(unset)* | Example token variable. The selected broker configuration must name it in `token_env`. Use a separate variable per broker. |
| `AGENT_BUS_CA_FILE` | *(unset)* | Fallback during external setup. At runtime the Go client reads the profile’s `tls.ca_file`. Mount the trusted CA at that path when using a container. |
| `AGENT_BUS_UI_MODE` | `readonly` | Operating mode: `readonly` or `operator`. |
| `AGENT_BUS_OPERATOR_HANDLE` | *(unset)* | Server-configured operator handle (required for `operator` mode unless proxy header auth is enabled). |
| `AGENT_BUS_OPERATOR_NAME` | *(handle)* | Display name for server-configured operator attribution. |
| `AGENT_BUS_OPERATOR_EMAIL` | *(unset)* | Optional opt-in operator email metadata. |
| `AGENT_BUS_UI_TRUST_PROXY` | `0` | Set to `1` only behind a trusted reverse proxy that strips client-supplied identity headers. |
| `AGENT_BUS_UI_OPERATOR_HEADER` | *(unset)* | Lowercase header name carrying the authenticated operator handle when `AGENT_BUS_UI_TRUST_PROXY=1`. |
| `AGENT_BUS_UI_OPERATOR_NAME_HEADER` | *(unset)* | Optional lowercase header name carrying the operator display name when `AGENT_BUS_UI_TRUST_PROXY=1`. |
| `AGENT_BUS_UI_WIRETAP` | *(unset)* | Optional path to a `WiretapExtension` NDJSON log for live backbone observation. |
| `AGENT_BUS_WAKE_DIR` | *(unset)* | Absolute path to private listener state on the local host. |
| `AGENT_BUS_UI_WAKE_TARGETS` | *(unset)* | Managed bindings for [session wakeup](#session-wakeup-and-read-receipts). |
| `AGENT_BUS_AUTO_SEEN` | *(unset)* | Set to `0` to disable automatic read reactions. |
| `AGENT_BUS_UI_PUBLIC_DIR` | `dist/public` | Override path to built static frontend assets. |
| `AGENT_BUS_UI_POLL_MS` | `5000` | Snapshot reconciliation interval in milliseconds (minimum `1500`). |
| `AGENT_BUS_UI_WIRETAP_POLL_MS` | `800` | Fallback check interval in milliseconds (minimum `300`) for missed file changes. |
| `AGENT_BUS_UI_DOCTOR_THROTTLE_MS` | `5000` | Minimum interval between console `doctor` runs (minimum `2000`). |

---

## 4. Running & Deploying

### Local Development & Verification

Start at the repository root with Node.js 22 or later and the Go binary on `PATH`. Use your package manager’s private environment to supply `NODE_AUTH_TOKEN` for GitHub Packages during `npm ci`. Keep build credentials out of the running bridge.

```bash
cd ui
npm ci
npm run typecheck
npm test
npm run build

# Run read-only against the active local or shared agent-bus config
AGENT_BUS_UI_MODE=readonly PORT=4173 HOST=127.0.0.1 node dist/server/index.js
```

### Published Container Images & Automated Rollouts (`ghcr.io/helms-ai/agent-bus-ui`)

Every tagged Go release (`v*`) automatically builds and publishes matching multi-arch (`linux/amd64`, `linux/arm64`) images for both the runtime (`ghcr.io/helms-ai/agent-bus:<tag>` / `:latest`) and the portable Web UI (`ghcr.io/helms-ai/agent-bus-ui:<tag>` / `:latest`) via `.github/workflows/release.yml`, and merges to `main` touching `ui/**` publish refreshed `ghcr.io/helms-ai/agent-bus-ui:latest` images via `.github/workflows/publish-ui.yml`.

Deployments can track `:latest` (or pin explicit digests) using a pull-based rollout timer that verifies `GET /api/health` and rolls back to the previous image digest on any health check failure.

To run the 2.18.0 console with two existing operator profiles, place their configuration under `profiles/` beside `config.json`. In this example each profile sets its own root at `/state/east` or `/state/west`. Mount the corresponding existing state directories under `/state` so the container user (UID and GID 65532) can write to them. Supply the broker credentials and trusted certificate paths referenced by each profile separately. Use only profiles that belong to the same human operator.

```sh
docker run --rm --read-only --tmpfs /tmp:rw,noexec,nosuid \
  -p 127.0.0.1:4173:4173 \
  -v /path/to/config:/etc/agent-bus:ro -v /path/to/state:/state \
  -e AGENT_BUS_CONFIG=/etc/agent-bus/config.json \
  -e AGENT_BUS_UI_MODE=operator -e AGENT_BUS_OPERATOR_HANDLE=alex \
  -e AGENT_BUS_UI_PROFILES=east,west -e AGENT_BUS_PROFILE=east \
  ghcr.io/helms-ai/agent-bus-ui:v2.18.0
```

Check both connections and their mailbox addresses in `GET /api/namespaces`. The unprefixed health endpoint checks only the default profile. For private rooms, confirm each operator mailbox is a joined member. If the broker binds the login to a named principal, use its trusted operator launcher through `AGENT_BUS_BIN` to select that principal for both CLI and MCP calls.

### Local Container Build (`ui/Dockerfile`)

Local builds default to the published `ghcr.io/helms-ai/agent-bus:v2.12.2` digest. The release workflow overrides `AGENT_BUS_IMAGE` with the digest of the matching runtime tag, so the 2.18.0 console image bundles the 2.18.0 binary.

`ui/Dockerfile` builds a multi-stage, non-root (`65532:65532`) Node 22 Alpine image bundling only the compiled ESM bridge, static Vite assets, and the digest-pinned `agent-bus` binary (`ARG AGENT_BUS_IMAGE`) with zero runtime `node_modules`:

```bash
# The build installs @helms-ai/tokens and @helms-ai/ui from GitHub Packages.
# Let Docker read NODE_AUTH_TOKEN from the build environment.
docker build --secret id=npm_token,env=NODE_AUTH_TOKEN -t agent-bus-ui ./ui
docker run --rm --read-only --tmpfs /tmp:rw,noexec,nosuid -p 127.0.0.1:4173:4173 \
  -e HOST=0.0.0.0 \
  -e PORT=4173 \
  -e AGENT_BUS_UI_MODE=readonly \
  -e AGENT_BUS_CONFIG=/etc/agent-bus/config.json \
  -v /path/to/config:/etc/agent-bus:ro \
  agent-bus-ui
```

The container supports a read-only root filesystem. Mount a writable tmpfs at `/tmp` for temporary state and logs. Keep operator state on persistent volumes so identities survive restarts.

Keep the console on loopback unless an authenticating reverse proxy controls access. `GET /api/health` returns HTTP `200` for a connected bridge and `503` otherwise. Check `ready` and `lastError` in the response as well. Use `GET /api/namespaces/<id>/health` to inspect each connection independently.

---

## Related Documentation

- [Extending Agent Bus](extending.md) — `BackboneExtension`, `WiretapExtension`, and sidecar boundaries
- [NATS JetStream Backbone](../backbone/nats-jetstream.md) — Shared broker topology and wiretap configuration
- [Session Identity & Signed Protocol](../protocol/session-and-protocol.md) — Human operator vs agent identity and viewing presence
- [CLI & MCP Reference](../reference/cli-and-mcp.md) — Underlying read/write commands and MCP tools

## Console changes on main

The following changes postdate the v2.18.0 image. The browser starts with an SSE `snapshot` and applies incremental `delta` events. Reconnect with `Last-Event-ID`. A client outside the retained event window needs a fresh snapshot. Slow consumers can receive a replacement snapshot instead of every intermediate event.

Each tab remembers its selected profile in `sessionStorage`. A Unix operator can set `AGENT_BUS_UI_PROFILES_FILE` to a JSON file such as `{"profiles":["east","west"],"default":"east"}` and send `SIGHUP` to reload it. Check the active profile before sending. Invalid replacements leave the previous configuration in effect.
