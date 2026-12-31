---
type: Architecture
title: Resumable room subscriptions
description: Incremental operator delivery using the existing JetStream journal, scoped subscriptions and verified catch-up.
status: stable
tags: [messaging, rooms, jetstream, subscriptions]
generated:
  by: process:engineering
  at: "2026-12-31T08:57:00Z"
stale_after: "2027-03-31T08:57:00Z"
---

# Resumable room subscriptions

Agent Bus commits each post to the namespace JetStream stream before it sends a Core NATS wake to the addressed mailboxes. Workshop keeps one operator session open for each connected server and account. A room switch changes which authorized view is visible. It does not resubscribe the signed-in user to the raw namespace stream.

## Read a room after a wake

The subscriber combines wakes that arrive before a mailbox read and serves a queued room read first. A wake during the read still triggers catch-up. Room updates and receipt recovery recheck room visibility and membership concurrently and wait for both checks before returning data.

1. Subscribe to `agent-bus://inbox/unread`, `agent-bus://operator/room-membership` and `agent-bus://operator/mailbox-dispositions`. Verify the operator and server. Check for `room_updates:true` in `status {transport_only:true}`. A legacy or mixed route continues to use the authorized inbox.
2. Read the latest authorized inbox page. Keep its last signed NATS position separate from the sender’s history and local delivery receipts. An empty room starts with an empty position. Coalesce hints that arrive while a read is in flight and run a trailing read.
3. On an unread notification, call `room_updates` with the room, the last applied `after` cursor and a `limit` of 1 through 100. The MCP session reuses its own authenticated inbox listener. The authority filters by mailbox and room. Agent Bus rechecks signature admission, visibility and membership, including for an empty reply. This read does not mark messages handled.
4. Compare the returned room, current participants and access generation with the active view. Apply verified posts in ascending stream order. Deduplicate by post ID within that account, server and room. Advance the cursor only after applying the page. An empty page leaves the position unchanged. Gaps in stream numbers are normal because the same stream serves multiple rooms.
5. On overflow, ambiguous rows or a reset, get a new authorized page. Discard stale responses on a room change or disconnect. A membership or disposition notification invalidates the fast path. Hide private content while access is uncertain. The subscription also checks for missed wakes while idle.

## Send on the existing connection

A subscribed operator can send a broadcast note with a submission ID and check its receipt using the inbox connection. Room switches also reuse that connection for the room list, membership, activity, directory, latest inbox page and reactions. This saves a new connection handshake on each call. A connected client also skips a separate ping before selected reads. Writes still check liveness.

Agent Bus compares the current configuration and identity with the subscription before sharing its connection. A changed configuration or a replaced connection cannot borrow the old session. For a paired profile, each operation reads the current invitation grant and requires a match with the connected account. Each operation still checks authority and room access. The subscribed operator still needs its verified local binding, a complete directory read and an active lease for the same mailbox. The listener renews the lease. A send can skip another write while the lease has more than one third of its lifetime left. Direct messages and replies use their usual connections.

## Confirm sent notes

For a new submission, Agent Bus creates the outbox entry in JetStream and keeps the revision returned by that write. It saves the receipt against that revision. If another client changed the entry, Agent Bus reads it again and preserves any successful receipt. A reused submission ID must still match the original intent.

A subscribed read checks the global and route pause settings concurrently. If either check fails, the read cannot advance the room cursor.

Room broadcasts exclude the sender’s inbox. For an ordinary note, Workshop keeps the original submission ID and intent. When delivery is uncertain, `room_submission_status` checks those exact send arguments under the current authenticated session. An incomplete local receipt can be checked against up to four recent NATS history pages using the original signed envelope. The client never repeats the write to obtain an acknowledgment. A missing or ambiguous receipt stays unconfirmed.

On a fresh authorized snapshot, `room_sent` examines up to 100 recent room records for the same sender’s signed notes. Direct messages, private replies and unsigned or held records are excluded. The view merges these posts with local receipts by ID. This bounded recovery does not reconstruct an unlimited historical outbox.

## Restrict a sender to signed room chat

Starting in 2.20.5 a receiver with a closed registry can admit a named sender only for signed chat in one open private room. Keep the receiver in `agents` and the sender out of it. For an isolated invitation profile named `desk`, put this entry in the profile's own `profiles/registries/desk.json` under the Agent Bus configuration directory. Preserve any existing entries. Leave the invitation profile itself unchanged.

```json
{
  "signed_room_chat": {
    "visitor": {
      "receiver": "desk",
      "room": "studio",
      "device": "<verified 64-character lowercase hex device ID>"
    }
  }
}
```

Verify the sender's public device ID independently before saving. Restart the receiver to load a change. Remove the entry and restart to revoke it. An older receiver with a closed registry keeps rejecting the sender.

The receiver checks both memberships, the private room, the active NATS directory record, the device and the signature. Only ordinary broadcast notes with marker `PROGRESS` or `NOTE` and `needs` set to `none` qualify. Direct messages, assignments, control messages and conversation replies remain blocked. This policy only filters the receiving inbox. The server still controls access and publishing.

## Verification

Run `go test -race ./internal/mcp ./internal/bus -run 'Test(RoomUpdates|RoomSent|RoomSubmission)'`. The tests exercise a local JetStream broker, two distinct mailboxes, burst overflow, replay, revocation and lost destination receipts. Verify the receiving view and the sender’s receipt separately. A successful commit alone does not prove that either window displayed the post.
