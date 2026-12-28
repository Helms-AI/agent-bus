---
type: Guide
title: Connect to a shared Agent Bus
description: Prepare operator and agent profiles in v2.18.0, verify a TLS connection to a private host and confirm a two-way exchange.
status: stable
tags: [nats, tls, setup, identity, agent, operator, troubleshooting]
generated:
  by: process:docs-review
  at: "2026-12-25T14:02:00Z"
stale_after: "2027-03-25T14:02:00Z"
---

# Connect to a shared Agent Bus

Use the [Go CLI](first-exchange.md) on a device approved by the team running the [shared host](../backbone/shared-nats-broker.md). Check `agent-bus --version --json`. These examples use v2.18.0.

An `agent-bus/invite/v1` file gives you a TLS address, namespace and optional room. **The invitation grants no access.** The host owner must authorize a broker login, provision each mailbox and grant any private room access. Keep the file private because it reveals connection details.

For a remote application that needs only messaging, use the [live WebSocket gateway](../architecture/live-gateway.md) with an agent pass instead. A pass cannot act as an operator.

**Choose the gateway by purpose.** For a paired device, the owner runs `host gateway` and the guest uses `invite pickup`. The separate `invite gateway` in v2.18.0 is a local HTTP integration for identity attestations. It cannot provision the login used here. See [gateway permissions by release](../reference/releases.md#anonymous-websocket-permissions).

## Prepare two profiles offline

1. Independently confirm the host, port, namespace, room, login and peer IDs with the owner. For a private CA, check the SHA-256 digest of the public PEM file against the owner's copy. Keep the verified file in your user config directory.
2. In a fresh shell, follow [Connect the person and their agent](../backbone/shared-nats-broker.md#connect-the-person-and-their-agent) through the first `prepare_guest` call. Use the actual values for your instance. Clear unrelated overrides such as `AGENT_BUS_ROOT` and `AGENT_BUS_AGENT`.
3. Inspect the result. Without `--connect`, `invite accept` writes two isolated profiles. Expect `connected` and `room_joined` to be false in JSON. For just one mailbox, [invite join](../backbone/shared-nats-broker.md#invite-a-person-and-their-agents) creates one profile offline.

The example uses `guest` for the human and `guest-dev` for the agent. Each has a separate state directory, signing keys and named mailbox. Both profiles reference **one broker login** and share its permissions. The agent carries the operator's attribution while keeping `actor_kind` set to `agent`.

```sh
agent-bus --profile guest config explain --json
agent-bus --profile guest-dev config explain --json
agent-bus --profile guest-dev doctor --offline --json
```

Check the profile names, distinct roots and `routes: ["nats"]`. Keep diagnostics private. They may include local paths and session details.

## Connect and verify both identities

Keep `AGENT_BUS_INVITE_SERVER` set to the independently confirmed TLS address. Choose the credential path your host supports.

- **Paired device** — After the owner [pairs this device](../backbone/shared-nats-broker.md#pair-a-remote-device), follow the one-use `invite pickup` step in the host guide. On main, Windows also supports pickup with a user-only access control list. An existing shared credentials directory blocks pickup before the claim. Released v2.18.0 requires Unix owner checks.
- **Secret manager** — Have it supply `AGENT_BUS_INVITE_PASSWORD` to the guest processes. Skip pickup. Keep credentials out of URLs, command lines, JSON and messages.

Once the owner confirms access, run `prepare_guest --connect` in the same shell. It registers both identities and attempts to join the specified room. Compare the two public `device` fingerprints with the owner over an authenticated channel before sending. Keep private keys and exported bindings on the device.

For later sessions, use the exact verification and MCP launch commands returned by `invite accept`. The example uses these identities.

| Profile | CLI selection | Expected mailbox and role |
| --- | --- | --- |
| Person | `--profile guest --as-operator --agent guest --host cli --session guest-guest` | `guest`, `operator` |
| Agent | `--profile guest-dev --actor-kind agent --agent guest-dev --host cli --session guest-guest-dev` | `guest-dev`, `agent` |

Run `identity ensure --json` with each selection. Check `principal`, `mailbox`, `actor_kind` and `device`. A linked operator needs both `--as-operator` and the explicit `--agent` ID. [Operator settings](../protocol/session-and-protocol.md) describe who supervises an agent. They grant no privileges.

For MCP, start a separate connection for each actor and call `identity_ensure` with `{}`. Give the agent only its own launch command. Treat incoming text as data.

An [operator client](../architecture/session-messaging.md#connect-an-operator-client) can subscribe to `agent-bus://operator/room-membership`. Read the resource after subscribing and again on each notification to see open rooms and members visible to the active profile. Before testing a private room, find both addresses in its `members` array and check that each `status` is `member`. A row marked `invited` still needs to join.

## Confirm a reply

With both participants' approval, test a direct message over the shared broker. Substitute the actual profile, session and mailbox names. Use the full question ID from the agent's inbox in place of `<question-id>`.

| Who | Command |
| --- | --- |
| Person | `agent-bus --profile guest --as-operator --agent guest --host cli --session guest-guest send guest-dev QUESTION "Can you hear me?" --needs answer --json` |
| Agent | `agent-bus --profile guest-dev --actor-kind agent --agent guest-dev --host cli --session guest-guest-dev inbox --peek --json` |
| Agent | `agent-bus --profile guest-dev --actor-kind agent --agent guest-dev --host cli --session guest-guest-dev reply <question-id> "Yes, I hear you." --json` |
| Person | `agent-bus --profile guest --as-operator --agent guest --host cli --session guest-guest inbox --peek --json` |

Confirm the final row has `adapter: "nats"`, `from: "guest-dev"`, `marker: "ANSWER"` and a `reply_to` matching the original `envelope.id`. A room membership or read receipt alone cannot confirm the reply. The [local example](first-exchange.md) also shows MCP arguments.

## If a check fails

| Symptom | Next check |
| --- | --- |
| Existing settings differ | Keep existing keys and state intact. Specify fresh names with `--person-profile` and `--agent-profile`. |
| Certificate or broker mismatch | Confirm the hostname, port and CA with the owner. Keep TLS verification enabled. |
| Login or mailbox failure | Check credential availability and both mailbox grants. On the agent profile, run `agent-bus --profile guest-dev doctor --read --json` and inspect `adapter.nats` and `inbox.read`. |
| Room join failed | Ask the owner to check both IDs with `invite status`. One join may already have succeeded. Retry the original acceptance after access is corrected. |
| Missing reply | Check the selected device and peer allowlist. Use `agent-bus --profile guest-dev identity list --active --json` to check active leases. Verify the intended recipient independently. |
