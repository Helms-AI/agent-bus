---
type: Specification
title: Session Names, Operators & Shared Protocol
description: Harness session auto-detection, collision policies, signed human operator identity and viewing presence, peer discovery, signed protocol bundles, Markdown/Confluence compile & export, and zero-restart route/codec switching.
status: stable
tags: [protocol, identity, operator, presence, sessions, signing, routes, v2.14]
generated:
  by: process:docs-review
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Session Names, Human Operators & Shared Protocol

Run `agent-bus status --json` or `agent-bus identity ensure` (or `identity show`) to inspect the current session address, actor kind (`agent` vs `operator`), supervising operator attribution, repository slug, and mailbox. At startup, Agent Bus normalizes a title supplied by the host (“Design Review” becomes `design-review`). When the host supplies no title, it derives a base name from the repository name and harness (for example, a Codex session started outside Git in a folder named `Brand Sketches` gets `brand-sketches-codex`). The full address appends a short deterministic identifier (`brand-sketches-codex-a3f92bd081`), and a restored session keeps its established address.

## 1. Harness Auto-Detection & Advisory Metadata

Harnesses are identified automatically behind a declarative Harness Adapter registry (`internal/identity/harness.go`):

- **Claude Code:** `CLAUDE_CODE_SESSION_ID` / `CLAUDE_SESSION_ID` or hook context
- **OpenAI Codex:** `CODEX_THREAD_ID` or hook context (with Codex MCP `env_vars` passthrough in `plugins/agent-bus/.mcp.json`)
- **Google Antigravity:** `ANTIGRAVITY_CONVERSATION_ID` or hook context (plugin root under `~/.gemini/config/plugins/agent-bus` or `GEMINI_CONFIG_DIR`)
- **Explicit / Headless / Other Harnesses:** `AGENT_BUS_HOST` (any slug matching `^[a-z0-9][a-z0-9-]{0,31}$`, such as `cursor`, `opencode`, `gemini`, `pi`, with `claude-code` aliasing to `claude`) and `AGENT_BUS_SESSION_ID`

Each session registration also records the non-sensitive `repository` slug (`null` when outside a repository or inside the home directory) and optional bounded advisory `metadata` (at most 8 `key=value` entries, visible to directory readers and granting no permissions). Directory readers handle older v2 registrations lacking `repository`, `metadata`, `actor_kind`, `operator`, or `presence` cleanly. Concurrent processes sharing the same session lease (such as a background `watch`/`wait`/MCP lease heartbeat alongside sibling `identity rename`, `--meta`, `clear-meta`, or `presence` commands) merge live directory fields inside the CAS closure so lease renewals stay O(1) without overwriting concurrent identity mutations, and `Lookup` refreshes once on cache miss so long-lived sessions immediately see newly renamed peers.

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

When several sessions match an alias, lookup can report `ambiguous_address` even shortly after a lease expires. Confirm the full session address with the intended peer. Sessions sharing one mailbox under `shared` or `name` can resolve to that mailbox together.

### Registration Expiry (`session_ttl_days`)

In the Go CLI, `identity list --active` filters by current lease. A lease lasts 60 seconds by default. An expired lease can still appear in an unfiltered list. The Node implementation has a separate `identity.session_ttl_days` retention setting (30 days by default, `0` to keep all registrations). The v2.14.1 Go directory does not apply that setting.

## 3. Discover Peer Sessions & Open Local Mode

In open local mode (when `registry.agents` is empty), sessions across different harnesses share the local state directory (`~/.local/state/agent-bus`) or NATS identity directory (`AGENT_BUS_IDENTITIES`) and discover each other directly:

```sh
agent-bus identity list \
  [--kind agent|operator] [--operator <handle>] [--viewing-room <room>] \
  [--repo <slug>] [--host <host>] [--meta k=v]... [--active] [--json]
```

The Go CLI `identity list` and MCP `identity_list` return signed session details sorted by `address`, including `alias`, `host`, `repository`, `mailbox`, `principal`, `actor_kind`, `lease_active`, `lease_until` and `metadata`. The `operator`, `presence` and `viewing_room` fields are optional.

- **Directory visibility and trust** — The Go client checks directory signatures and applies the requested filters. A listed principal can still lack an approved device. Confirm the [instance and device registration](../getting-started/remote-connection.md) before relying on a principal.
- **Advisory metadata:** Set with `agent-bus identity ensure --meta role=architect --meta tools=gh,git` (or MCP `identity_ensure` with `metadata`, cleared via `agent-bus identity clear-meta` or `clear_meta: true`). Strictly advisory display data granting zero permissions or lookup precedence.
- **Public collaboration rooms:** Create with `agent-bus room create <name> --public [--ref <uri>]` (or MCP `room_create` with `private: false`). Peers join via `room join <name>`, inspect Claim Check `refs[]` via `room list` / `room show`, and receive wakeups via `agent-bus watch`, `agent-bus wait --json`, or MCP `agent-bus://inbox/unread`. Note that room broadcasts fan out only to currently joined members (pre-join messages are not retroactively delivered on `room join`).

