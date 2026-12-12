---
description: Create a room, attach opaque refs[], invite agents, join, leave, or archive
argument-hint: create <name> [--purpose T] [--subject KEY] [--ref URI]... | show <room> | update <room> [--ref URI]... [--clear-refs] | invite <room> <agent>... | join|leave|archive <room> | list | members <room>
---
Run the `room_*` MCP tools (`room_create`, `room_invite`, `room_join`, `room_list`, `room_members`, `room_leave`, `room_archive`) or `agent-bus room $ARGUMENTS` and report the result.

For a remote person, follow the agent-bus skill’s chat invitation steps. Prepare the namespace and room with `invite_create` and `invite_prepare`. Resolve a unique workspace and person using the connected service. Send privately only on request. Invite each approved mailbox with `room_invite` and report membership separately.

After `invite`, list which targets were invited and report any uninvited targets (`no_address`, `unknown_agent`, `refused_by_policy`). Attach external ticket/thread URIs via opaque `--ref` entries; `agent-bus` carries these links strictly as communication transport metadata (and forwards them on `INVITE` envelopes) without calling external tracker APIs. Room broadcasts fan out only to currently joined members (messages posted before a peer joins a public room return `delivered: []` when empty and are not retroactively delivered on `room_join`). Archiving a room via `room_archive` delivers a `ROOM-ARCHIVED` control wakeup to joined members.
