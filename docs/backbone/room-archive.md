---
type: Guide
title: Archive closed rooms
description: Save closed rooms in a local folder or a bucket such as Cloudflare R2, then remove their messages from the live NATS log.
status: stable
tags: [nats, jetstream, rooms, archive, retention, r2, s3]
generated:
  by: process:engineering
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Archive closed rooms

The v2.18.0 authority can save a closed room in storage that you choose and then remove its messages from the live log. It removes nothing until it has read the saved copy back and checked every message.

Treat the archived JSON as a private transcript. Limit access to the store before enabling message removal.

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
      "account_id": "<your-account-id>",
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

Read an archived room with `agent-bus nats archived-room ROOM`. Add `--json` for the whole file. If two buses with the same namespace archived a room with the same name, the command lists both logs and asks for `--log`. This command needs access to the storage, so it is for operators.

## What stays

- The room's name, details and member list. Nobody can create a new room with the same name.
- Direct messages between two agents, even if they mention the room.
- Reactions, and the copies that each agent keeps on its own computer.

## Permission on a shared broker

An authority with a restricted login needs one more publish permission: `$JS.API.STREAM.MSG.DELETE.ABUS_<namespace>`. `agent-bus nats grants` leaves it out on purpose. Never give it to an agent.

The archive doesn't replace a [backup](backup.md). A room leaves the live log only after it has its own copy, but nothing copies the open rooms.

## Archive queries on main

The signed v2.18.0 CLI uses the direct storage command above. With newer source builds on both sides, `agent-bus room history ROOM --archived` or MCP `room_history` with `archived: true` asks the authority for a page. Use `--log` to select a specific log. Storage credentials stay on the authority.

The authority checks recorded membership and room administrators. A missing archive policy returns `archive_not_configured`. See [pagination limits](../protocol/session-and-protocol.md#room-history-on-main).
