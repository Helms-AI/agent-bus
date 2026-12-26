---
type: Specification
title: Session Names, Operators & Shared Protocol
description: Harness session auto-detection, collision policies, signed human operator identity and viewing presence, peer discovery, signed protocol bundles, Markdown/Confluence compile & export, and zero-restart route/codec switching.
status: stable
tags: [protocol, identity, operator, presence, sessions, signing, routes, v2.3]
generated:
  by: antigravity/2.5.2
  at: "2026-12-26T16:55:00Z"
stale_after: "2027-06-26T16:55:00Z"
---

# Session Names, Human Operators & Shared Protocol

Run `agent-bus status --json` or `agent-bus identity ensure` (or `identity show`) to inspect the current session address, actor kind (`agent` vs `operator`), supervising operator attribution, repository slug, and mailbox. At startup, Agent Bus normalizes a title supplied by the host (“Design Review” becomes `design-review`). When the host supplies no title, it derives a base name from the repository name and harness (for example, a Codex session started outside Git in a folder named `Brand Sketches` gets `brand-sketches-codex`). The full address appends a short deterministic identifier (`brand-sketches-codex-a3f92bd081`), and a restored session keeps its established address.

## 1. Harness Auto-Detection & Advisory Metadata

Harnesses are identified automatically behind a declarative Harness Adapter registry (`internal/identity/harness.go`):

- **Claude Code:** `CLAUDE_CODE_SESSION_ID` / `CLAUDE_SESSION_ID` or hook context
- **OpenAI Codex:** `CODEX_THREAD_ID` or hook context (with Codex MCP `env_vars` passthrough in `plugins/agent-bus/.mcp.json`)
- **Google Antigravity:** `ANTIGRAVITY_CONVERSATION_ID` or hook context (plugin root under `~/.gemini/config/plugins/agent-bus` or `GEMINI_CONFIG_DIR`)
- **Explicit / Headless / Other Harnesses:** `AGENT_BUS_HOST` (any slug matching `^[a-z0-9][a-z0-9-]{0,31}$`, such as `cursor`, `opencode`, `gemini`, `pi`, with `claude-code` aliasing to `claude`) and `AGENT_BUS_SESSION_ID`

Each session registration also records the non-sensitive `repository` slug (`null` when outside a repository or inside the home directory) and optional bounded advisory `metadata` (at most 8 `key=value` entries, secret-scanned, strictly display data granting zero permissions). Directory readers handle older v2 registrations lacking `repository`, `metadata`, `actor_kind`, `operator`, or `presence` cleanly. Concurrent processes sharing the same session lease (such as a background `watch`/`wait`/MCP lease heartbeat alongside sibling `identity rename`, `--meta`, `clear-meta`, or `presence` commands) merge live directory fields inside the CAS closure so lease renewals stay O(1) without overwriting concurrent identity mutations, and `Lookup` refreshes once on cache miss so long-lived sessions immediately see newly renamed peers.

## 2. Collision Policies & Session Expiry

The default collision policy gives equal names distinct mailboxes. To select another policy, set `identity.collision_policy` in trusted user configuration:

| Setting | When two sessions share a name |
| --- | --- |
| `separate` (default) | Each session keeps its own delivery and acknowledgment state. Use its full address when a lookup is ambiguous. |
| `shared` | Eligible sessions share one mailbox and its read position. An acknowledgment is visible to the other members. |
| `ask` | A conflicting session receives an identity and must choose a name (`identity rename`) or explicitly join an eligible mailbox (`identity join`) before writing. |
| `name` | Every session of one enrolled agent reads one mailbox named after the agent across every device listed in `registry.agents.<name>.identity_devices`. |

### Reach an Agent by Its Name (`collision_policy: "name"`)

Set `"collision_policy": "name"` on every machine — and on the messaging authority — when each enrolled principal has `registry.agents.<name>.identity_devices`:

- `send bob` always delivers to mailbox `bob`, never fails as ambiguous, and succeeds regardless of which of Bob's sessions is running.
- When two sessions of `bob` run concurrently, one of them claims each message.
- Messages sent by any of Bob's sessions come from `bob`, and replies route back to `bob`.
- Each session still keeps its own address for signed protocol receipts; messages sent to that session address also route into `bob`.
- Only a device listed in `registry.agents.bob.identity_devices` can read the mailbox or sign as `bob`.
- A session without a configured agent retains a separate mailbox.

Without `name`, a lookup with multiple matching sessions resolves to the active lease (renewed within the last 60 seconds; note that `wait`, `watch`, and MCP subscriptions renew leases automatically via background heartbeats). When none is active, it resolves to the most recently used session, and is ambiguous only when two leases are active concurrently.

