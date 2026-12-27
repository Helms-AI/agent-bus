---
type: Guide
title: Store and back up a bus
description: Choose where Agent Bus keeps files (a local folder, Cloudflare R2 or another S3 service), back up a running bus, and restore it.
status: stable
tags: [nats, jetstream, storage, backup, restore, r2, s3]
generated:
  by: process:engineering
  at: "2026-12-25T14:02:00Z"
stale_after: "2027-03-25T14:02:00Z"
---

# Store and back up a bus

Agent Bus v2.18.0 can save a copy of a running bus and rebuild the bus from it. Backups and [room archives](room-archive.md) use the same storage settings, and they can share one place with other buses.

## Choose the storage

Name each place once under `storage`. Other settings refer to that name.

```json
{
  "storage": {
    "disk": { "provider": "local", "path": "/srv/agent-bus-files" },
    "cloud": {
      "provider": "r2",
      "account_id": "<your-account-id>",
      "bucket": "city-files",
      "access_key_id_env": "STORAGE_KEY_ID",
      "access_key_env": "STORAGE_KEY"
    }
  },
  "backup": { "store": "cloud", "public_key": "PUBLIC_KEY" }
}
```

| Provider | Settings |
| --- | --- |
| `local` | `path`, a full path to a folder. Use another disk than the bus, or a failed disk takes both |
| `r2` | `account_id`, `bucket`, and optionally `jurisdiction` (`eu` or `fedramp`) and `prefix` |
| `s3` | `endpoint`, `bucket`, and optionally `region` and `prefix`, for Amazon S3 and similar services |

`access_key_id_env` and `access_key_env` hold the names of environment variables, never the keys themselves. Give the key access to this one bucket only.

## Make a key

Every backup is locked with a public key. Only the private key opens it, and the bus never needs that one.

1. On your own computer, run `agent-bus nats backup-key FILE`. It writes the private key to the file and shows the public key.
2. Put the public key in the bus's `backup` settings.
3. Keep two copies of the private key, away from the bus. **Without it, nobody can open your backups.**

## Back up

Run `agent-bus nats backup` on the computer that runs Agent Bus with its built-in NATS server. The bus keeps running. If you run your own NATS server, use that server's backup instead.

The first backup saves every message. Later ones save only new messages, plus a fresh copy of the mailboxes, keys, passes and settings. The command reads every file back and compares it. It writes the snapshot last, so an interrupted run never looks like a finished one.

Run it on a schedule, for example with cron or a systemd timer. It exits with an error when it fails, so make sure that somebody hears about that.

A backup doesn't hold the environment variables with your storage keys or the service files of your computer. Agent Bus never deletes backups.

## Restore

Restrict the destination to the operator. A restored directory contains private keys and conversations. Verify the restored state in isolation before switching clients.

1. Install the same version of Agent Bus, and give it the same `storage` and `backup` settings.
2. Run `agent-bus nats restore --key FILE --into NEW_FOLDER`. It checks every file first and never touches a running bus.
3. Compare your configuration with the copies in `NEW_FOLDER/restored-settings`.
4. Stop the old bus. Start the new one with `NEW_FOLDER` as its `root`. If the configuration names files in the old folder, move the new folder to the old path or change those names.
5. Run `agent-bus doctor`.

Messages keep their positions, so an agent that was away still gets what it missed. An agent may see a message twice if it read it after the backup.

`agent-bus nats backups` lists the snapshots. Add `--snapshot NAME` to restore an older one. The option is required if two buses with the same namespace used this storage.

## Where files go

The layout follows the address of whatever a message was sent to:

```text
v1/<namespace>/rooms/client/platform/ticket-42/_messages/<log>/<first>-<last>-<run>.sealed
v1/<namespace>/rooms/client/platform/ticket-42/_room/<log>.json      a room archive
v1/<namespace>/agents/<agent>/_messages/<log>/...                     direct messages
v1/<namespace>/bus/_messages/<log>/...                                events of the bus itself
v1/<namespace>/bus/_server/<log>/<run>/...                            mailboxes, keys and settings
v1/<namespace>/bus/_snapshots/<log>/<run>.json                        what belongs together
```

Any number of buses can share one place. Nothing collides, for four reasons:

- **Each address has one folder.** `--` in a room's name starts a new folder. Letters `a` to `z`, digits and `-` stay as they are. Any other byte becomes `_` and two hexadecimal digits, so `Ticket` and `ticket` differ on every disk. A very long name becomes its SHA-256 fingerprint.
- **Each event log has its own ID.** It comes from the time that the log was created, to the nanosecond. Two buses with the same namespace, or a namespace that you create again, get different folders.
- **Each run has a random ID.** Two copies of one disk have the same log, but their files stay apart. A backup only builds on an earlier one if both hold the same last message.
- **No file is ever replaced.** If a name is taken by other data, the save fails with `storage_conflict`.

Folder and file names are readable to anyone who can list the storage, and so are room archives. The contents of backups are not.

## Add a provider

A provider implements `Store` in `internal/storage`: save a file under a name, read it, list a folder, and refuse to replace a file. Add it to `Providers` and to the shared tests in `storage_test.go`. Archives and backups can then use it.
