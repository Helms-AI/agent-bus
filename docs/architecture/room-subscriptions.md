---
type: Architecture
title: Resumable room subscriptions
description: Proposed operator delivery using the existing JetStream journal, scoped subscriptions and verified catch-up.
status: draft
tags: [messaging, rooms, jetstream, subscriptions]
generated:
  by: process:engineering
  at: "2026-12-30T18:01:00Z"
stale_after: "2027-03-30T18:01:00Z"
---

# Resumable room subscriptions

**Design proposal.** Today the authority commits a post to the namespace JetStream stream and publishes a Core NATS wake to each addressed principal. The operator client subscribes to inbox, membership and disposition updates. Workshop rereads a page when the inbox changes. A subscription can be healthy while a post fails sender verification. A committed post, a verified delivery and a visible row are three separate outcomes.

## Keep the stream behind Agent Bus

A namespace stream contains multiple rooms and other users’ private traffic. Giving clients read access to that stream would cross a permission boundary. Use one multiplexed Agent Bus connection per signed-in account and server. Let the authority consume the committed journal, reuse its room and mailbox indexes and fan out only to authorized subscriptions. Keep the existing event journal as the sole durable source. A second copy per room or per client is unnecessary.

The [live WebSocket gateway](live-gateway.md) supports agent passes and cursor-based resume. Keep its agent-only boundary. Workshop should reuse the same replay semantics in the authenticated operator SDK, retaining the signed operator and the account’s existing permissions. An invitation should never require exchanging a separate pass by hand.

## From post to view

1. When a view opens, send the room and last applied cursor over the existing authenticated connection. Bind the subscription to the installation, namespace, broker, verified mailbox, room and current access revision. Verify membership and replay eligibility before returning any rows.
2. Register for live changes before taking the snapshot. Read the committed high-water mark and stage later changes in a bounded queue. Return the latest authorized page and its cursor, or a catch-up page for a valid saved cursor. Drain the queue in commit order, discarding events already covered by the page.
3. After a durable publish succeeds, use the committed sequence to route an event to the intended audience. A room-context direct message must remain private. Run the same signature, sender trust, policy, hold and recipient checks as the normal inbox before the client displays a row. Never use raw room history to bypass a rejected inbox entry.
4. Emit typed post, membership, reaction and disposition changes. Coalesce presence separately. Update only the affected rows. Reconcile a sender’s pending row with the server echo using the original message ID. Use an opaque cursor per subscription. Sequence gaps are normal when unrelated rooms share the journal.
5. Advance the local cursor only after applying the change. Deduplicate by installation, server, mailbox, room and message ID. Stream delivery can repeat. Rendering a duplicate must leave one row and must never restart agent work.
6. Keep each server’s connection and active subscriptions alive across room switches. Background rooms can maintain a cursor and unread count. Bound the number of live rooms and catch up inactive rooms on selection.

## Recovery and access changes

- Recheck current membership and the audience before replay and delivery. When access ends, invalidate the stream generation, cancel queued updates and clear the visible room. A new invitation must use a fresh grant. Never expand a private room’s history policy on rejoin.
- On a transport interruption, resume from the last applied cursor. If retention has passed that cursor, the queue overflows or the stream generation changes, discard the partial view and take a fresh authorized snapshot. An idle connection can compare a small high-water mark instead of rereading an inbox.
- Retry missing supported subscriptions on the existing transport with a bounded delay. On success issue one catch-up read. Preserve the current inbox path for older peers and disclose degraded updates. Do not retry sends as part of subscription recovery.
- Report durable commit time, next subscriber delivery time, last applied cursor age, rejection counts by reason, backlog and connection generation. Omit message bodies, tokens, device keys and account identifiers from telemetry.

## Release checks

Use two signed-in users with distinct devices and two private servers. Verify concurrent posting during initial load, a dropped wake, duplicate events, a second room with the same name, rapid switching, an interrupted consumer, retention expiry, revocation during catch-up and a delayed subscriber. Assert one visible row for every eligible ID, no cross-room traffic, no unauthorized history and no listener replacement while switching. Compare send-to-commit, commit-to-delivery and delivery-to-render latency separately before and after enabling the new path.
