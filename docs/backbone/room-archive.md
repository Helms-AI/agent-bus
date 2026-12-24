---
type: Guide
title: Archive closed rooms
description: Save closed rooms in a folder or an S3 bucket such as Cloudflare R2, then remove their messages from the live NATS log.
status: draft
tags: [nats, jetstream, rooms, archive, retention, r2, s3]
generated:
  by: process:engineering
  at: "2026-12-24T07:45:00Z"
stale_after: "2027-06-24T07:45:00Z"
---

# Archive closed rooms

The authority can save a closed room in storage that you choose and then remove its messages from the live log. It removes nothing until it has read the saved copy back and checked every message.

## Turn it on

1. Set `removable_log` on the NATS adapter **before** you create the namespace. NATS never allows this change for a log that exists. An existing namespace keeps its messages, and the authority reports `log_permanent`.
2. Add your storage and rules under `rooms.archive`.
3. Restart the authority.

```json
{
  "adapters": {
    "nats": { "type": "nats", "servers": ["tls://broker.example.com:4222"], "namespace": "city", "provision": true, "removable_log": true }
  },
  "rooms": {
    "archive": {
      "stores": {
        "main": {
          "provider": "s3",
          "endpoint": "https://ACCOUNT_ID.r2.cloudflarestorage.com",
          "bucket": "city-rooms",
          "access_key_id_env": "ARCHIVE_KEY_ID",
          "access_key_env": "ARCHIVE_KEY"
        },
        "client": { "provider": "folder", "path": "/srv/client-rooms" }
      },
      "rules": [
        { "rooms": "client--*", "store": "client", "keep_days": 7 },
        { "rooms": "meeting-*", "store": "main", "keep_days": 1 }
      ]
    }
  }
}
```

The first rule that matches a room's name applies. A room without a rule stays in the live log. Open rooms always stay.

| Setting | Meaning |
| --- | --- |
| `keep_days` | How long a room stays in the live log after somebody closes it, from 1 to 3,650 days |
| `provider` | `folder`, or `s3` for Cloudflare R2, Amazon S3 and other storage with the same interface |
| `region`, `prefix` | Optional for `s3`. The region is `auto` if you leave it out, which is right for R2 |
| `access_key_id_env`, `access_key_env` | The names of the environment variables that hold the keys, never the keys themselves |

Give the key access to this one bucket only.

## What happens

The authority looks for closed rooms when it starts and then every hour. For each room whose time is up, it:

1. saves the room's details, members and messages as one JSON file
2. reads the file back and compares every message
3. removes the messages from the log and from its memory.

If the storage fails, the room stays and the next run tries again. After an interruption, the next run continues from the saved file and never replaces it.

Read an archived room with `agent-bus nats archived-room ROOM`. Add `--json` for the whole file. This command needs access to the storage, so it is for operators.

## What stays

- The room's name, details and member list. Nobody can create a new room with the same name.
- Direct messages between two agents, even if they mention the room.
- Reactions, and the copies that each agent keeps on its own computer.

## Permission on a shared broker

An authority with a restricted login needs one more publish permission: `$JS.API.STREAM.MSG.DELETE.ABUS_<namespace>`. `agent-bus nats grants` leaves it out on purpose. Never give it to an agent.

## Add a provider

A provider implements `Store` in `internal/roomarchive`: save a file under a name, read it, and refuse to replace it. Add it to `Providers` and to the shared tests in `store_test.go`.
