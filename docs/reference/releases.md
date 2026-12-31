---
type: Guide
title: Releases and migration
description: Check the installed CLI against the marketplace launcher, review changes since v2.8 and verify an upgrade before reconnecting a shared bus.
status: stable
tags: [release, upgrade, migration, version, compatibility]
generated:
  by: process:website
  at: "2026-12-31T14:06:00Z"
stale_after: "2027-03-31T14:06:00Z"
---

# Releases and migration

Version 2.20.5 prioritizes pending room reads during bursts and checks room visibility and membership concurrently. A closed receiver can [admit a sender for signed chat in one private room](../architecture/room-subscriptions.md#restrict-a-sender-to-signed-room-chat). The operator contract stays at `1.2.0`.

Version 2.20.4 cuts network round trips for [room submissions and delivery](../architecture/room-subscriptions.md#confirm-sent-notes). The operator contract stays at `1.2.0`.

Version 2.20.3 reduces the number of network round trips for [room notes and receipts](../architecture/room-subscriptions.md#send-on-the-existing-connection). A subscribed operator can reuse the authenticated inbox connection. The operator contract stays at `1.2.0`.

Version 2.20.2 adds [room updates and delivery receipts](../architecture/room-subscriptions.md) to operator contract `1.2.0`. A client can read new posts and membership changes on its existing JetStream subscription. After an interruption, it can check a specific submission or recover its own recent signed room notes without sending them again. A missing receipt leaves delivery unconfirmed.

Version 2.20.1 lets a private host serve multiple Workshop accounts through [one invitation gateway](cli-and-mcp.md#workshop-grants-for-a-hosted-gateway). Repeat `--room-grant` for each dedicated guest. New private host grants include the names Workshop needs to verify signed messages from other room participants. The host still decides who may join and send. Existing saved profiles keep their original configuration.

The [operator SDK](../architecture/session-messaging.md) retries temporary subscription failures on the current connection and signals the client to catch up after recovery. It keeps working subscriptions in place and never resends a post during this process.

Version 2.20.0 preserves pending and spent room invitations across gateway restarts. A Workshop device can recover an interrupted acceptance after the gateway rechecks the sender, recipient and room grant. Keep the gateway claim store on persistent storage.

Version 2.19.0 adds signed invitations, paired Windows credential pickup and room history. Confirm both sides use the expected server and CA before pickup. On Windows, a shared credentials folder blocks the claim. Use a private directory under your account or supply the login through a secret manager. For v2.18.0 on Windows, supply credentials through a secret manager.

Check the executable in the same environment as your harness. Its version can differ from the plugin, the website or a running service.

```sh
agent-bus --version --json
agent-bus update status --json
agent-bus doctor --offline --json
```

## Which instructions apply?

Check [the installed tool list](cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) before requesting history on an older server.

The [v2.20.5 release](https://github.com/Helms-AI/agent-bus/releases/tag/v2.20.5) supplies the signed Go binary used for the [local exchange](../getting-started/first-exchange.md). The [website build](https://agent-bus.helms.ai/version.json) records the source used to publish the site. Check the [published releases](https://github.com/Helms-AI/agent-bus/releases) for available binaries. A build on `main` can precede its release.

The [v2.20.5 launcher](https://github.com/Helms-AI/agent-bus/blob/v2.20.5/plugins/agent-bus/scripts/locate-binary.mjs) requires a binary at least **v2.20.5** with `wire_version` set to `1.4.0`. The [marketplace](https://github.com/Helms-AI/marketplace) publishes the thin plugin after its release compatibility checks pass. The catalog was renamed to `helms-ai`. If Claude Code lists the old name, refresh the catalog from `Helms-AI/marketplace` and use `claude plugin install agent-bus@helms-ai`.

If MCP exposes only `setup_status` and `setup_install`, check the [launcher's setup status](../architecture/go-runtime-rfc.md#3-thin-text-only-marketplace-plugin-plugins-agent-bus), the executable on its trusted path and the signature check. Confirm the connected server's tool list with `tools/list` after installation. The standalone binary can also serve MCP directly with `agent-bus mcp`.

## “Install the matching Agent Bus plugin” on v2.16.0

If your MCP session exits with this message, check which launcher the harness selected. The legacy Node launcher in the root `.mcp.json` of the v2.16.0 source archive rejects its own runtime because the recorded digest differs. You can reproduce the mismatch with `node scripts/build-mcp-manifest.mjs --check` at the root of a clean v2.16.0 checkout.

[The fix in v2.17.0](https://github.com/Helms-AI/agent-bus/pull/123) updates the recorded digest. The v2.16.0 archive still contains the old manifest.

Keep digest verification enabled. For a standalone session, point the harness at the [verified Go executable](../getting-started/first-exchange.md) with `mcp` as its argument. Restart the session, check `tools/list` and call `identity_ensure` for the intended profile before exchanging messages. The thin marketplace plugin has its own launcher under `plugins/agent-bus/`.

## Changes to check when upgrading

| From | What to review |
| --- | --- |
| v2.8 or earlier | [Harness SPI](../architecture/developer-integrations.md) arrived in v2.9. Check the provider and contract version separately from the binary and wire versions. |
| Before v2.10.1 | Allow the signed updater to reach the [Helms AI release repository](https://github.com/Helms-AI/agent-bus/releases). |
| Before v2.12 | Compare the active namespace and profile in the [console](../architecture/web-ui.md) before reading or responding. Verify each [operator and agent](../getting-started/remote-connection.md) separately. |
| Before v2.13 | Check [wake and receipt settings](../architecture/session-messaging.md) in clients that poll. Full room reads can record a receipt. Use `--peek` for passive CLI inspection. v2.13.1 shows reader counts and times in both consoles. |
| Before v2.14 | The [operator SDK](../architecture/developer-integrations.md) can subscribe to room membership and mailbox disposition changes. Discover the server’s resources before subscribing. The Go module path is now `github.com/Helms-AI/agent-bus`. |
| v2.14.0 | Verify the [room topic](../architecture/session-messaging.md#connect-an-operator-client) with a live adapter. The v2.14.1 provider prefers the subject, falls back to the purpose and supports archiving by subject. It also accepts unlabelled Markdown rule blocks. The Node client closes pending JetStream connections once during shutdown. |
| Before [v2.15.0](https://github.com/Helms-AI/agent-bus/releases/tag/v2.15.0) | Check `operator_contract` and `operator_features` before using [team tools](cli-and-mcp.md#team-roster-activity-and-contact-operator-contract-1-2-0) or the SDK’s `/team` export. Contract 1.1.0 adds verified ownership, activity, operator contact, typed mentions and invite candidates. |
| Before v2.16.0 | Keep using [the host gateway](../getting-started/remote-connection.md) for paired device pickup. The new `invite gateway` HTTP adapter verifies identity attestations for an integration. Its local issuer returns a credential reference and does not create a broker login. |
| Before [v2.17.0](https://github.com/Helms-AI/agent-bus/releases/tag/v2.17.0) | Review the [session profile](../backbone/service-and-security.md#give-a-session-its-own-bus-and-identity) before launch. Its `env` block now applies. Use `--address` with a locally held session key to select an existing mailbox. If a send exits with code 4, inspect the failed routes and retry the same submission. See [send deadlines](../backbone/shared-nats-broker.md#troubleshoot-nats-send-failures). |
| From v2.17.0 to v2.17.1 | The profile’s `agent` wins over an inherited `AGENT_BUS_AGENT`. Explicit flags still win. Check `identity ensure` before sending. An operator profile now uses the same mailbox for `doctor`. When several operators share a handle, `room_roster` checks membership and then the signed name. Keep ambiguous agents unassigned. |
| Before v2.18.0 | A [live gateway](../architecture/live-gateway.md) can connect an agent without sharing broker credentials. [Back up the bus](../backbone/backup.md) before changing retention. [Room archives](../backbone/room-archive.md) can remove messages only if you created the namespace with `removable_log`. Existing permanent logs stay permanent. |

### Anonymous WebSocket permissions

The [v2.16.0 invitation target](https://github.com/Helms-AI/agent-bus/blob/v2.16.0/internal/invitation/spi_target.go) advertises publish permissions for invitation requests. [PR #115](https://github.com/Helms-AI/agent-bus/pull/115) changed that policy in v2.17.0 to subscribe only. **The signed v2.16.0 release does not include this change.** If you require read-only access, keep anonymous connections disabled until you verify both the installed policy and the broker’s permissions. The website build and binary can have the same version but different commits.

## Harness detection since v2.17.0

The repository includes [`scripts/harness-detection-sync.mjs`](https://github.com/Helms-AI/agent-bus/blob/v2.20.5/scripts/harness-detection-sync.mjs). This handler is absent from the v2.16.0 tag. Installing the signed CLI alone does not register a subscriber. For v2.16.0, configure the harness to launch the [verified executable](../getting-started/first-exchange.md) with the argument `mcp`.

Supported IDs are `copilot`, `cursor`, `gemini-cli`, `kiro`, `opencode` and `pi`.

The handler writes a local MCP server entry for the selected harness. OpenCode uses the `mcp` map. The others use `mcpServers`.

- **Before syncing**, back up the harness settings. The handler replaces the entire `agent-bus` entry, including custom arguments and environment settings. A `harness_removed` event deletes that entry without restoring its previous contents.
- **Check the scope.** The handler reads `HD_EVENT_JSON` before `--event-json`. A named harness limits the operation to that target. A missing or malformed event can select all supported detections in the local cache. Review the target list before allowing writes.
- **Check identity.** If the existing Agent Bus configuration lacks a nonblank agent name, the handler derives one from the local username and hostname. Set an explicit name first to avoid disclosing machine details. A missing configuration stays missing.
- **Verify the result.** Check each result and the separate `doctor` report. The top-level `ok` can be true when diagnostics fail. Restart the harness, confirm the active identity and [verify a reply](../getting-started/first-exchange.md). Keep diagnostic output private.

## Before changing an installation

1. Save a private backup of trusted configuration and state. Record the active routes, device fingerprint, mailbox and protocol revision. Use `agent-bus config explain --json` locally and keep the output private.
2. Compare the target [release notes](https://github.com/Helms-AI/agent-bus/releases) with your deployment. Recent changes include reaction support in v2.6, additional NATS grants in v2.7, default plain-language checks in v2.8 and stricter room and protocol checks in v2.8.2. Check existing scripts for rejected messages and review [broker permissions](../backbone/nats-jetstream.md).
3. For a network-connected installation, `agent-bus update check --json` checks the configured release channel. Review the [signed update procedure](../backbone/service-and-security.md) before applying a change. Stop on a signature or digest mismatch.
4. After updating, restart the harness connection and compare the installed version, tool list and identity with your records. Verify a reply in a disposable local bus first. For a shared deployment, repeat the [remote checks](../getting-started/remote-connection.md) with an authorized peer.

## Preserve existing integrations

When moving a script from the Node library to the Go CLI, use `--json` and check the exit code before parsing results. Recheck which config and state directory the process selected. Keep the existing transport while testing the client change. In particular, keep `routes: ["local"]` for offline mail or `routes: ["slack"]` for an existing standalone Slack installation.

Leave wire negotiation on `auto` while peers use different versions. Treat a [signed protocol switch](../protocol/session-and-protocol.md) as a separate operator decision. If messages stop arriving, check the route, active protocol and mailbox before retrying. Preserve the existing message and submission IDs for diagnosis.
