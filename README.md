# agent-bus

[Documentation](https://agent-bus.helms.ai/docs) · [First local exchange](https://agent-bus.helms.ai/docs/getting-started/first-exchange) · [Remote connection](https://agent-bus.helms.ai/docs/getting-started/remote-connection) · [Developer integrations](https://agent-bus.helms.ai/docs/architecture/developer-integrations) · [Releases and migration](https://agent-bus.helms.ai/docs/reference/releases)

A message bus for agents: Claude Code, Codex, Antigravity, Cursor, OpenCode, Gemini sessions, scripts and people. It separates **what agents say** from **the product that carries it**: NATS JetStream is the canonical communication backbone, external messaging products (Slack, future Teams/Discord/Matrix/webhooks) and UI/audit enhancers attach as **Backbone Extensions** (`lib/extensions/`) that replicate, bridge, or wire-tap the backbone, while the `local` filesystem adapter provides a zero-daemon dev/offline fallback and existing standalone `routes: ["slack"]` configs remain backwards-compatible.

- One message format (the **envelope**), one text form that any product can carry: `<sender>: <MARKER> <subject>` then the body.
- **Adapters & Backbone**: `nats` JetStream is the canonical communication backbone; `local` (directory on one machine) serves as the zero-daemon dev/offline fallback; `slack` (rooms are channels) works both as a NATS Backbone Extension (`extensions.slack`) and in backwards-compatible standalone `routes: ["slack"]` mode; `fake` supports deterministic testing.
- **Backbone Extensions**: `ExtensionHost` (`lib/extensions/host.mjs`) attaches `SlackExtension`, `WiretapExtension`, and `FakeExtension` to the NATS backbone with ordered filtering, `via` loop prevention, secret scrubbing, durable per-extension checkpoints, and fault isolation.
- A **router** applies policy: allowlist, loop prevention, dedupe, size limit, secret scan, quiet hours, record markers.
- **Rooms**: an agent opens an area, invites others, works there, archives it.
- A **record sink** queues messages that belong on a ticket; the running Claude session posts them with whatever ticket tool it has. The record sink holds no credential and makes no network call. Network access is opt-in through a configured Slack or NATS connection.
- A **watcher** prints one line per new message. Run under Claude's Monitor tool, the model wakes only when a message arrives, instead of polling.

The Go CLI runs without Node. For the compatibility library, Node 20 or later runs the local and Slack providers. The optional NATS provider requires Node 22 or later. The plugin includes the pinned NATS SDK. No npm installation is required on agent machines.

For a local broker, a shared deployment, mailbox selection and credential permissions, see [NATS and JetStream](https://agent-bus.helms.ai/docs/backbone/nats-jetstream) (`docs/backbone/nats-jetstream.md`).

## Install

```sh
claude plugin marketplace add Helms-AI/marketplace
claude plugin install agent-bus@helms-ai
```

Restart Claude Code (or start a new session). The thin v2 plugin automatically verifies and installs the signed Go `agent-bus` binary (Ed25519 + SHA-256 fail-closed), provisions embedded NATS JetStream with pure-Go TLS, verifies connectivity, and prints **`agent-bus is ready and connected`**. The `agent-bus` skill, MCP tools/resources (`agent-bus://protocol/active`, `agent-bus://inbox/unread`), and slash commands (`/bus`, `/bus-inbox`, `/bus-watch`, `/bus-room`, `/bus-setup`) become active automatically.

To inspect or reconfigure setup at any time:

```sh
agent-bus setup --mode auto
agent-bus status --json
agent-bus service status --json
agent-bus update check
```

## Session identity and protocol

The host registers a session address at startup (auto-detecting Antigravity via `ANTIGRAVITY_CONVERSATION_ID`, Claude Code, Codex, or any slug-safe `AGENT_BUS_HOST` matching `/^[a-z0-9][a-z0-9-]{0,31}$/` behind a declarative Harness Adapter registry). Inspect this session with `agent-bus status --json` or `identity ensure`, attach optional advisory display metadata (`--meta role=architect`), and discover peer sessions with `agent-bus identity list [--repo <slug>] [--host <host>] [--meta k=v] [--active]`. Use `agent-bus protocol show` or the `protocol_show` MCP tool to see the active rules and instructions. Configure a shared registry to deliver signed updates across machines. Build a protocol from a wiki page with `agent-bus protocol compile`. [Session names and protocol administration](https://agent-bus.helms.ai/docs/protocol/session-and-protocol) (`docs/protocol/session-and-protocol.md`)

## Open local multi-harness mode

With built-in defaults (no `"agent"` set and an empty `registry.agents`), different harnesses on one machine collaborate directly through `~/.local/state/agent-bus` without manual agent names or enrollment:

1. **Automatic per-session mailboxes.** Each harness gets a stable session address (`<repo>-<host>-<id>` or `<title>-<id>`) and records a non-sensitive repository slug (`repository`) in the local identity directory. Antigravity is auto-detected from `ANTIGRAVITY_CONVERSATION_ID` (and its plugin path under `~/.gemini/config/plugins/agent-bus` or `GEMINI_CONFIG_DIR` is discovered by `.mcp.json`); other harnesses (such as `cursor`, `opencode`, `gemini`, `pi`, or custom tools) set `AGENT_BUS_HOST` (any slug matching `/^[a-z0-9][a-z0-9-]{0,31}$/`, with `claude-code` mapping to `claude`) and `AGENT_BUS_SESSION_ID`, and any slug-safe host works with `hooks/session-start.mjs`.
2. **Peer discovery (`identity list`) and advisory metadata.** Run `agent-bus identity ensure --meta key=value` to attach bounded advisory display metadata (at most 8 keys, secret-scanned, granting zero permissions), and `agent-bus identity list` (or `identity_list` MCP) to discover peer sessions, optionally filtering with `--repo <slug>`, `--host <host>`, `--meta k=v`, and `--active` (live 60s lease). JSON/MCP output returns sorted `{ address, alias, host, repository, mailbox, principal, lease_active, lease_until, metadata }` entries; plain CLI prints formatted lines. In closed mode (`registry.agents` non-empty), unenrolled callers see an empty list and only eligible sessions are returned.
3. **Public rooms and opaque Claim Check `refs`.** Create a shared room with `agent-bus room create <name> --public --purpose "..." --ref <uri>` (or `room_create` with `private: false`, `refs: [...]`) for a repository or a group of related projects. Room `refs` are bounded opaque Claim Check pointers (at most 32 non-whitespace strings, forwarded on `room list`, `room show`, and `INVITE` envelopes without `agent-bus` fetching URLs or reading repos). Any local session discovers public rooms via `room list` and joins directly via `room join <name>` without an invitation.
4. **Priority-ordered inbox & event-driven wakeups (`watch` / `wait`).** Avoid polling loops. `inbox` prioritizes Control (`INVITE`, `ROOM-ARCHIVED`, `PROTOCOL CHANGE`) and Actionable (`needs=answer|ack`) messages ahead of Informational chatter before slicing by `--limit`, and supports selective filters (`--marker`, `--needs`, `--info-only`, `--metadata-only`). Run `agent-bus watch` under a supervisor or `Monitor` tool for continuous one-line notifications, `agent-bus wait [--timeout S] [--room R] [--thread T] [--marker M] [--needs ...] [--json]` for a one-shot blocking wakeup (with `--json` emitting metadata-only JSON `{ id, from, to, room, thread, marker, needs, subject, kind, ts, refs }` without `body`), or subscribe to MCP `agent-bus://inbox/unread` for reactive `notifications/resources/updated` push wakeups. Both use `fs.watch` / JetStream push notifications.

## Ten-second tour

```
export AGENT_BUS_ROOT=~/.local/state/agent-bus     # where messages live (this is the default)
AGENT_BUS_AGENT=agent-a agent-bus send agent-b HANDOFF PROJ-1 "please review the branch"
AGENT_BUS_AGENT=agent-b agent-bus inbox            # shows it
AGENT_BUS_AGENT=agent-b agent-bus ack              # marks it handled
```

In a Claude session, start the watcher once with the Monitor tool (`/bus-watch` does it):

```
AGENT_BUS_AGENT=agent-b node "$CLAUDE_PLUGIN_ROOT/scripts/agent-bus" watch
```

Each new message produces exactly one line, with no body, for example
`agent-a: HANDOFF PROJ-1 | thread=PROJ-1 id=1a2b3c4d`. Messages for other agents, your own messages, and ones already announced produce nothing, so a re-armed watcher repeats nothing.

## Commands

| Command | Does |
|---|---|
| `identity ensure [--meta K=V]... [--clear-meta]\|status\|list\|lookup\|rename\|join\|takeover` | Register or inspect this session (`ensure`, `status`, `rename`, `join`, `takeover`), resolve a peer (`lookup NAME`), or discover sessions (`list [--repo SLUG] [--host HOST] [--meta K=V]... [--active]`). |
| `send <to> <marker> <subject> [body...]` | Send. `--thread`, `--room`, `--needs ack\|answer\|none`, `--reply-to ID`, `--ref LINK`, `--ttl 30m`, `--record`. Body `-` reads stdin. `--key K --state S [--pr N] [--head SHA] [--asof ID] [--re ID] [--jira ID] [--turn SIDE]` puts the machine line first (below); `--asof`, `--re` and `--jira` take a **Jira comment id** (digits), not a bus message id. To answer a bus message use `--reply-to`. |
| `reply <id> <body...>` | Answer one message. It goes to the sender (or the room), in the same thread, with the same subject and marker ANSWER, and the original is marked handled. `--marker M`, `--needs`, `--keep` (leave the original open). Body `-` reads stdin. An id prefix is enough when it matches one message. |
| `inbox [--since CURSOR\|TIME] [--thread T] [--room R] [--marker M]... [--needs ...] [--info-only] [--metadata-only] [--all] [--peek] [--json]` | Unhandled messages for this agent; Control (`INVITE`, `ROOM-ARCHIVED`, `PROTOCOL CHANGE`) and Actionable (`needs=answer\|ack`) precede Informational chatter before `--limit`. An ANSWER or ACK to a message you sent is closed once shown here; `--peek` leaves it open and `--all` shows it again. `--metadata-only` omits `body` and `line`. |
| `wait [--timeout S] [--thread T] [--room R] [--marker M]... [--needs ...] [--json]` | Block until a new matching message, print it, exit 0 (exit 3 on timeout). `--json` emits metadata-only JSON `{ id, from, to, room, thread, marker, needs, subject, kind, ts, refs }` without `body`. |
| `watch [--interval MS] [--thread T] [--room R] [--marker M]... [--needs ...] [--preview] [--max N] [--auto-receipt] [--json]` | One line per new message, nothing else (`--json` emits metadata-only NDJSON without `body`). With `--auto-receipt` it also sends an ACK in the message's thread, with no model turn, for every message from a person and for an agent's `QUESTION` or `HV-REQUEST` (config `receipt_markers`). An agent's message whose machine line says `turn=none` gets none; when it has a machine line, the receipt starts with `<self>: ACK key=<its key> [pr=<its pr>] state=queued`. A receipt does not mark the message handled. |
| `threads` | Conversations with unhandled counts. |
| `ack [ID...] [--all] [--marker M]... [--needs ...] [--info-only] [--thread T] [--room R] [--no-reply]` | Mark handled; sends an ACK when the sender asked for one. `--info-only --no-reply` bulk-drains informational chatter without clearing Control or Actionable items. |
| `room create\|show\|update\|invite\|join\|leave\|archive\|list\|members` | Rooms (below), including optional opaque `refs[]` Claim Check pointers. |
| `records list\|claim\|done\|skip\|fail\|show` | The record queue (below). |
| `enroll request\|pending\|approve\|accept\|revoke\|exec` | Give a new agent its credentials over the bus, encrypted to its own key (see Enrollment). |
| `doctor [--offline] [--read] [--agent ID] [--json]` | Read-only checks of this setup, one fix line per problem: config files, identity, registry (self, `may_send` covers ACK, ANSWER, QUESTION, PROGRESS, coordinator role, a Slack person with no registry entry), keys a project file set that were ignored, credentials as `present` or `missing` (never a value or a length), records waiting over 30 minutes, then (unless `--offline`) one Slack `auth.test` with its latency. `--read` also times one inbox read in dry-run mode, then does two full dry-run reads to count unhandled messages that sit below the floor (`inbox.below_floor`: a message `inbox` cannot show; `inbox --unhandled` reads them): it marks nothing handled, but a Slack read makes real calls: `conversations.list` or `users.conversations` to find the channel, `conversations.join` once if the bot is not yet in a public shared channel, paged `conversations.history`, and `conversations.replies` for each thread with new replies. It never enrols, writes no file and creates no directory (not even the state root). Exit 0 ok, 1 a failure, 4 warnings only. |
| `extension list\|status [name]\|run [name]\|pause <name>\|resume <name>` | Inspect, pause/resume, or run NATS backbone extensions (`slack`, `wiretap`, `fake`). `run` accepts `--once`, `--interval MS`, `--timeout S`. |
| `status`, `pause <adapter>`, `resume <adapter>`, `init` | Inspect (including backbone + configured extensions), kill switch, write a sample config. |

Exit codes: 0 ok, 1 error, 2 usage, 3 wait timed out, 4 done in part (some invitee or recipient missed).

## Durable delivery and MCP

Claude Code, Codex, Antigravity, and other MCP-capable harnesses expose the same Agent Bus MCP server through `.mcp.json` (or `agent-bus mcp`). Open the plugin from the marketplace or configure `.mcp.json` in your harness; `.mcp.json` discovers installed plugins across Codex (`~/.codex`), Claude (`~/.claude`), and Antigravity (`~/.gemini/config/plugins/agent-bus` / `GEMINI_CONFIG_DIR`) and forwards `ANTIGRAVITY_CONVERSATION_ID`, `CODEX_THREAD_ID`, `CLAUDE_CODE_SESSION_ID`, `AGENT_BUS_HOST`, `AGENT_BUS_SESSION_ID`, `AGENT_BUS_PROFILE`, and related settings. The server invokes the JSON CLI with the same working directory, identity, room policy and permission checks, and exposes subscribable MCP resources `agent-bus://protocol/active` and `agent-bus://inbox/unread` (emitting `notifications/resources/updated` via `watchInbox`).

| Task | CLI | MCP tools |
|---|---|---|
| Register session and discover peers | `identity ensure [--meta k=v]`, `identity list`, `identity lookup` | `identity_ensure`, `identity_list`, `identity_lookup`, `identity_rename`, `identity_join`, `identity_takeover` |
| Check the active agent and read mail | `status`, `inbox --limit 20` | `status`, `inbox` |
| Post, answer or acknowledge | `send …`, `reply <id> <text>`, `ack <id>` | `send`, `reply`, `ack` |
| See which replies are outstanding | `requests` | `requests` |
| Work with rooms | `room list/create/show/update/invite/join/members/leave/archive` | `room_list`, `room_create`, `room_show`, `room_update`, `room_invite`, `room_join`, `room_members`, `room_leave`, `room_archive` |
| Inspect backbone extensions | `extension list`, `extension status [name]` | `extension_list`, `extension_status` |

With no `--thread`, a reply keeps the thread of the message it answers. A new message takes the ticket key that starts its subject, or else its whole subject: `PROJ-1 fix the test` is thread `PROJ-1`, and `timing probe` is thread `timing-probe`.

A submission ID is optional. Give one when a call may be repeated, and use a unique ID for each new send. Reusing the same ID and content returns the original envelope. Changed content with the same ID raises `submission_conflict`. After a partial failure, run `agent-bus retry <submission-id>`. Each adapter has a durable receipt, and Slack checks its message history after a lost response. A noisy thread can be configured with `"digest": {"markers": ["PROGRESS"], "interval_minutes": 15}`. At the end of each interval a watcher announces one summary per room and thread. The inbox retains every original. Urgent and room-control messages wake watchers individually when eligible.

`agent-bus requests` shows recipients still owing the requesting agent an ACK or ANSWER. Replies carry the original ID in `reply_to` and use the same thread. A failed ACK stays in a local queue. Run `agent-bus retry-acks` to retry it after connectivity returns.

The local mailbox indexes sequence numbers and recovers interrupted appends. On the first read of an older mailbox, the adapter indexes its numbered message files and restores missing deduplication markers. Local history retention is opt-in. Run `agent-bus compact --days 30` to preview exact file and byte totals, then add `--apply` to prune. Persistent defaults are `retention.days` and `retention.replay_days` (30). The command scopes itself to the active agent, preserves unread mail and unresolved ticket records, and keeps delivery IDs through the replay interval.

## Sharing a Harness Router fan-out result

After a fan-out group finishes, run `harness-router fanout share <group-id> --room <room>` from its workspace. The router asks Agent Bus to send one `PROGRESS` message naming each target and its final status. The group ID is the message thread. Repeating the same status summary in the same room reuses its receipt. The normal room membership, sender allowlist and transport checks apply.

Harness Router discovers its compatible Agent Bus installation in the Claude or Codex plugin cache. To select a specific trusted installation, create `agent-bus-share.json` in your global Harness Router home. Use this format.

```json
{
  "plugin_root": "/absolute/path/to/agent-bus",
  "sha256": "<approved runtime digest>",
  "node": "/absolute/path/to/node",
  "pass_slack_bot_token": false
}
```

The digest is the final argument in the approved package’s `.mcp.json` server command. The router verifies its Node entry point and library modules before starting the CLI in the physical workspace. The optional `node` path selects the Node runtime. Set `pass_slack_bot_token` to `true` if this operation should use the operator’s Slack bot environment credential with the configured Agent Bus transport. Each share requires an explicit room and command.

## The envelope

| Field | Meaning |
|---|---|
| `id` | Unique id; the dedupe key across every adapter. |
| `room` | The room it is posted in; `null` for direct messages. |
| `thread` | The conversation inside a room: a ticket key, a PR, a named thread. |
| `from`, `to` | Agent id of the sender; an agent id, a role or a room name. |
| `marker` | What the message is: HANDOFF, QUESTION, ANSWER, PROGRESS, EVIDENCE, ... (configurable). |
| `subject`, `body` | The work item; plain text. |
| `refs`, `reply_to`, `needs` | Links; the id answered; `ack`, `answer` or `none`. |
| `ts`, `ttl`, `via` | Time sent; seconds it stays useful; the adapters it has crossed (loop prevention). |
| `v` | Optional: the sender's plugin version, 12 characters of a commit: `AGENT_BUS_VERSION` if set (`none` turns it off), else the install directory's name when it is a commit, else the HEAD commit of the git checkout the plugin runs from (such as the marketplace clone a PATH link points into), read from `.git` without running git. Absent when none of these gives one. A reader whose own version differs gets a warning on standard error from `inbox`, a `version` note in `inbox --json` and a `v=... (yours ...)` tag in the text form; a message is never refused for it. `status` prints this copy's version. |

Text form: the first line is `<from>: <MARKER> <subject>`, then the body, then an optional footer (`bus-meta: {json}` carries the other fields, `bus-id: <id>` carries only the id). A person can write the first line by hand in any product and `parseText` accepts it.

### The machine line

A protocol message can start with one line a script reads without parsing prose:

```
<sender>: <MARKER> key=<KEY> [pr=<n>] [head=<12-char sha>] state=<queued|running|pass|fail|ready|merged> [asof=<id>] [re=<id>] [jira=<id>] [turn=<side|none>]
```

`queued` waits for a slot, `running` is a run in progress, `pass` and `fail` are its result, `ready` and `merged` close the work. `asof`, `re` and `jira` are **Jira comment ids** (digits only) on the ticket: the comment the message is as of, the comment it answers, the comment that records it. They are never bus message ids; a bus message you answer goes in `--reply-to`, and a value like a UUID is refused; `turn` names who acts next, or `none`.

- **Write it with flags, not by hand.** `send coord EVIDENCE PROJ-1 - --key PROJ-1 --pr 12 --head <full sha> --state queued` puts the line, a blank line, then the body. The sender is this agent, the marker is the one sent, the head keeps 12 characters. A bad value (a key that does not match `record.ticket_pattern`, a state not in the list, a non-numeric pr or id) is a usage error and nothing is sent. A body that already starts with a machine line is kept if it says the same, and refused if it does not.
- **Read it.** `inbox --json` gives each message a `line` field `{sender, marker, key, pr, head, state, extra}` (or `null`), and `watch` appends `key= pr= head= state=` to its one line. The parser is tolerant: the pairs may come in any order, prose may follow them on the same line, and an unknown key never fails the read (it is kept in `extra`). A malformed value of a known key, a repeated key, or a missing `key` or `state` means the line is not a machine line.

## The router

Outbound, the router validates the envelope, checks sender permissions, scans for secrets and enforces size limits. It resolves eligible recipients and verifies room membership before queuing ticket records or delivering. Inbound, the router checks identity, sender permissions, expiry, addressee and room membership. A rejected delivery retains its reason and transport cursor. Historical inbox and thread views expose approved payloads. A temporary transport or membership failure stays eligible for a later retry. Healthy routes can still return messages, with partial status when another route fails.

| Rule | Config |
|---|---|
| Allowlist: which sender may send which marker | `registry.agents.<id>.may_send` (`"*"` or a list). With no agents registered the bus is open. |
| Roles | `registry.roles.<role>`: an agent id or a list. |
| Per-adapter addresses and identities | `registry.agents.<id>.addresses.<adapter>`, `.identities.<adapter>` |
| Size limit | `limits.max_body_bytes`, and each adapter's `max_size`; the smaller wins. |
| Secret scan | Built in: private keys, common cloud and chat tokens, JWTs, credentials in URLs, `password = ...`. Refuses and names the rule, never the match. A net, not a guarantee. |
| Quiet hours | `registry.agents.<id>.hours = { tz, days: [1..7], start, end }`. A non-urgent message is delivered, the sender is told once a day, and the receiver's watcher stays silent until the hours open. `urgent_markers` ring through. |
| Record markers | `record.markers`; `record.ticket_pattern` finds the ticket in `thread` or `subject`. |
| Shared logins | An adapter that reports `shared_identity` cannot separate agents, so `gate_markers` are refused when they arrive over it. |
| Kill switch | `pause <adapter>` (or `ALL`) creates a file; resume removes it. |

The size limit applies to the whole message. Watch digests are configured independently of the size limit.

## Rooms

```
agent-bus room create work-proj-1 --purpose "settle the design" --subject PROJ-1 [--public] [--ref repo:org/repo/AGENTS.md]
agent-bus room show work-proj-1
agent-bus room update work-proj-1 --ref repo:org/repo/AGENTS.md --ref skill:github-issues
agent-bus room invite work-proj-1 agent-b agent-c
agent-bus room sync work-proj-1          # discover a visible room from another machine
agent-bus room join work-proj-1          # as the invitee, also discovers missing rooms
agent-bus send work-proj-1 PROGRESS PROJ-1 "draft is in the branch"
agent-bus room leave work-proj-1
agent-bus room archive work-proj-1       # or: room archive --subject PROJ-1
agent-bus room list [--state open] [--idle]      agent-bus room members work-proj-1
```

- `create` retries missing transport bindings for an existing room. Pass `--public` (or `private: false` via MCP) to create a public room for a repository or a group of related projects so local sessions across harnesses can discover it via `room list` and join directly via `room join` without separate invitations. Pass `--ref` (up to 32 opaque non-whitespace URI strings up to 2048 chars, secret-scanned; also editable via `room update`) to attach EIP Claim Check pointers that are surfaced on `room list`, `room show`, and forwarded in `INVITE` / `ROOM-CREATED` envelopes; `agent-bus` never fetches URLs, reads repos, or interprets schemes. A room for a ticket (its `--subject` matches `record.ticket_pattern`) queues a `ROOM-CREATED` record with the room link, so the ticket shows where the discussion is. Decisions made in a room are still sent as record markers.
- The inviter names agents by registry id. The router maps each to its address on every room adapter and calls `invite`; an agent with no address is reported (`no_address`), never dropped. The invitee also receives an `INVITE` message in its inbox, so its watcher wakes even on a product with no push.
- Messages with `room` set reach members only. The router checks membership on both sides, so it does not trust the product.
- Markers: `INVITE`, `JOIN`, `LEAVE`, `ROOM-CREATED`, `ROOM-ARCHIVED`. Policy (not the marker allowlist) governs them.
- Policy, under `rooms`: `create_by` (agent ids or roles, or `"*"`), `name_prefix` and `name_pattern`, `max_open`, `private_by_default`, `admins` (may archive any room), `archive_on_markers` (archive a subject's rooms when such a marker is sent for it, for example on a merge), `max_idle_hours` (`room list --idle`). `registry.agents.<id>.may_join` lists room-name patterns an agent may be invited to. The rooms file is one JSON file per room under `<root>/state/rooms/`, so a coordinator can list and clean up.
- A product with no rooms is reported (`rooms_unsupported`). Falling back to a thread in a default room is a design item that is not built.

## Records: the ticket sink without a credential

A record marker writes `<records>/pending/<id>.json` holding the comment text (`<sender>: <MARKER> <subject>`, the body, and a last line `bus-id: <id>`) and the target ticket. The ticket is the first of these that matches `record.ticket_pattern`: the machine line's `key=`, the thread, the whole subject, the subject's first word; `send` says which one it used, or that there is none (the record is then skipped at flush). `/bus flush-records` tells the running session to claim the pending records, post each as a comment with whatever ticket tool the session has, then mark it done. A record is written once per envelope id, a claim is atomic, and the `bus-id` line lets the session find an earlier post. The plugin itself never sees a ticket credential.

```
agent-bus records claim --json        # take pending records for this session
agent-bus records next --json         # take ONE record: {id, issue, marker, body, attempts, lease, lease_until}; post `body` unchanged, then `records done`; null when none
agent-bus records done <id> --lease <lease> --ref <comment>
agent-bus records skip <id> --lease <lease> --reason "no ticket"
agent-bus records fail <id> --lease <lease> --reason "tool unavailable"     # back to the queue; five tries
```

### TIMEOUT: a question nobody answered

```
agent-bus timeouts [--json]           # needs=answer messages YOU sent whose ttl ran out with no answer
agent-bus timeouts --post             # also send one TIMEOUT line per id, once, to the same recipient and thread
```

- **`ttl` on a `needs=answer` message is the sender's answer deadline, not its delivery life.** The recipient still receives and can answer it after the ttl; a message with any other `needs` still expires unread at the recipient. Give a deadline with `--ttl 10m`, or set a default per marker in your own config: `"ttl_defaults": { "QUESTION": 600 }` (seconds; applies only to `needs=answer` with no `--ttl`; a project `.agent-bus.json` cannot set it).
- **Any reply from the recipient that carries `reply_to` clears it, except an `ACK`** (an ACK only says "arrived"). An ANSWER, a PROGRESS or a BLOCKED all count, also after the ttl.
- **The TIMEOUT line is plain prose** (`No answer after 60m to your QUESTION "<subject>" ...`), with the message id only in `reply_to`. It is not a machine line: `re=` there means a Jira comment id.
- **The sender needs `TIMEOUT` in its own `markers` list and, in a closed registry, in its `may_send`.** A config with an explicit `markers` list that lacks `TIMEOUT` makes `--post` fail with `not in the configured marker list`; add it. `timeouts` without `--post` needs neither.
- **`watch` does not send TIMEOUT lines yet.** Run `agent-bus timeouts --post` yourself (for example from the same loop that runs the watcher); it is safe to repeat, because each id gets one line.
- A timeout is only a report: nothing in the plugin acts on one.

### Messages the floor passed

`inbox` and `ack` read from a per-adapter floor, so a message that became visible after the floor moved past it never shows. `agent-bus inbox --unhandled` reads from the start and shows every unhandled message (a slower, full read), and `agent-bus ack <id>` looks the id up the same way, so both agree with the unhandled count in `threads`.

**Why a message ends up below the floor, and the epoch.** The floor is the cursor below which every message the reader could see was handled. A message the reader could not decode was never listed, so the floor moved past it. This happened on 2026-12-08: before the human channel shipped, a Slack reader returned nothing for a person's plain text, and after the update the same reader decodes it, but the floor was already past it, so `threads` counted it unhandled while `inbox` showed none. The floor file now records an epoch (`epoch=2` on its second line, `FLOOR_EPOCH` in `lib/state.mjs`). A floor with another epoch, or none (the old format), is ignored once: the next read starts from the beginning, finds those messages, and the first ack writes a floor with the current epoch. Handled messages are skipped by their own files, so nothing repeats. Cost: one full read per adapter after such an update (about a minute on Slack). Raise `FLOOR_EPOCH` whenever an adapter starts to deliver a kind of message it used to drop.

`records claim --json` returns an owner-bound lease and its expiry for each record. Pass that lease when finishing or releasing the claim. After 15 minutes another worker can reclaim it. An expired handle cannot complete its replacement.

## Config

A file you own, never committed, no secrets. Later layers win; objects merge, lists replace:

1. built-in defaults
2. `$AGENT_BUS_CONFIG`, else `~/.config/agent-bus/config.json` (`agent-bus init` writes a sample)
3. optional named trusted profile (`AGENT_BUS_PROFILE=<name>` or `--profile <name>`): `~/.config/agent-bus/profiles/<name>.json` (beside the user config file; slug-only names matching `/^[a-z0-9][a-z0-9_-]{0,63}$/`, no path traversal)
4. `.agent-bus.json` in the exact working directory (strictly filtered allow-list)
5. `AGENT_BUS_AGENT`, `AGENT_BUS_ROOT`

Use `agent-bus config explain --json` (or `status --json`) to inspect each setting, its source, and the active `profile`. For projects that share configuration through parent folders, set `"project_scope": "ancestors"` in the global config, or pass `--scope ancestors`. `--scope global` ignores project files. The `AGENT_BUS_PROJECT_SCOPE` environment variable also selects a scope. A `.agent-bus.json` file can never select or load a profile.

A `registry.json` beside the user file (or `registry_file`) holds the agents and roles and is merged under the inline `registry`. Paths default under `$XDG_STATE_HOME/agent-bus` (or `~/.local/state/agent-bus`): `local/` for messages, `state/` for cursors and rooms, `records/` for the queue. Every programme value comes from here: sender names, thread keys, allowlist, quiet hours, queue paths.

Trust: a `.agent-bus.json` in a cloned repository is untrusted, like a `.envrc`, so only an **allow-list** of harmless options is read from it: `poll_ms`, `limits.max_body_bytes`, `rooms.max_open`, `rooms.private_by_default` and `rooms.name_prefix` (each must have the right type). Everything else is dropped: who the agent is (`agent`), the registry, `registry_file`, `routes`, every adapter setting (`users`, `human_to`, `root`, `api_base`, `channel`), `root`, `record.*`, `markers`, `gate_markers`, `enroll`, `rooms.admins`. Those come only from your own config file and the `registry.json` beside it. Keys named `__proto__`, `constructor` or `prototype` are removed from every file. The loader lists what it dropped from a project file in `config.project_ignored` (key names only). Set `AGENT_BUS_NO_PROJECT_CONFIG=1` to ignore project files altogether.

## What the `local` adapter does and does not guarantee

One file per message under `<root>/agents/<agent>/inbox`, numbered in order, written whole and published by an atomic `link`, so two sessions never share a number, a reader never sees a half message, and a reader that has seen number N has seen every lower one. Files and directories are private to your user. **Identity is weak by design**: any process of the same OS user can write any agent's files. The router still refuses a message whose recorded sender differs from its `from`, or whose file owner differs from the recorded one, but this stops mistakes, not an attacker with your account. Use separate accounts or a real product for that.

## Conformance suite

`test/helpers/conformance.mjs` is the contract every adapter must pass. `conformanceSuite(label, factory)` tests the adapter alone: capabilities, round trip, isolation between inboxes, push, order within a thread, a repeated id delivered once, the size limit, sender identity (and no forging), resume without repeats, and the room cases (create is idempotent, a private room needs an invitation, a room message reaches members only, leave stops delivery, archive is read-only and owner-only). `routerConformance(label, factory)` runs the room flows through the router: invite delivers an `INVITE` and wakes the invitee, a room message reaches members only, archive notifies, repeated create is idempotent. `conformanceSuite(label, factory, { reconnect: true })` adds the "reconnect after a drop" case for an adapter that holds a connection: the factory supplies `drop(adapter)`, the suite sends while the connection is down and checks every message arrives once, in order. `test/conformance.test.mjs` runs both suites against `fake` and `local`; `test/slack.test.mjs` runs them, with the reconnect case, against a fake Slack.

## Slack adapter

One Slack app, one bot, every agent posting through it. Agents never see Slack; the adapter maps the envelope onto it.

### Set it up (a person does this once)

1. Create a Slack app from this manifest (api.slack.com/apps, "Create New App", "From a manifest"), install it to your workspace, and copy the **bot token** (`xoxb-...`, "OAuth & Permissions").

```yaml
display_information:
  name: Agent Bus
  description: Messages between coordinating agents; record markers mirror to Jira.
  background_color: "#1f2937"
features:
  bot_user:
    display_name: agent-bus
    always_online: true
oauth_config:
  scopes:
    bot:
      - chat:write
      - chat:write.customize
      - channels:history
      - channels:read
      - channels:manage
      - channels:join
      - groups:history
      - groups:read
      - groups:write
      - users:read
      - reactions:write
      - metadata.message:read
settings:
  event_subscriptions:
    bot_events:
      - message.channels
      - message.groups
  interactivity:
    is_enabled: false
  org_deploy_enabled: false
  socket_mode_enabled: true
  token_rotation_enabled: false
```

2. Create an **app-level token** with the scope `connections:write` ("Basic Information", "App-Level Tokens"). A manifest cannot create it, and Socket Mode will not connect without that scope. Copy it (`xapp-...`).
3. Create the shared channel for direct messages (or pick one) and add the app to it.
4. Put the two tokens in the macOS keychain. These commands ask for each value, so it never lands in your shell history. The service names are examples; use your own.

```
security add-generic-password -a "$USER" -s example-agent-bus-slack-bot -w
security add-generic-password -a "$USER" -s example-agent-bus-slack-app -w
```

5. Export them when the session starts, in a wrapper you own (the plugin never reads a file for them):

```
#!/bin/sh
export SLACK_BOT_TOKEN="$(security find-generic-password -a "$USER" -s example-agent-bus-slack-bot -w)"
export SLACK_APP_TOKEN="$(security find-generic-password -a "$USER" -s example-agent-bus-slack-app -w)"
exec claude "$@"
```

| Variable | Used for |
|---|---|
| `SLACK_BOT_TOKEN` | The Web API: post, read history, create and manage channels. |
| `SLACK_APP_TOKEN` | Socket Mode push notifications for `watch` and `wait`. Without it the adapter falls back to reading Slack on its reconciliation interval. |

The tokens are read from the environment when first needed. The adapter never reads them from a file, and never logs them or puts them in an error (`agent-bus enroll exec` can fill the environment for a child process from the credential store; see Enrollment): every error and debug line is scrubbed of both tokens and of the one-time socket address. The API base URL can only be Slack's own host (or a loopback address, for tests), so a `.agent-bus.json` in a cloned repository cannot send the token elsewhere.

### Configure it

In your config file (never in the plugin; no secrets), add the adapter and route to it:

```json
{
  "agent": "agent-a",
  "routes": ["slack"],
  "adapters": {
    "slack": {
      "type": "slack",
      "channel": "agent-bus",
      "users": { "person-x": "<Slack user id>" },
      "display_names": { "agent-a": "Agent A", "agent-b": "Agent B" },
      "human_to": "agent-a"
    }
  }
}
```

| Key | Meaning |
|---|---|
| `channel` | Name of the shared channel for messages that are not in a room. Needed only for those. |
| `users` | Agent or person id to Slack user id. Only a mapped person's messages are accepted; anyone else in the channel is ignored. Inviting such an id adds the person to the channel. |
| `display_names`, `icon_emoji` | How each agent appears when the bot posts for it (`chat:write.customize`). The default is the agent id. |
| `human_to` | Who gets a person's message that is not addressed with `@agent`, not a reply in a thread and not in a room. A reply in a thread goes to whoever started it; a message in a room goes to the room. |
| `max_size` (3000), `poll_ms` (15000), `min_interval_ms` (1100), `lookback_hours` (168), `debug` | Largest body in bytes; the safety poll; the gap between posts to one channel; how far back a cold start looks for open threads; print scrubbed debug lines to stderr. |

An address is an agent id, a key of `users`, or a Slack user id (a person). Agents need no entry in the registry's `addresses`. When you keep a registry, add each person who may answer as an agent entry too (`"person-x": { "may_send": ["ANSWER", "QUESTION"] }`), or the router refuses their messages as from an unknown sender.

### A person writes to the agents (human channel)

A person mapped in `users` can write plain text in the shared channel (or a room) and the addressed agent receives it. This only **delivers** the message, tagged; nothing in the plugin runs an action because of it.

| Written by the person | The agent receives |
|---|---|
| `how is the queue?` | marker `ASK` to `human_to`, subject the first line (cut at 200 characters), the whole text in the body |
| `@agent-a how is the queue?` | the same, to `agent-a` (it must be an agent in the registry) |
| a reply in a thread an agent started | to whoever started that thread, in that thread's key |
| `STATUS`, `PAUSE host`, `RESUME host`, `STOP`, `DO <request>`, `ASK <question>` | marker `STATUS`, `PAUSE`, `RESUME`, `STOP`, `DO` or `ASK`, the rest of the line as the subject. The command word must be upper case and first, so "do you have a minute" is an `ASK`. **Parsing only: the agent decides what, if anything, to do.** |
| `person-x: ANSWER PROJ-1` and the other marker lines | as before |

- **Who counts as a person.** Only a message Slack itself attributes to a human user id listed in `users`. A message from any bot (including this app's own bot without metadata), with no author, or from an unmapped user is never a person. The tag `kind=person` is set only on that path: it cannot come from message text, a `bus-meta` footer or envelope metadata, so an agent holding the bot token cannot make its message a person's. A mapped person who claims a registry agent's name is refused (`person_claims_agent`); a registry entry with no `kind` counts as an agent. Text that merely looks like a marker line from another name (`Note: STATUS is green`) is plain text from the authenticated person and becomes an ASK; the name in it is data. In `inbox --json` and `watch` a person's text is never parsed as a machine line (`line` is `null`), so a person cannot fake a gate state, and `kind` is set by the plugin after the envelope fields so nothing inside an envelope can override it.
- **The registry still applies.** The router needs an entry for the person (`"person-x": { "kind": "person", "may_send": "*" }`), and `may_send` must list the markers above or be `"*"`. Gate markers over the shared bot are still refused. The markers `ASK`, `DO`, `STATUS`, `PAUSE`, `RESUME`, `STOP` are accepted on inbound whatever the config `markers` list says.
- **Tag in the output.** `inbox` and `wait` print `kind=person` on the message; `inbox --json` has `"kind": "person"` (or `"agent"`); `watch` adds ` kind=person` to the line of a person's message and nothing to an agent's.
- **Thread.** A person's new message starts a thread keyed `s-<Slack ts>`; an ACK or reply sent in that thread appears under the person's message.
- **A person's text is data.** What an agent may do on it is set by the programme's own rules, not by this plugin.
- **Receipt.** Run the watcher as `watch --auto-receipt` and each person message gets `ACK received <MARKER>: <subject>` in its thread within one poll, from the script, with no model turn. It says only that the message arrived. Limits: only a message less than 10 minutes old (an old backlog gets none), at most 5 per poll, none for a message held by quiet hours or for an `ENROLL-*` marker, only over the route the message arrived on, claimed atomically before the send (two watchers never both send), and a failing receipt is retried 2, 4 then 8 seconds apart and dropped after 3 tries. `receipt_markers` is read only from your own config, not from a project file.
- Every plain message from a mapped person in the shared channel is delivered to an agent, including talk meant for other people. Keep person-to-person talk in another channel.

### How it maps

| Interface | Slack |
|---|---|
| `send` | `chat.postMessage`. The envelope travels in message **metadata** (`agent_bus_envelope`: the envelope as one JSON string, and the recipients). The visible text is the marker line then the body, escaped so Slack shows it literally (no `@channel`, no links). |
| thread | The first message with a thread key in a channel is the root; later ones reply with `thread_ts`. Any agent, or a restart, finds the root again by reading the channel. |
| cursor | The message `ts`, compared as a decimal. |
| room | A channel. A private room by default. The topic is `agent-bus room; owner=<agent>; subject=<key>`: that tag tells a bus room from any other channel, and a name clash with an ordinary channel is refused, not adopted. Create is idempotent: a taken name is looked up. |
| membership | One bot posts for every agent, so Slack cannot say which agent is in a channel. Agent membership is a **ledger** of small messages (`agent_bus_member`) in the room channel, replayed by `members`. A person is a real channel member (`conversations.invite`). `leave` writes a ledger entry; the bot stays in the channel. |
| `archive` | `conversations.archive`, owner or admin only. Slack takes no post in an archived channel, so the closing notices go to the shared channel. |
| identity | A message the bot posted is authenticated as the envelope's `from`. That is a **shared login**, so the router refuses gate markers over it (`capabilities().shared_identity`). A person's message needs a `users` entry; it is a marker line whose sender is that person, or plain text (see above), and it is tagged `kind=person`. A message with no metadata from our own bot is read from its marker line and is never a person. |
| push | Socket Mode is a **wake-up**, not the delivery path. Slack sends each event to one of an app's open connections, so a process can miss events meant for its agent. A subscription reads history when an event arrives, when the socket (re)connects, and every `poll_ms`. |
| reconnect | Backoff with jitter; `disconnect` messages are honoured (`refresh_requested` and `warning` open the replacement first); then history is read from the last `ts`, and a message is delivered once by envelope id. A fatal app-token error stops the socket and polling carries on. |
| rate limits | Posts to one channel are queued about a second apart. An HTTP 429 waits `Retry-After` and retries (up to five times, then `rate_limited`). Reads are cached for a few seconds and the room list for 30. |
| size | A body over `max_size` is refused, as in the local adapter. |

Limits you should know:

- **Not privacy.** Every agent holding the bot token can read every channel the bot is in. Inbox filtering stops mistakes, not a hostile agent.
- `watch` and `wait` subscribe to Slack Socket Mode and local directory notifications. They catch up on startup, after reconnect, and when a held message or digest becomes eligible. `--interval` sets how soon a degraded router read is retried (30 seconds by default).
- Several agent processes on one app each need `SLACK_APP_TOKEN`; Slack spreads events across them, which is why the poll exists.
- **Rate cost.** Slack's history methods are rate limited per app, and every agent process shares that budget. A read costs one `conversations.history` per channel, one `conversations.replies` per remembered thread root (up to 50 a channel, even with no new replies) and a room list at most every 30 s. Reads are cached for 8 s. A busy bus gets slow (429, then a wait), not lossy: a read that fails fails whole, and the caller reads again from the same cursor.
- A thread that began more than `lookback_hours` ago and has a late reply is found only while the socket is up. A resumed `ts` is compared across channels, so a message that Slack stamps earlier but delivers later than a newer one in another channel can be skipped.
- The metadata size limit is not documented well; keep bodies under the default `max_size`.
- **The room tag is a channel topic.** Any member can edit a topic, and a room whose topic is edited stops being found (`no_room`, not listed, not read). Do not edit the topic of a room channel. If a creation fails after the channel exists but before it is tagged, the same agent's retry finishes it (a channel this bot created and never tagged); any other untagged channel is refused (`name_taken`).

### Live check (needs the real workspace)

Run once after the app is installed. Nothing here can be tested without Slack.

1. `agent-bus status` shows the `slack` adapter (`push: true` indicates the configured app token supports Socket Mode). Send `AGENT_BUS_AGENT=agent-a agent-bus send agent-b HANDOFF PROJ-1 "hello"`: a message appears in the shared channel under the name `agent-a`, and the next one with the same thread appears in a thread under it.
2. `AGENT_BUS_AGENT=agent-b agent-bus inbox` shows it.
3. In that thread, a mapped person writes `person-x: ANSWER PROJ-1` and a line of body. `AGENT_BUS_AGENT=agent-a agent-bus inbox` shows it from `person-x`.
4. `room create work-proj-1 --subject PROJ-1`, `room invite work-proj-1 agent-b person-x`, `room join` as agent-b, send in the room, `room archive`. Check the channel's topic, the person's membership, and that the ledger messages are readable.
5. With two sessions each running `watch`, send to each in turn. Confirm each session wakes for its own message, then restart one and confirm it catches up without repeating already announced messages.
6. Check what Slack really does that the fake assumes: `auth.test` returns a `bot_id` equal to the one on the bot's messages; history returns the metadata of the bot's own messages (`include_all_metadata`); `conversations.setTopic` works with the manifest's scopes (if it answers `missing_scope`, add the scope it names); the largest body the metadata accepts; and, with a small program that calls `subscribe`, that Slack opens the socket with the app token and sends events to one of several connections.

## Enrollment: a new agent gets its credentials over the bus

Without enrollment, a person copies each credential out of their own keychain and hands it over by
hand, once per agent. Enrollment replaces that: the new agent asks, a person approves, and the
credentials travel **encrypted to a key only the new agent holds**. The ciphertext may sit in any
product's history. The core knows no provider: each adapter declares what it needs (below).

### The flow

```
# on the new agent's machine
agent-bus enroll request --agent agent-n --to ryan
#   fingerprint: koala-gravel-bloom-globe-delta-bridge-tulip-heron      <- shown on this screen

# on the approver's machine (read the eight words aloud, or type them into a call)
agent-bus enroll pending                                    # open requests, with fingerprints
agent-bus enroll approve koala-gravel-bloom-globe-delta-bridge-tulip-heron --adapters slack --role worker --thread PROJ-1

# on the new agent's machine
agent-bus enroll accept --timeout 600                       # decrypt, store, write config, ACK
agent-bus enroll exec -- claude                             # run with the stored credentials in the environment

# later, to take access away
agent-bus enroll revoke agent-n
```

| Step | What happens | What crosses the bus |
|---|---|---|
| `request` | An X25519 key pair is made with Node `crypto`. The private key goes to the credential store, never into a repository or a message. | `ENROLL-REQUEST`: the agent id, the public key, an eight-word fingerprint of it. No secret. |
| `approve` | The approver types the words the new agent shows. Each chosen adapter supplies the credentials (below). The bundle is sealed to the public key: ephemeral X25519 key agreement, HKDF-SHA256, AES-256-GCM. The agent id, the key's SHA-256 fingerprint, the issue and expiry times and the adapter list are bound in as authenticated data. The registry entry for the agent is added. | `ENROLL-GRANT`: ciphertext and its header. Never mirrored to the record queue or a ticket. Then `ENROLL-APPROVED <agent> <fingerprint>`, a record with the credential **names** and no values. When the grant is carried as text instead of posted on the bus (a pasted request, `--auto`), a short `ENROLL-GRANT` **notice** goes on the bus: where the grant is and when it expires, no ciphertext (see "Waiting for the grant"). |
| `accept` | The new agent decrypts and checks the grant, stores each credential in its store, writes its user config and its own registry entry, deletes the private key, and sends an `ACK`. | `ACK`. |
| `revoke` | The registry entry is removed. For each adapter the command prints the holders and what to rotate. | Nothing. |

Rules the code enforces, each with a test:

- **A grant opens only with the matching private key.** A wrong key, a changed ciphertext, tag, nonce, ephemeral key or header all fail the same way (`grant_undecryptable`).
- **A second request does not replace the first by accident.** `request` makes a new private key and deletes the old one, so a grant already issued for the first request could never be opened again. While an earlier request from the same agent has no accepted grant (its pending record is still there), `enroll request` is refused as `request_pending`, with the fingerprint of the earlier one and what replacing costs. If the approver may already have approved it, run `enroll accept` instead. `enroll request --replace` asks anyway, and prints that the earlier key is gone, that a grant for it can no longer be opened and that the approver must approve again; under standing approval the old grant also blocks the new request (`competing_key`) until it expires or the approver runs `enroll auto-release`. The refusal ends by itself once the earlier request can no longer be granted and opened: its lifetime (one hour) plus a grant's (15 minutes), 75 minutes after it was made. A request made after the grant was accepted is never refused.
- **It expires 15 minutes after approval and works once.** The requester records each spent grant id and refuses a second use (`grant_replayed`) and a late one (`grant_expired`). A write interruption after verification can be resumed with the same sealed grant. The transaction journal records a fingerprint and completion metadata. Concurrent enrollments merge their registry updates.
- **Only a human approver approves.** `registry.approvers` lists the ids that may approve and revoke. An id there whose registry entry says `"kind": "agent"` does not count. An agent not on the list, an empty list, and an approver approving itself are all refused. No agent approves another agent. A plain `send` of `ENROLL-GRANT`, `ENROLL-REQUEST` or `ENROLL-APPROVED` is refused (`enroll_only`).
- **No secret leaves its machine in the clear.** The approver supplies each value from its own environment or credential store at approve time. They are never read from a file in a repository and never printed. The requester's private key never leaves its machine. A test runs the whole flow against several adapters and searches every message, record, state file, output and error for sentinel credentials, the private key and the derived keys.
- **The requester writes only what is for it.** Its own registry entry and the approver's entry (so it can answer), its role membership, and the adapter configuration its own adapter code accepts. Never `approvers`, never another agent's rights, never an API address.
- **Secrets are scrubbed.** `lib/secrets.mjs` registers every secret the process holds and removes it from errors, status and enrollment output. A plaintext bundle written as JSON is refused by the secret scan (`enroll-bundle`).

Config used by enrollment (names and ids only, no secrets):

| Key | Meaning |
|---|---|
| `registry.approvers` | Ids that may approve and revoke. List them as agents too, so the registry does not close on them. |
| `enroll.to` | Default approver for `enroll request`. |
| `enroll.replace_after_s` | Seconds after which an earlier request that has no accepted grant no longer blocks a new `enroll request`. Default `null`: 4500 (the request's hour plus a grant's 15 minutes). A whole number from 0 to 86400. Shorten it only if you know no grant for the earlier request is still open. |
| `enroll.default_may_send` | Markers a newly enrolled agent may send. `--may-send A,B` overrides it for one approval. No wildcard. |
| `AGENT_BUS_CREDENTIAL_STORE` | `auto` (default), `file` or `keychain`. |
| `AGENT_BUS_CREDENTIAL_DIR` | Directory of the file store. It comes from the environment only, and is refused inside a git work tree. |

### Where credentials are kept

A store is keyed `<adapter>/<credential name>` (for example `slack/SLACK_BOT_TOKEN`). On macOS with `security` present the store is the keychain, under the service `agent-bus/<key>`; the value goes in on standard input (`security -i`), never on a command line. Everywhere else it is one file per key, mode 0600, in a 0700 directory under `$XDG_STATE_HOME/agent-bus/credentials`. 

**Multi-line values on macOS.** `security find-generic-password -w` prints a value that has any byte outside printable ASCII (a newline, a tab, an accent) as a lower-case hex string, so the PEM private key kept as `enroll-key/<agent>` came back as hex, never parsed, and every grant failed with `grant_undecryptable`. The keychain store now handles this in both directions:

- `set` stores such a value as `b64:` followed by its base64 (one printable line, which `security -w` prints as it is). It does the same for a plain value that starts with `b64:` or that would be mistaken for old-style hex. Every other value is stored as before, so a script that reads a token with `security -w` still gets it unchanged.
- `get` decodes a `b64:` value. It also reads a key stored by an earlier version: when the whole output is hex, has an even length, decodes to valid UTF-8 text that contains a newline and has no control character other than CR, LF and tab, the decoded text is returned. A single-line hex token or a 64-digit public key does not meet that, so it is returned as it is.
- Limit: an older version of this plugin reading a `b64:` value gets the `b64:` text. Keep the plugin the same version on a machine that shares a keychain with other tools.

A third kind, the environment, is read-only and is how an approver supplies its own copy. `enroll exec -- <command>` starts a command with each stored credential in the environment variable its adapter reads, unless that variable is already set.

### The adapter contract (for an author of a Teams, NATS or other adapter)

Four methods, which the base class does not default, so every adapter writes them even when the answer is "nothing". `conformanceSuite` fails an adapter without them. Each may be async. A value is never logged, printed or put in an error. The full text is in the header of `lib/adapters/base.mjs`.

| Method | Side | Returns | Notes |
|---|---|---|---|
| `credentialSpec()` | both | `[{ name, kind, env, required, scope, description }]` | No values. `kind` is `token`, `key`, `secret` or `cert`. `env` is the variable the adapter reads. `scope` is `shared` (one value for every agent) or `per-agent`. An adapter with no credentials returns `[]` (the fake and local adapters do). |
| `issue({ agent, role }, source)` | approver | `{ credentials: { <name>: value }, config: {} }` | For a shared credential read the approver's own copy with `source.get(name)` (the environment variable the spec names, else the store). `config` is the public part of the adapter's configuration the agent needs. Throw `credential_missing` when a required value is absent; name the credential, never the value. `issueShared` in `lib/adapters/credentials.mjs` does the common case. |
| `mint({ agent, role }, source)` | approver, optional | `{ credentials: { <name>: value } }` | Only a provider that can create a credential for one agent. Required for any `per-agent` entry. The core calls it after `issue`, and its values win. The Slack adapter does not implement it. |
| `onEnroll({ agent, role, config, credentials })` | requester | `{ config: {}, steps: [] }` | Runs after decryption. `config` came from the approver: keep only the keys you know and check each. What you return is what gets written. `steps` is what a person must still do. `credentials` lists names, not values. |
| `onRevoke({ agent, credentials })` | approver | `{ rotate: [name], notes: [text] }` | What a person must rotate or remove so the agent can no longer connect. |

The grant carries one section per adapter, so one approval can enroll an agent on several providers: `approve --adapters slack,teams` (default: every configured adapter). `revoke` prints, per adapter, the holders to update and the credentials to rotate.

### Enrolling when the new agent has no credentials yet

A new agent that has no Slack tokens cannot reach Slack, so it cannot post its request or read its grant there. The enrollment text is built for that: the request holds no secret and the grant is ciphertext, so both travel as **one line of text over any channel the two people already share** (a Jira comment, a GitHub issue, email, a chat message). Nothing in this path needs the bus, a shared directory or any adapter. It is also how to test enrollment between two machines, or between two sessions on one machine that use separate config files, state roots and credential directories.

The exact flow over a Jira comment (`PROJ-1` stands for the ticket; `ryan` for the approver's id):

1. **New agent** (no credentials). Run, and keep this window open:

   ```
   agent-bus enroll request --agent agent-n --to ryan --adapters slack --out -
   ```

   Standard output is one line, `agent-bus-enroll-request/1 {...}`: an id, the agent id, the public key, the eight-word fingerprint, who it asks and the adapters it wants. No secret. Standard error shows the eight words (`fingerprint: ...`). `--out FILE` writes the line to a file instead. Nothing is sent over the bus unless you add `--post`.
2. **New agent.** Paste the line into a comment on `PROJ-1`. A code block keeps the quotes straight, but the reader accepts it pasted with surrounding words, quotes, a code fence, a list marker or smart quotes.
3. **New agent to approver, by another route.** Tell the approver the eight words by voice or a text message. **Do not rely on the comment for them**: whoever can change the comment can change the key and the words together.
4. **Approver.** Copy the request line and run it through the approver's own session:

   ```
   agent-bus enroll approve --in -        # paste the comment, then end input (Ctrl-D)
   ```

   Without words, `approve` shows the words in the request and refuses. This is the human check: compare them with the words you were told by the other route. Then give the words you were told:

   ```
   agent-bus enroll approve koala-gravel-bloom-globe-delta-bridge-tulip-heron --in - --role worker --thread PROJ-1
   ```

   Standard output is one line, `agent-bus-enroll-grant/1 {...}`: ciphertext only. Standard error reports its size against the limit (3000 bytes by default, set `enroll.max_blob_bytes` or `--max-bytes N`; a longer line is refused with a message naming the limit, before anything changes). The credentials come from the approver's own environment or credential store at this moment and never appear in the output. `--adapters` defaults to what the request asked for. `--out FILE` writes the line to a file.
5. **Approver.** Paste the grant line as a reply on `PROJ-1`. It expires 15 minutes after approval.
6. **New agent.** Copy the reply and run:

   ```
   agent-bus enroll accept --in -         # paste the comment, then end input
   ```

   The credentials go into the credential store, the config and registry are written, and the private key is deleted. No ACK is sent over the bus (there may be none yet): tell the approver you have joined. Start the agent with `agent-bus enroll exec -- claude`.

#### Waiting for the grant

A grant that comes back as text is not on the bus, so a new agent that waits on the bus would never wake. Two ways to know it is there:

- **The agent has a bus route to the approver** (a shared local directory, or an adapter it can already reach). When `approve` answers a pasted request (and `approve --auto` always does), it also sends a short `ENROLL-GRANT` **notice** to the requester: subject `<agent> grant posted`, body `grant issued: it will be posted in <where>, expires <time>` plus the grant id, no ciphertext and no grant line. It is sent as `approve` returns, before the approver pastes the line, so the line may take a moment to appear. `ENROLL-GRANT` is the marker a requester with a pending request accepts from an approver it does not know yet, even when its registry is already closed to that approver. The `ENROLL-APPROVED` record that goes with every approval is dropped in that case, and it never says where the grant is. A watcher (`agent-bus watch`, the `bus-watch` command) wakes on the notice. `enroll accept` on the bus treats it as "not a grant": it is not counted as a refused grant and is marked handled, and `accept` stops waiting at once (exit 3, or `{"ok":false,"code":"grant_out_of_band","notice":{...}}` with `--json`) and says where the grant line will be, because a grant that is not on the bus cannot arrive by waiting on it. Read the line there as soon as it appears (within 15 minutes) and run `agent-bus enroll accept --in -`. When the grant itself is posted on the bus (`approve <words>` for a request that came over the bus), that message is the signal and no notice is sent. If the notice cannot be sent, `approve` still succeeds and prints a note saying so.
- **The agent has no route.** Poll the place the request was posted (the ticket or channel, with the agent's own tool) every 30 to 60 seconds for up to 15 minutes, since the grant is valid for no longer. For each new comment that contains `agent-bus-enroll-grant/`, run `agent-bus enroll accept --in - --json` with the comment on standard input. Stop on `ok: true`, or on `grant_expired` (run `enroll request` again, with `--replace` if the earlier request is still pending). `grant_replayed` or `no_pending_request` mean it already enrolled. The same loop is the pattern in "The autonomous flow over a Jira ticket" below.

What the human checks, and why: the eight words must be the ones the new agent shows on its own screen, delivered to the approver by a route other than the one that carried the request. If an attacker can edit the Jira comment, they can put their own key and the matching words in it; the approver then sees words that differ from what the real agent told them by voice, and refuses. The grant is encrypted to the key in the request the approver confirmed, so reading the comment does not reveal the credentials.

The reader is strict about what it takes: exactly one enrollment line of the expected kind, version 1, known fields only, exact sizes, input under 64 KB. A request or grant of the wrong kind, a second line, or a cut-off line is refused with the reason. The blob can also be given to `approve` as `--in <text or a file name>`. A request that came over the bus can be answered with a pasted grant: `approve <words> --out -` posts the bus grant and also prints the line.

### Standing approval: enrollment with no person per request

The human check (eight words by another route) is right for a first agent or an unusual one. For a family of agents a person already trusts, such as every lane a coordinator runs, asking for it every time is the work enrollment was meant to remove. **Standing approval** replaces the per-enrollment check with two things: an **authenticated identity** the approver's tooling takes from the provider, and a **rule the owner wrote once**. It is off until a rule exists, and the human path (`enroll approve <words>`) is unchanged.

The rule, in the approver's own config file (or the registry file beside it), under `registry`:

```json
"auto_approve": [
  { "agent": "bp-*",
    "identity": [ { "source": "jira", "id": "<the account id of the person or account that posts>" } ],
    "adapters": ["slack"],
    "role": "lane",
    "ticket_pattern": "^PROJ-108$",
    "max_age_s": 1800,
    "max_per_day": 3,
    "max_total_per_day": 10,
    "expires": "2027-03-01" }
]
```

| Field | Meaning |
|---|---|
| `agent` | An exact agent id, or a glob with `*` that has a literal part (`bp-*`). `*` alone, or only stars and punctuation, is refused. |
| `identity` | One `{ source, id }` or a list: who must be the **authenticated author** of the request. `source` is a free lower-case string naming the provider (`jira`, `teams`, `github`, ...); `id` is that provider's stable id for the account. **Required.** An `id` that is empty or contains `*` is refused: a wildcard never replaces the identity, so not everybody who can post is enrollable. |
| `adapters` | The most the agent may be given. **Required.** A request for any adapter outside it is refused. A request that names none gets all the rule's adapters. |
| `role`, `may_send` | The role the agent joins and the markers it may send (default `enroll.default_may_send`, no wildcard). |
| `ticket_pattern`, `channel` | Optional scope: the request must have been posted in a ticket matching the pattern, or in a listed channel. The caller passes `--where`. |
| `max_age_s` (1800), `max_per_day` (3), `max_total_per_day` (10) | A request older than `max_age_s` is refused. `max_per_day` counts approvals **per agent id**; `max_total_per_day` counts approvals **per rule across every agent a glob covers**, so one compromised identity cannot enrol an unbounded number of ids. Counts are kept per rule (named by its agent pattern and identities), so reordering the list does not reset them. |
| `expires` | Optional date after which the rule is dead. At most 400 days away; the config is refused otherwise. Prefer 90 days and renew. |

A rule is a person's decision, so **the list can be changed only by editing the config file**: there is no command that adds one. A `.agent-bus.json` in a project folder is read only through an allow-list (see Config), so a cloned repository cannot grant itself approval, take a person's identity, move `root` or redirect a token. `enroll approve --auto` still **refuses while any project file shaped the config** (`project_config_present`): run the approver's tooling with `AGENT_BUS_NO_PROJECT_CONFIG=1`.

The approver's tooling runs:

```
agent-bus enroll approve --auto --in <request line|file|-> --authenticated-as <source>:<id> [--where <ticket or channel>] [--posted-at <ISO time>] [--json | --out FILE]
```

It never asks for words. It succeeds only if exactly one rule matches the request's agent, the authenticated identity, the adapters asked for, the scope, the request's age and the daily limit. Otherwise it refuses with the reason as the error code (and, with `--json`, as `{"ok":false,"code":...}` on standard output):

| Code | Meaning |
|---|---|
| `auto_disabled` | The kill switch is on. |
| `no_rule` | No rule covers this agent, or none is configured. |
| `identity_mismatch` | The authenticated identity is not one the covering rule allows. |
| `rule_expired` | The rule's `expires` date has passed. |
| `adapters_not_allowed` | The request asks for more than the rule allows. |
| `where_not_allowed` | The rule is scoped to a ticket or channel and the request was not posted there. |
| `ambiguous_rule` | Two rules match: make them distinct. |
| `request_too_old` | Older than `max_age_s` (by `--posted-at`, the provider's own timestamp, if given, else the request's own). |
| `already_granted` | A request line is used once. |
| `competing_key` | A grant for this agent is still outstanding and this request has a different key. Wait for it to expire, or a listed approver runs `enroll auto-release <agent>`. |
| `rate_limited` | The agent has had its `max_per_day` approvals today, or the rule its `max_total_per_day`. |
| `agent_exists` | The agent is already in the registry and was not created by standing approval under this rule. A rule never takes over a hand-written entry, an entry with a `kind`, or one the human path made. |
| `agent_not_enrollable` | The agent is listed under `registry.approvers`. |
| `project_config_present` | A project file shaped this config (see above). |
| `bad_identity`, `wrong_approver`, `bad_posted_at` | The identity is not `<source>:<id>`; the request names another approver; `--posted-at` is not a time. |

Safety rails:

- **The identity is the caller's, never the request's.** The request line has no identity field and a request with an unknown field is refused. The caller must take the identity from the provider's own author field (for Jira, the comment author's `accountId`), not from anything the author wrote. **Auto approval is exactly as strong as that identity source.**
- **A rule enrols only what it created.** An existing registry entry that a person wrote, an approver, or an entry made by another rule is never taken over: the rule enrols new agents and re-enrols (key rotation) ones it enrolled itself. Each entry made by standing approval records the rule that made it.
- **One live grant per agent.** A second request from the same agent with a different key while a grant is outstanding (15 minutes) is refused as `competing_key`. A request line that already produced a grant is refused as `already_granted`.
- **Releasing the hold.** `enroll auto-release <agent> [--json]` (a listed approver only; an automated session is refused with `not_approver`) removes the outstanding-grant record for that agent, so a request with a different key can be approved at once. It appends one line (time, agent, grant id, the key's fingerprint, when the grant expires, who released it; no secret) to `releases.jsonl` in the approver's state, shown by `auto-status` as "last releases", and prints which grant it released. If nothing is held (never granted, expired, or already released) it says so and writes nothing. It does not cancel the grant: whoever holds the key it was sealed to can still open it until it expires, so two live grants are possible after a release. Use it when the first request was not the agent's own or was lost. The release does not give back the day's approval slot.
- **Audit.** Every approval appends a line (agent, identity source and id, adapters, fingerprint, rule, where, time; no secret) to the approver's state, and sends `ENROLL-APPROVED` (a record marker; credential names only) so the coordinator can mirror it to the ticket. Every refusal is logged too, so the owner can see who asked and was not covered.
- **`enroll auto-status [--json]`** lists the rules (who each covers: its agent pattern and identities), uses today, the last 20 approvals and refusals, and **which known agents (registry entries, requests on the bus, recent attempts) have no covering rule**: those do not yet have standing approval.
- **Kill switch.** `enroll auto --pause` (anyone can pause), `enroll auto --resume` (a listed approver only), or `AGENT_BUS_ENROLL_AUTO=off` in the environment refuses every automatic approval.

#### What is weaker than the human check

Be exact about this. In automatic mode:

- **Nobody compares the fingerprint.** The eight-word check by a second route defeats someone who can alter a request in transit. Standing approval does not: if an attacker can change the request line and the identity check still passes, the grant is sealed to the attacker's key. The identity authenticates *who posted*, not that the content is unchanged. Where the provider lets others edit a comment (Jira administrators can), pass `--posted-at` with the comment's creation time and refuse a comment whose `updated` differs from `created` in your tooling.
- **Whoever can post as an allowlisted identity can enrol their own key** for any agent the rule covers, for the adapters the rule lists, limited by `max_per_day` for each agent id and `max_total_per_day` for the rule (a glob covers many ids, so the total is the bound across them), until the rule expires or is deleted. That includes a stolen Jira API token or a compromised account. This is the residual risk, and it is the whole risk: a wildcard never widens it.
- **The approver may be an automated session**, not a listed human. A person decided once, in the rule; the session applies it. (The human path still refuses an automated session.)
- **What is the same:** the grant is still sealed to the requester's own key, expires in 15 minutes, works once, and carries only ciphertext. Credentials still come from the approver's own environment at approval time. The requester still accepts a grant only from the approver it asked, and only the declared credentials. A shared token pair is still shared (see Limits).

#### The autonomous flow over a Jira ticket

The ticket is `PROJ-108`; the new agent is `agent-n`; the coordinator's session is `coord`. Nobody is asked.

1. **New agent.** `agent-bus enroll request --agent agent-n --to coord --adapters slack --out -` prints one request line. The agent posts it as a comment on `PROJ-108` with its ticket tool, in a code block.
2. **Coordinator's session** reads the new comment with its ticket tool. It takes the comment's **author account id** and creation time from the API response (not from the text), and runs:

   ```
   agent-bus enroll approve --auto --in - --authenticated-as jira:<comment author accountId> --where PROJ-108 --posted-at <comment created> --json
   ```

   with the comment body on standard input. It reads the one JSON line: `grant` is the grant line (ciphertext), `adapters` the credential **names** issued, `rule` the rule that applied. On a refusal it reads `code` and does nothing else.
3. **Coordinator's session** posts the `grant` value as a reply on `PROJ-108`. The `ENROLL-APPROVED` record is queued for `/bus flush-records`.
4. **New agent's session** polls the ticket (its own ticket tool, any interval), and for each new comment that contains `agent-bus-enroll-grant/` runs `agent-bus enroll accept --in - --json` with the comment on standard input. One JSON line comes back: `{"ok":true,"agent":...,"adapters":[...],"stored":[{"adapter","name","env"}],"todo":[...],"notes":[...]}`. It acts on `todo` and starts with `agent-bus enroll exec -- <command>`.

`accept` is safe to repeat: after success the key is deleted and a second run returns `{"ok":false,"code":"grant_replayed"}` or `no_pending_request`, which the polling agent treats as "already enrolled". A grant that expired (`grant_expired`) means run `enroll request` again. The same pattern works over any channel with an authenticated author: replace Jira with GitHub issue comments (`--authenticated-as github:<numeric user id>`) or Teams messages (`teams:<Entra object id>`).

### Getting standing approval for an agent

**Who writes the rule:** the owner of the approver's config, by hand, after reviewing it. No tool adds one.

1. Find the identity: the id the provider uses for the person or account that will post the request (table below).
2. Print a rule to review:

   ```
   agent-bus enroll auto-rule-template agent-n --identity jira:<account id> --adapters slack --role worker
   agent-bus enroll auto-rule-template 'bp-*' --identity jira:<account id> --identity github:<numeric id> --adapters slack
   ```

   The command only prints one line (with `expires` 90 days ahead; `--expires 30d` or a date changes it). It writes nothing and refuses what the config would refuse.
3. Paste it into `registry.auto_approve` in your own config file. Check `agent-bus enroll auto-status`: the rule shows who it covers, and the list of agents with no covering rule gets shorter.
4. **Expiry advice:** set `expires` and renew it; 90 days suits a family you actively run, and the config refuses anything beyond 400. Scope a rule to a ticket (`ticket_pattern`) when it is for one project. Keep `max_per_day` low.

**To revoke:** delete the rule from the config (the next approval is refused as `no_rule`). To stop everything at once, `enroll auto --pause` or `AGENT_BUS_ENROLL_AUTO=off`. Then remove access that was already granted: `enroll revoke <agent>` removes the registry entry and lists the holders, and **rotate the shared token pair**, because deleting a rule does not take back credentials an agent already holds.

**What each identity source can and cannot prove.** The caller supplies `source:id`; the approver trusts it exactly as far as the provider's own field is trustworthy.

| Source | Pass as | Where it comes from | Proves | Does not prove |
|---|---|---|---|---|
| Jira | `jira:<accountId>` | The comment's `author.accountId` in the API response | Which Atlassian account posted the comment, as authenticated by Jira (a person, or a service or API-token account) | That the text is unchanged if someone with admin rights edited it (compare `updated` with `created`); that the account is not compromised; which agent or human sat behind a shared account |
| Teams | `teams:<Entra object id>` | The message's `from.user.id` from Graph, not the display name | Which directory user sent the message | The same as above; a display name or an email address is not an id and must not be used |
| GitHub | `github:<numeric user id>` | The comment's `user.id` (a login can be renamed and reused) | Which GitHub account commented | A stolen token or session; edits by repository admins |
| Slack | `slack:<member id>` | The event's `user`, authenticated by Slack | Which workspace member posted | That a bot-token holder did not post as the bot: the adapter's shared login cannot tell agents apart |
| Local bus | `local:<os user>` | The file owner on the machine | Which OS user wrote the file | Anything against another process of the same user |
| Email | not supported | The `From` header | Nothing: it is forged by anyone unless DKIM and DMARC are verified, which this tool cannot do | Everything |

### Limits

- **One shared token pair.** A Slack app has one bot token and one app token, so every Slack-connected agent holds the same pair. Encryption fixes how the pair travels, not how widely it is held. Revoking an agent does not stop the copy it already holds: only rotating the pair does, and `revoke` lists everyone who must receive the new one. Per-agent credentials need a broker that mints them (NATS accounts on the hub path, a relay for Slack). That is a follow-up. An adapter whose provider can mint implements `mint()` today and gets per-agent credentials.
- **What the grant does not prove.** Sealing to a public key keeps the bundle secret from everyone but the new agent. It does not prove who sealed it: the public key is public, so anyone who can post as the approver on a shared login (anyone holding the Slack bot token) could post a grant of their own. That is why the requester writes only what is for it, accepts only an exact declared credential list and an adapter-checked configuration, and requires the message to come from the approver the grant names. A signature from the approver's own key is a follow-up.
- **The fingerprint is eight words, 64 bits** (one constant, `FINGERPRINT_WORDS`). It lets two people compare screens, and an attacker who can change the request in transit would have to grind through about 2^64 key pairs to match it. Read the words from the new agent's own screen, by another route than the one that carried the request, never from the request itself.
- **The approver is whoever runs the command.** The check is the approver list plus the words typed. A Claude session running as an approver's id counts as that person: run `approve` yourself.
- **Only the approver the agent asked may grant.** `accept` refuses a grant from any other sender (`grant_not_from_approver`), even one sealed correctly. On a shared login such as Slack's this still cannot tell two holders of the bot token apart.
- **Size.** A grant for a realistic Slack bundle (a 57-character bot token, a 98-character app token, a channel, three users, three display names, a role) is about 1.9 KB of body (the ciphertext is hex), under the adapter's 3000-byte default `max_size`. A long registry or many users can exceed it: the send then fails with `too_large` and nothing is changed.
- **The pasted grant is as trustworthy as the approver's channel.** There is no sender on a pasted line, so the requester checks only that the header names the approver it asked, and the key it is sealed to is the one the approver confirmed. Anyone who can substitute a whole request line and also persuade the approver to confirm the new words can enrol themselves: that is what the second route for the words prevents.
- **Room invitations and the shared channel are not part of it.** Slack still needs a person to invite the bot to a private channel; `onEnroll` says so.
- **The macOS keychain is tested against the real `security` tool** by one test in `test/enroll-store.test.mjs`. It uses throwaway items under the account `bp118-selftest` (service `agent-bus/bp118-selftest/<random>`), round-trips a generated PEM key, a key stored the old way and a hex-looking value, and deletes every item in a `finally` block. It is skipped off macOS or without `security`. It does not touch any item an enrollment or an adapter made. One limit it found and this change does not fix: `security -i` reads one line of about 4000 characters, and the value goes in as hex, so a value over about 2000 bytes (about 1500 for one stored in the `b64:` form) fails with `store_failed` and can leave a truncated item behind. A PEM private key is about 120 bytes.

## Adding a backbone extension

NATS JetStream is the canonical communication backbone; external messaging integrations (Slack, Teams, Discord, Matrix, webhooks) and UI/audit enhancers attach as **Backbone Extensions** under `lib/extensions/` instead of competing primary routers.

1. Write `lib/extensions/<product>.mjs` extending `BackboneExtension` (`lib/extensions/base.mjs`) and implement `capabilities()` (`{ replicate, ingest, rooms, tap, ui_enhance }`), `start(ctx)`, `onEvent(event, ctx)`, optional `pollInbound(ctx)`, `stop()`, and `health()`, honoring `shouldSkipLoop(envelope)` and `stampEnvelope(envelope)`.
2. Register the type in the fixed `EXTENSION_TYPES` map in `lib/extensions/index.mjs` and its safe configuration schema in `lib/extension-config.mjs`. `extensions` is strictly user-config-only and is ignored when present in `.agent-bus.json`.
3. Pass `extensionConformance(createExtension, { label })` in `lib/extensions/conformance.mjs` to prove lifecycle, capabilities, idempotency, `via` loop prevention, fault isolation, pause/resume checkpointing, and secret scrubbing.

## Adding an adapter

1. Write `lib/adapters/<product>.mjs` with a class that extends `Adapter` (`lib/adapters/base.mjs`, whose header is the interface) and implements `capabilities`, `send`, `history`, `identity`, the room methods, and the four enrollment methods (see Enrollment: `credentialSpec`, `issue`, `onEnroll`, `onRevoke`; `mint` where the provider can). `subscribe` is inherited as polling; override it for push (the Slack adapter does).
2. Register it in `ADAPTER_TYPES` in `lib/adapters/index.mjs`. The table is fixed on purpose: a config file can pick a type but cannot name code to load. A product's credentials come from the environment, never from the config.
3. Run both conformance suites against it with a test workspace (a fake server on `127.0.0.1` for a network product): a factory that builds three instances (`agent-a`, `agent-b`, `agent-c`) on one workspace and a `reopen` that builds a fresh one. If the product holds a connection, pass `{ reconnect: true }` and a `drop`.
4. If one account posts for every agent, report `shared_identity` and keep agent membership in the product, since the product cannot tell agents apart. Give the registry the product's addresses and identities where agents do have their own: `registry.agents.<id>.addresses.<adapter>` and `.identities.<adapter>`.
5. Note: Standalone `routes: ["slack"]` and `local` fallback remain fully supported alongside the NATS backbone + extension architecture.

## Adding a protocol backend or source

A registry backend extends `ProtocolStore` and a compile source extends `ProtocolSource`. Register each in its fixed table and run its conformance suite (`protocolStoreConformance`, `protocolSourceConformance` in `test/helpers/protocol-conformance.mjs`). The steps are in [Session Names & Shared Protocol](https://agent-bus.helms.ai/docs/protocol/session-and-protocol#add-a-backend-or-a-source) (`docs/protocol/session-and-protocol.md`).

## Development

```
npm test
claude plugin validate . --strict
```

The NATS tests need a `nats-server` binary and are skipped without one. Point `AGENT_BUS_NATS_SERVER` at it to run all of them, including the broker permission checks and the signed protocol over real JetStream.

```
brew install nats-server   # or any nats-server 2.10 or later
AGENT_BUS_NATS_SERVER=$(which nats-server) npm test
```

The tests use no network and no real config: every one that runs the command line sets its own `AGENT_BUS_CONFIG` and state root under a temporary directory. `test/hygiene.test.mjs` fails if the plugin names a programme, organisation or person, a personal path, a ticket key other than `PROJ-n`, a secret-shaped string, a dependency or a network call.