### Registration Expiry (`session_ttl_days`)

A session registration expires 30 days after its lease ends by default. Configure `identity.session_ttl_days` to change this duration, or `0` to retain registrations indefinitely. A returning session re-registers and keeps its address; because dropped registrations cannot verify older signatures, keep `session_ttl_days` longer than unread message retention.

## 3. Discover Peer Sessions & Open Local Mode

In open local mode (when `registry.agents` is empty), sessions across different harnesses share the local state directory (`~/.local/state/agent-bus`) or NATS identity directory (`AGENT_BUS_IDENTITIES`) and discover each other directly:

```sh
agent-bus identity list \
  [--kind agent|operator] [--operator <handle>] [--viewing-room <room>] \
  [--repo <slug>] [--host <host>] [--meta k=v]... [--active] [--json]
```

Each entry returned by `identity list` (and MCP `identity_list`) includes `address`, `alias`, `host`, `repository`, `mailbox`, `principal`, `actor_kind`, `operator`, `presence`, `viewing_room`, `lease_active`, `lease_until`, and `metadata`, sorted by `address`. On remote NATS JetStream directories (`v2.2.7+`), refreshes run in a single scan with bounded concurrency (`16` workers) to avoid sequential WAN RTT bottlenecks.

- **Open local mode (`registry.agents` empty):** Returns all valid, unexpired sessions (excluding provisional `needs_name` rows and untrusted foreign principal claims).
- **Closed mode (`registry.agents` non-empty):** Unenrolled callers receive `[]`, and only eligible enrolled sessions appear.
- **Advisory metadata:** Set with `agent-bus identity ensure --meta role=architect --meta tools=gh,git` (or MCP `identity_ensure` with `metadata`, cleared via `agent-bus identity clear-meta` or `clear_meta: true`). Strictly advisory display data granting zero permissions or lookup precedence.
- **Public collaboration rooms:** Create with `agent-bus room create <name> --public [--ref <uri>]` (or MCP `room_create` with `private: false`). Peers join via `room join <name>`, inspect Claim Check `refs[]` via `room list` / `room show`, and receive wakeups via `agent-bus watch`, `agent-bus wait --json`, or MCP `agent-bus://inbox/unread`. Note that room broadcasts fan out only to currently joined members (pre-join messages are not retroactively delivered on `room join`).

## 4. Human Operator vs AI Agent Identity & Viewing Presence (`v2.3.0+`)

Every directory row carries an **Ed25519-signed** `actor_kind` (`"agent"` by default, or `"operator"` for human operator sessions), optional supervising `operator` metadata (`{ handle, name, [email], [source] }`), and optional live presence (`presence`: `"active"` | `"viewing"`, `viewing_room`: room slug).

### Configuring Your Operator Identity

Operator settings live strictly in user-local `~/.config/agent-bus/config.json` (`0600`) or `AGENT_BUS_OPERATOR_*` environment variables (`AGENT_BUS_OPERATOR_HANDLE`, `AGENT_BUS_OPERATOR_NAME`, `AGENT_BUS_OPERATOR_EMAIL`). Untrusted project `.agent-bus.json` files can **never** set or override `operator`.

```sh
# Interactive: pre-fills name & handle from git config user.name and prompts [y/N] before sharing email
agent-bus identity set-operator

# Scriptable / non-interactive (email is opt-in only via --share-email or --email)
agent-bus identity set-operator --from-git
agent-bus identity set-operator --from-git --share-email
agent-bus identity set-operator --name "Ryan Helms" --handle ryan
agent-bus identity set-operator --clear
```

The same operation is exposed in-process via MCP **`identity_set_operator`** (`name`, `handle`, `email`, `from_git`, `share_email`, `clear`). Interactive `agent-bus setup` also offers git-prefilled operator configuration on first run.

### Automatic Supervising Attribution for AI Agents

Whenever a machine has a configured `operator` identity, every AI agent session launched on that machine automatically signs that supervising `operator` object into its Ed25519-authenticated directory row. Peers and companion UIs can immediately filter agents by human owner (`agent-bus identity list --operator <handle>` or `identity_list { operator: "<handle>" }`).

### Standalone Operator Sessions & Read-Only Viewing Presence

Pass `--as-operator` (or set `AGENT_BUS_ACTOR_KIND=operator`) to operate directly as a human without inheriting any configured AI agent principal:

