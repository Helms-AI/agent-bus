---
type: Guide
title: Archive closed rooms
description: Save closed rooms in a local folder or a bucket such as Cloudflare R2, then remove their messages from the live NATS log.
status: draft
tags: [nats, jetstream, rooms, archive, retention, r2, s3]
generated:
  by: process:engineering
  at: "2026-12-26T17:30:00Z"
stale_after: "2027-06-26T17:30:00Z"
---

# Archive closed rooms

The authority can save a closed room in storage that you choose and then remove its messages from the live log. It removes nothing until it has read the saved copy back and checked every message.

## Turn it on

1. Set `removable_log` on the NATS adapter **before** you create the namespace. NATS never allows this change for a log that exists. An existing namespace keeps its messages, and the authority reports `log_permanent`.
2. Name your [storage](backup.md#choose-the-storage) under `storage`, and add your rules under `rooms.archive`.
3. Restart the authority.

```json
{
  "adapters": {
    "nats": { "type": "nats", "servers": ["tls://broker.example.com:4222"], "namespace": "city", "provision": true, "removable_log": true }
  },
  "storage": {
    "main": {
      "provider": "r2",
      "account_id": "0123456789abcdef0123456789abcdef",
      "bucket": "city-files",
      "access_key_id_env": "STORAGE_KEY_ID",
      "access_key_env": "STORAGE_KEY"
    },
    "client": { "provider": "local", "path": "/srv/client-rooms" }
  },
  "rooms": {
    "archive": {
      "rules": [
        { "rooms": "client--*", "store": "client", "keep_days": 7 },
        { "rooms": "meeting-*", "store": "main", "keep_days": 1 }
      ]
    }
  }
}
```

The first rule that matches a room's name applies. A room without a rule stays in the live log. Open rooms always stay.

`keep_days` is how long a room stays in the live log after somebody closes it, from 1 to 3,650 days.

## What happens

The authority looks for closed rooms when it starts and then every hour. For each room whose time is up, it:

1. saves the room's details, members and messages as one JSON file
2. reads the file back and compares every message
3. removes the messages from the log and from its memory.

If the storage fails, the room stays and the next run tries again. After an interruption, the next run continues from the saved file and never replaces it.

Read an archived room directly from storage with `agent-bus nats archived-room ROOM`. Add `--json` for the whole file. If two buses with the same namespace archived a room with the same name, the command lists both logs and asks for `--log`. This offline command needs direct access to the storage, so it is for operators.

## Read archived rooms through the authority (zero client storage keys)

Room members, former members, and `rooms.admins` can fetch archived room history through the authority using standard NATS credentials without distributing R2/S3/local storage keys to client machines: run `agent-bus room history ROOM --archived [--log LOG_ID] [--before-seq N | --after-seq N] [--limit N]`.

The equivalent MCP call is `room_history` with `archived: true` (and optional `log`, `before_seq`, `after_seq`, `limit`).

- **Historical membership ACL:** The authority loads the archived room record from its configured `rooms.archive` store and verifies the caller is listed in the archived room's `members` (excluding `invited`-only entries that never joined) or is in `rooms.admins`. Non-members receive `not_member`.
- **Unconfigured authorities:** Authorities without a matching `rooms.archive` policy return `archive_not_configured`.
- **Bounded pagination:** Responses are sliced with the same hard ceilings as live room history (`<= 100` messages and `<= 1 MiB` serialized payload per RPC), ordered chronologically with `before_seq` / `after_seq` cursors.
- **Zero credential leakage:** Storage credentials stay strictly on the authority host, and any `storage.Store` error is scrubbed before returning to callers.

## What stays

- The room's name, details and member list. Nobody can create a new room with the same name.
- Direct messages between two agents, even if they mention the room.
- Reactions, and the copies that each agent keeps on its own computer.

## Permission on a shared broker

An authority with a restricted login needs one more publish permission: `$JS.API.STREAM.MSG.DELETE.ABUS_<namespace>`. `agent-bus nats grants` leaves it out on purpose. Never give it to an agent.

The archive doesn't replace a [backup](backup.md). A room leaves the live log only after it has its own copy, but nothing copies the open rooms.