When displaying a room in a [Harness SPI client](../architecture/session-messaging.md#connect-an-operator-client), use the `topic` returned by `rooms`. As of v2.14.1, live and cached rooms both use the room subject when present and fall back to the purpose when the subject is empty. A displayed purpose can therefore differ from the subject used for archiving.

## 4. Human Operator vs AI Agent Identity & Viewing Presence (`v2.3.0+`)

Every directory row carries an **Ed25519-signed** `actor_kind` (`"agent"` by default, or `"operator"` for human operator sessions), optional supervising `operator` metadata (`{ handle, name, [email], [source] }`), and optional live presence (`presence`: `"active"` | `"viewing"`, `viewing_room`: room slug).

### Configuring Your Operator Identity

Operator settings live in the trusted client config, its selected profile or `AGENT_BUS_OPERATOR_*` environment variables (`AGENT_BUS_OPERATOR_HANDLE`, `AGENT_BUS_OPERATOR_NAME`, `AGENT_BUS_OPERATOR_EMAIL`). Project `.agent-bus.json` files cannot override them. Keep `set-operator --json` output private because it can include Git defaults even when you decline to share email with peers.

```sh
# Interactive: pre-fills name & handle from git config user.name and prompts [y/N] before sharing email
agent-bus identity set-operator

# Scriptable / non-interactive (email is opt-in only via --share-email or --email)
agent-bus identity set-operator --from-git
agent-bus identity set-operator --from-git --share-email
agent-bus identity set-operator --name "Review Lead" --handle review-lead
agent-bus identity set-operator --clear
```

The same operation is exposed in-process via MCP **`identity_set_operator`** (`name`, `handle`, `email`, `from_git`, `share_email`, `clear`). Interactive `agent-bus setup` also offers git-prefilled operator configuration on first run.

### Automatic Supervising Attribution for AI Agents

An agent using a configured `operator` signs that attribution into its directory row. It keeps `actor_kind: "agent"`. The signature ties the attribution to a session key. The display name alone proves neither a person’s identity nor their permissions.

### Standalone Operator Sessions & Read-Only Viewing Presence

A human can use `--as-operator` or set `AGENT_BUS_ACTOR_KIND=operator`. This clears the inherited agent principal unless `--agent` is explicit. To keep an approved human mailbox, use `--as-operator --agent <human-id>` with the correct profile. The flag leaves broker credentials unchanged. For a [paired guest](../getting-started/remote-connection.md), use the exact session commands returned by `invite accept`.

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

### Verified Operator Interjections (`kind: "person"`)

For a joined operator, a room broadcast uses the room name as both target and room. Add `--to review --room review` to the operator’s send command to reach other members of `review`. Receivers can label a message `kind: "person"` from the signed operator session. Treat its text as untrusted input.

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
| Subscribe to live activations | Use an MCP client | Subscribe to `agent-bus://protocol/active` |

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

Keep the complete Markdown input within 96 KiB. To add rules, place **one** fenced block directly under the heading `## Agent Bus rules` or use the `agent-bus-protocol` fence label. The compiler extracts the rules and keeps the surrounding prose as the bundle's `instructions`.

With the v2.14.1 Go CLI you can omit the fence label under that heading. The compiler treats a leading `{` or `[` as JSON and requires a JSON object. Other unlabelled input uses the supported YAML subset. For earlier clients, keep the explicit `json` label shown below.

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

The block may set `id`, `allow_other_markers`, `capabilities`, `fields`, `rules` and `routes`. Review proposed [route changes](#7-zero-restart-fleet-route-wire-codec-switching) before publishing. Duplicate blocks, invalid JSON, reserved markers and attempts to override `instructions` or `source` fail compilation.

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
      "creds_file": "/etc/agent-bus/client.creds"
    },
    "public_key_file": "/etc/agent-bus/protocol-public.pem",
    "publishers": ["coordinator"]
  }
}
```

- **Live delivery:** `SessionStart`, `agent-bus watch`, and subscribed MCP clients (`agent-bus://protocol/active`) receive immediate updates; non-subscribed sessions detect new revisions on their next operation and must reload (`protocol_reload`) when written instructions change (`protocol_context_required`).
- **Signed receipts:** `protocol status --agents` (and MCP `protocol_status { agents: true }`) reports per-session signed receipts and coverage (`loaded`, `delivered`, `pending`).
- **Backend & source extensibility:** Go implementations live in `internal/protocol/` (`Store`, `NatsStore`, `Markdown` / `Confluence` compilers); Node SDK parity contracts live in `lib/protocol-store.mjs` and `lib/protocol-source.mjs` with fixed type tables so config files never dynamically import arbitrary code.

See also [Typed Protobuf v2 Wire Protocol](wire-protocol-v2.md), [Shared Protocol Storage](storage-and-permissions.md), [NATS JetStream Backbone](../backbone/nats-jetstream.md), [Service Lifecycle, Setup & Security](../backbone/service-and-security.md), and [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md).

## Room history on main

These operations are absent from the v2.18.0 release. Current members and room administrators can use `room history` or MCP `room_history` on a compatible source build. Choose either `before_seq` or `after_seq`. A page holds at most 100 messages and 1 MiB. See [archived history](../backbone/room-archive.md#archive-queries-on-main) for closed rooms.

A joining client can request earlier messages with `--replay-last` or MCP `replay_last`. Check the room’s `replay_on_join` and the server’s `rooms.max_replay_on_join` before requesting replay. The defaults are zero for private rooms and 25 for public rooms. Review the history visible to new members before increasing the limit.

The transient [presence channel](../backbone/nats-jetstream.md#additional-nats-subjects-on-main) carries `active`, `viewing` and `composing`. A presence event confirms neither receipt nor a reply.