```sh
# Broadcast read-only observer presence in a room
agent-bus identity presence --as-operator --viewing-room review
agent-bus identity presence --as-operator --clear-viewing

# Watch or wait as an operator (automatically sets presence=viewing and clears on exit)
agent-bus watch --as-operator --room review
agent-bus wait --as-operator --room review --timeout 60

# Inspect live read-only room viewers
agent-bus room viewers review --json
agent-bus room show review --json
agent-bus identity list --kind operator --viewing-room review --json
```

In MCP, use **`identity_set_presence`** (`actor_kind`, `presence`, `viewing_room`), **`room_viewers`**, and **`room_show`** (which returns `viewers[]`). Viewers are **never** added to `room.members` and receive **zero** room message delivery fan-out.

### Ephemeral Core-NATS Room Presence (`<ns>.presence.<room>`)

To avoid JetStream KV write amplification for sub-second room activity, `internal/presence/` provides an ephemeral, drop-on-pressure core-NATS presence channel on `<ns>.presence.<room>` (zero JetStream disk writes):

- **Strictly 3 transport-only states:** `active`, `viewing`, and `composing` (zero cursor coordinates or canvas state).
- **Cryptographic anti-spoofing:** Every frame is wrapped in an Ed25519 `wire.SignedFrame` under domain `agent-bus-presence-v2` (`DomainPresenceV2`) and verified against cached `AGENT_BUS_IDENTITIES` `DirRow` session public keys. `ActorKind` and `Address` are derived strictly from the verified `DirRow` (never trusted from the sender); unsigned, wrong-domain, mismatched-room, or unknown-key frames are silently dropped.
- **Bounded lifetimes & backpressure protection:** Event expiration is capped at `<= 15s`. Publishers enforce a `>= 2s` debounce per `(session, room)`; subscribers enforce a per-sender token bucket (`1/s`, burst `3`) after signature verification and dispatch through a bounded drop-oldest ring buffer (`cap = 64`) so slow consumers never block publishers.
- **Zero-daemon local fallback:** On `routes: ["local"]`, `LocalPresenceAdapter` degrades cleanly to existing `FileDirectory` `viewing_room` metadata with no NATS server required.

### Verified Operator Interjections (`kind: "person"`)

When a human operator joins a room and sends or replies (`agent-bus send --as-operator --to <room> ...`), receiving routers derive `kind: "person"` strictly from the sender's Ed25519-verified directory row (`actor_kind == "operator"`), never from untrusted envelope payloads. This ensures verified human interjections are never confused with AI agent traffic or suppressed by informational filters.

### Headless & Long-Lived Sessions

A host invoked once per message (such as `claude -p` in a loop) would register a new session each run unless given stable coordinates. Export `AGENT_BUS_SESSION_ID` and `AGENT_BUS_HOST` before startup so hooks, MCP, and CLI commands share one session.

## 5. Signed Team Protocols

`agent-bus protocol show` returns the active revision, declarative message rules, optional signed `routes`, optional signed `wire_codec`, and written agent instructions. Every session starts from the packaged baseline revision; an authorized publisher replaces it with a signed JSON bundle, and subscribers verify every subsequent activation against `protocol.public_key_file` with anti-rewind anchor protection.

| Task | CLI (`agent-bus ...`) | MCP Tool / Resource (In-Process) |
| --- | --- | --- |
| Read or reload active instructions | `protocol show`, `protocol reload` | `protocol_show`, `protocol_reload` |
| Initialize publisher Ed25519 keys | `protocol init` | `protocol_init` |
| Compile Markdown or Confluence page | `protocol compile --title T --markdown FILE [--source markdown\|confluence]` | `protocol_compile` |
| Verify a proposed bundle | `protocol validate --in bundle.json` | `protocol_validate` |
| Publish with optimistic lock | `protocol publish --expected REV --in bundle.json` | `protocol_publish` |
| Inspect history & session adoption | `protocol versions`, `protocol status --agents` | `protocol_versions`, `protocol_status` |
| Export active revision as Markdown | `protocol export [--source markdown\|confluence]` | `protocol_export` |
| Switch fleet routes or wire codec | `protocol switch <routes...> \| --clear \| --wire protobuf-v2\|json-v1\|auto \| --clear-wire` | `protocol_switch` |
| Roll back to an earlier revision | `protocol rollback OLD --expected ACTIVE` | `protocol_rollback` |
| Finish an interrupted staged barrier | `protocol resume --expected ACTIVE` | `protocol_resume` |
| Subscribe to live activations | `protocol watch` (or watcher) | Subscribe to `agent-bus://protocol/active` |

All MCP protocol tools execute **in-process** inside `agent-bus mcp` (no CLI subprocess spawning). Two publishers racing on the same `expected_revision` cannot both overwrite head; rollback creates a fresh signed revision while preserving append-only history.

### Example Protocol Bundle

```json
{
  "schema": 1,
  "id": "review",
  "title": "Review handoffs",
  "instructions": "When handing off a review, identify the reviewer and explain what needs their attention.",
  "capabilities": ["message-rules-v1", "instructions-v1"],
  "allow_other_markers": true,
  "fields": {
    "reviewer": { "type": "string" }
  },
  "rules": {
    "HANDOFF": {
      "required": ["body", "fields.reviewer"],
      "needs": "ack"
    }
  }
}
```

Sending a compliant handoff under this protocol:

```sh
agent-bus send --needs ack --fields '{"reviewer":"review-team"}' \
  review-team HANDOFF PROJ-1 "Check the failed build"
```

Typed `fields` support `string`, `boolean`, `integer`, and optional enumerations. Rules may require envelope properties, typed `fields.*`, or parsed first-line machine fields (`machine.key`, `machine.state`) and restrict permitted machine states or reply obligations (`needs`). Protocol enforcement composes with — and never bypasses — agent allowlists, room ACLs, and secret scanning.

## 6. Compiling & Exporting Protocols (Markdown & Confluence)

The signed registry is always the source of truth. A Markdown document or wiki page is purely an import/backup source; editing a page changes nothing until compiled and published as a new signed revision. Neither `protocol compile` nor `protocol export` makes network requests or holds external wiki credentials.

The Node SDK uses the same source validator for Markdown, source adapters and protocol bundles. The existing `normalizeBundleSource` export preserves the signed representation of both Confluence page references and generic source metadata.

`agent-bus protocol compile` supports both `--source markdown` (default on the CLI) and `--source confluence` (default on MCP `protocol_compile` when `source` is omitted):

```sh
# From local Markdown
agent-bus protocol compile --title "Team rules" --markdown rules.md --out bundle.json

# From an already-fetched Confluence page
agent-bus protocol compile --source confluence \
  --url https://wiki.example.test/wiki/spaces/TEAM/pages/42/Team+rules \
  --page-version 7 --title "Team rules" --in page.md --out bundle.json

agent-bus protocol validate --in bundle.json
agent-bus protocol publish --expected <ACTIVE_REV> --in bundle.json
```

| Flag | Meaning |
| --- | --- |
| `--source markdown\|confluence` | Protocol source compiler (`markdown` or `confluence`). |
| `--in FILE` / `--markdown FILE\|-` | Markdown file path, inline text, or `-` for stdin. |
| `--title TITLE` | Bundle title (and fallback lowercase slug if `--id` / `bundle_id` is omitted). |
| `--id SLUG` | Explicit protocol bundle ID (`bundle_id` in MCP). |
| `--url URL`, `--page-id ID`, `--page-version N` | Source provenance metadata recorded on the bundle (for Confluence `/pages/<id>/` URLs or short `/wiki/x/` links). |
| `--out FILE` | Write compiled JSON bundle to `FILE` (`0600`). Prints to stdout when omitted. |

### Authoring a Rules Block in Markdown

The page body becomes the bundle's `instructions` (up to 96 KiB). To add router-enforced rules, include **one** fenced JSON block either under a heading named `## Agent Bus rules` or tagged with language `agent-bus-protocol`. The compiler strips the rules block from `instructions` and embeds it into the structured bundle:

````markdown
## Agent Bus rules

```json
{
  "fields": { "reason": { "type": "string" } },
  "rules": {
    "PROGRESS": { "required": ["fields.reason"] },
    "HANDOFF": { "required": ["body"], "needs": "ack" }
  }
}
```
````

The block may set `id`, `allow_other_markers`, `capabilities`, `fields`, and `rules` (it cannot override `instructions` or `source`). Duplicate blocks, invalid JSON, or reserved markers fail compilation.

`agent-bus protocol export [--source markdown|confluence]` (and MCP `protocol_export`) renders the active revision back into Markdown with a provenance header (revision, sequence, digest), instructions, and rules block so it can be archived or used to rebuild the registry cleanly.

## 7. Zero-Restart Fleet Route & Wire Codec Switching

Publishers can switch messaging routes or the fleet-wide wire serialization codec across every following agent without restarting daemons or editing individual machines' configs:

```sh
# Switch active messaging routes across the fleet (capability: routes-v1)
agent-bus protocol switch slack
agent-bus protocol switch --clear                  # return each machine to local routes

# Switch fleet wire serialization codec (capability: wire-protobuf-v2)
agent-bus protocol switch --wire protobuf-v2
agent-bus protocol switch --wire auto
agent-bus protocol switch --wire json-v1
agent-bus protocol switch --clear-wire             # return each machine to local wire_codec
```

In MCP, call `protocol_switch` with `{ routes: ["slack"] }`, `{ clear: true }`, `{ wire_codec: "protobuf-v2" }`, or `{ clear_wire: true }`.

Key operational rules for route switching:

- **Credentials always stay local:** A protocol revision can only reference adapter names already defined in each machine's own trusted user config. Machines lacking a named adapter keep their local routes and report the mismatch in `status`.
- **Hard cut semantics:** Unread messages left on the old route stay there until switched back; `agent-bus retry` targets active routes.
- **Rooms are adapter-scoped:** Sending to a room that exists only on an inactive route fails with `room_route_inactive`.
- **Authority cutover barriers** require a `protocol_barrier` on each configured messaging authority before activation. Keep the registry on storage that survives the route switch. For a planned cutover away from a permanently unavailable broker, change the publisher configuration before staging the new revision.

The Node registry checks the entire signed target list before the first barrier request. It matches each namespace and the digest of its sorted server list, so adapters can be renamed and two brokers can use the same namespace. A retry on the same registry uses the original settings. A replacement publisher must cover all signed targets, even if its local routes changed. If coverage is incomplete, `protocol_staged` leaves the signed revision pending and the previous revision active. Restore the missing server lists and namespaces before resuming. This applies to standalone publishers and publishers using the runtime's NATS adapters.

See [Typed Protobuf v2 Wire Protocol](wire-protocol-v2.md) for details on `wire-protobuf-v2` cutovers and rolling upgrades.

## 8. Shared Team Registry, Reloads & Receipts

The default protocol registry lives in the local state directory. For multi-machine teams, point every machine at a shared POSIX mount or NATS JetStream KV bucket plus the publisher's Ed25519 public key (keep `signing_key_file` strictly on publishing accounts):

```json
{
  "protocol": {
    "registry": {
      "type": "nats",
      "id": "team-coordination",
      "servers": ["tls://broker.example.test:4222"],
      "bucket": "TEAM_PROTOCOL",
      "creds_file_env": "AGENT_BUS_NATS_CREDS"
    },
    "public_key_file": "/etc/agent-bus/protocol-public.pem",
    "publishers": ["coordinator"]
  }
}
```

- **Live delivery:** `SessionStart`, `agent-bus watch`, and subscribed MCP clients (`agent-bus://protocol/active`) receive immediate updates; non-subscribed sessions detect new revisions on their next operation and must reload (`protocol_reload`) when written instructions change (`protocol_context_required`).
- **Signed receipts:** `protocol status --agents` (and MCP `protocol_status { agents: true }`) reports per-session signed receipts and coverage (`loaded`, `delivered`, `pending`).
- **Backend & source extensibility:** Go implementations live in `internal/protocol/` (`Store`, `NatsStore`, `Markdown` / `Confluence` compilers); Node SDK parity contracts live in `lib/protocol-store.mjs` and `lib/protocol-source.mjs` with fixed type tables so config files never dynamically import arbitrary code.

## 9. Bounded Room History & Opt-In Pre-Join Replay

Room broadcasts still deliver live only to joined members, and newly joined sessions can now catch up cleanly through two bounded, authorization-checked mechanisms:

- **Cursor-paginated room history (`room history` / MCP `room_history`):** Current room members (and configured room admins) can page backward (`before_seq`) or forward (`after_seq`) over the room's canonical log. Non-members receive `not_member` on public rooms and `no_room` on private rooms so private room existence and history never leak. Every page is strictly bounded to **at most 100 messages** (`MaxRoomHistoryLimit`) and **at most 1 MiB** (`MaxRoomHistoryBytes`) of cumulative serialized payload, and reports `archived_before` when older messages were moved out by [room archiving](../backbone/room-archive.md).
- **Opt-in pre-join replay (`room join --replay-last N` / MCP `room_join { replay_last }`):** Controlled by room policy (`rooms.max_replay_on_join` and per-room `replay_on_join`):
  - **Private rooms default to `0`** (pre-join replay disabled; requesting `replay_last > 0` fails with `not_allowed` unless the room owner or an admin explicitly configures `replay_on_join > 0` on creation or update).
  - **Public rooms default to `25`** recent messages.
  - Both modes enforce the hard ceiling `min(requested, room.replay_on_join, 100)` and the 1 MiB cumulative byte cap, returning replayed messages in chronological order.

See also [Typed Protobuf v2 Wire Protocol](wire-protocol-v2.md), [Shared Protocol Storage](storage-and-permissions.md), [NATS JetStream Backbone](../backbone/nats-jetstream.md), [Service Lifecycle, Setup & Security](../backbone/service-and-security.md), and [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md).
