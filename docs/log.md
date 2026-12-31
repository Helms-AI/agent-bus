# Documentation Log

## 2026-12-31

- Aligned the [integration examples](architecture/developer-integrations.md) and harness prompts with v2.20.5. Corrected the [runtime catalog](architecture/go-runtime-rfc.md), Windows pickup requirements, gateway roles, history and replay guidance.

- Updated the [installation checksum](getting-started/first-exchange.md), [tool catalog](reference/cli-and-mcp.md), SDK and Console examples to the signed 2.20.5 release.

- Documented [signed private room chat](architecture/room-subscriptions.md#restrict-a-sender-to-signed-room-chat) and how pending room reads are scheduled in 2.20.5.

- Updated the [installation checksum](getting-started/first-exchange.md), [tool catalog](reference/cli-and-mcp.md), SDK and Console examples to the signed 2.20.4 release.

- Explained how the [room journal](architecture/room-subscriptions.md#confirm-sent-notes) saves a receipt without a second lookup and handles an intervening write.

- Updated the [installation checksum](getting-started/first-exchange.md), [tool catalog](reference/cli-and-mcp.md), SDK and Console examples to the signed 2.20.3 release.

- Documented how [room subscriptions](architecture/room-subscriptions.md) carry notes and receipt checks in [2.20.3](reference/releases.md).

## 2026-12-30

- Updated the [installation checks](getting-started/first-exchange.md), SDK and Console examples to 2.20.2. The [published MCP catalog](reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) now includes room updates and both sent-note lookups.

- Prepared [2.20.2](reference/releases.md) and documented [room updates and sent-note recovery](architecture/room-subscriptions.md) for operator contract 1.2.0. The [tool catalog](reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) identifies the three new source tools.

- Pinned the [installation guide](getting-started/first-exchange.md), tool catalog, SDK and Console examples to the published 2.20.1 release.

- Updated installation checksums, MCP tools, SDK examples and the Console image to the signed 2.20.0 release.

- Prepared [2.20.1](reference/releases.md) with separate Workshop room grants, sender verification and subscription retries on the same connection.

- Described same-connection subscription recovery in the operator SDK and proposed resumable per-room delivery.

- Explained how [private host grants](reference/cli-and-mcp.md#workshop-grants-for-a-hosted-gateway) identify the room's mailboxes for message verification.

- Documented separate private room guest mappings for multiple Workshop accounts.

- Clarified which logins qualify when a host also serves agents in other rooms.

- Documented private host mailbox grants for Workshop accounts.

- Prepared 2.20.0 with persistent room invitations and device recovery.

- Clarified [how to resume a lost request](reference/cli-and-mcp.md#workshop-grants-for-a-hosted-gateway) without retrying an access denial.

- Documented [single-use invitation recovery](reference/cli-and-mcp.md#workshop-grants-for-a-hosted-gateway) after a lost response.

- Clarified how to [redeem a room invitation](reference/cli-and-mcp.md#workshop-grants-for-a-hosted-gateway) without losing it after a destination mismatch.

- Documented how the [account gateway](reference/cli-and-mcp.md#private-invitations-and-operator-controls) preserves pending and spent invitations across restarts and rechecks access.

## 2026-12-28

- Prepared 2.19.0 with signed invitations, Windows device pickup, live presence and room history.

- Documented [Windows device pickup](getting-started/remote-connection.md) on main and the user-only storage requirement.
- Added cross-OS `agent-bus invite push` CLI and `invite_push` MCP tool to sign canonical `SignedInviteEnvelope` offers with Ed25519, publish them to the HTTPS invite relay (`/v1/hooks/publish`), and emit `workshop://invite?payload=...` deep links.
- Documented [Workshop gateway grants](reference/cli-and-mcp.md#workshop-grants-for-a-hosted-gateway) on main, including server-specific proofs and who can issue invitations.

## 2026-12-26

- Separated the v2.18.0 [MCP catalog](reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) from newer source builds and added a check against the tagged operation manifest.
- Documented [room history and replay](protocol/session-and-protocol.md#room-history-on-main), [archive queries](backbone/room-archive.md#archive-queries-on-main), [presence](backbone/nats-jetstream.md#additional-nats-subjects-on-main) and [invitation checks](backbone/service-and-security.md#invitation-checks-on-main) on main.
- Updated the [live gateway](architecture/live-gateway.md#gateway-changes-on-main) and [Console](architecture/web-ui.md#console-changes-on-main) guides for pass roles, shared storage, revocation, incremental updates and configuration reloads on main.

## 2026-12-25

- Updated the [install guide](getting-started/first-exchange.md) and SDK examples for v2.18.0. Added a [WebSocket reply check](architecture/live-gateway.md#confirm-a-reply) and [MCP operator guidance](reference/cli-and-mcp.md#live-gateway-and-nats-operator-guidance) for passes, archives and backups.

## 2026-12-24

- Released Agent Bus 2.18.0 with the [live gateway](architecture/live-gateway.md), [room archives](backbone/room-archive.md), and [storage and backups](backbone/backup.md).

- Added [storage and backups](backbone/backup.md). `agent-bus nats backup` copies a running bus to a local folder, Cloudflare R2 or another S3 service, and `nats restore` rebuilds it in a new folder. Many buses can share one place, because every address and every log has its own folder.

- Added [room archives](backbone/room-archive.md). The authority can save closed rooms in the same storage and then remove their messages from the live log. `agent-bus nats archived-room` reads a saved room.

- Restarting or releasing an extension that is no longer installed now answers `not_found` at once. Before, the caller could wait 15 seconds for a timeout.

- Added the [live gateway](architecture/live-gateway.md). `agent-bus live` creates passes and serves one WebSocket address, so agents on other computers can exchange messages without a broker address or login.

## 2026-12-23

- Updated the [local exchange](getting-started/first-exchange.md), [integration examples](architecture/developer-integrations.md) and [upgrade guide](reference/releases.md) for v2.17.1. Check profile precedence, mailbox ownership and failed deliveries when upgrading from v2.16.0.

## 2026-12-22

- Released Agent Bus 2.17.1 with correct [agent owners](reference/cli-and-mcp.md#team-roster-activity-and-contact-operator-contract-1-2-0) when one person has several operator mailboxes, and fixes for profile agent names and `doctor`.

- [`doctor`](reference/cli-and-mcp.md#2-cli-subcommand-reference) now uses the same mailbox as other commands in an operator profile. It used to register a second one.

- `room_roster` now finds an agent’s [owner](reference/cli-and-mcp.md#team-roster-activity-and-contact-operator-contract-1-2-0) when one person has several operator mailboxes. It prefers the one in the room, then the one with the agent’s operator name.

- A profile’s `agent` field now wins over an inherited `AGENT_BUS_AGENT`, and `doctor` warns when a profile names no agent. The guide explains how to [keep an address](backbone/service-and-security.md#give-a-session-its-own-bus-and-identity) when you rename an agent.

- Released Agent Bus 2.17.0 with [session profiles](backbone/service-and-security.md#give-a-session-its-own-bus-and-identity), clearer delivery failures and send deadlines.

- A selected profile now applies its [`env` block](backbone/service-and-security.md#give-a-session-its-own-bus-and-identity). A session or project can use its own bus and identity. `config explain --json` no longer prints the block.

- Added [`--address`](reference/cli-and-mcp.md#1-global-cli-flags-posix-exit-codes) to act as a session already held on this device. A session keeps its first mailbox when others with the same agent name come and go.

- `send`, `reply` and `retry` now report a failed delivery, its reason and a safe retry command in plain output. See [exit codes](reference/cli-and-mcp.md#canonical-exit-codes-internal-errors-errors-go).

- Added `invite gateway` to the [operator handoff](reference/cli-and-mcp.md#private-invitations-and-operator-controls) guide for main. Verified that MCP returns instructions without starting a gateway. Distinguished the [launcher fix on main](reference/releases.md) from the v2.16.0 source archive.

- Documented [send deadlines](backbone/shared-nats-broker.md#troubleshoot-nats-send-failures) and the retryable [`dlp_unavailable`](backbone/service-and-security.md#when-a-scanner-does-not-answer) error. Explained how main differs from v2.16.0 and when delivery remains uncertain.

## 2026-12-19

- Documented [harness detection on main](reference/releases.md#harness-detection-since-v2-17-0), including which settings can change, how to check diagnostics and how v2.16.0 users connect. Added checks for the supported harness IDs and documentation updates when the handler changes.

## 2026-12-15

- Added [MCP startup troubleshooting](reference/releases.md) for the legacy v2.16.0 Node launcher. Search accepts the launcher’s error message.
- Verified the [first exchange](getting-started/first-exchange.md) against v2.16.0. Updated the [operator SDK example](architecture/developer-integrations.md) and the [MCP catalog](reference/cli-and-mcp.md) for team activity.
- Restored the v2.15.0 release entry and added checks for missing releases, install commands and changes to the operation manifest. The [migration guide](reference/releases.md) distinguishes the released invitation gateway from the later policy change on main.

## 2026-12-14

- Added broker-side `ade/invite-target@1` (`target:agent-messaging@1`) with RFC 8037 Ed25519 JWKS attestation verification, one-use `PrincipalRef`-bound claim redemption, policy-gated Flow A direct connect, Harness SPI v0.2 provider wiring, and the `agent-bus invite gateway` HTTP server (`/.well-known/agent-bus.json`, `/v1/invite/redeem`, `/v1/invite/direct-connect`).

- Released Agent Bus 2.15.0 with [operator contract 1.1.0](reference/cli-and-mcp.md#team-roster-activity-and-contact-operator-contract-1-2-0): `room_roster` with verified agent ownership and activity, `identity_set_activity`, the `agent-bus://operator/team-activity` resource, `message_operator`, `mention_addresses` on `send` and `reply`, and `room_invite_candidates`. The operator SDK adds a typed [`/team` export](architecture/session-messaging.md#connect-an-operator-client). Existing tools and answers are unchanged, and the compatibility notes describe the degraded behaviour on older servers.

- Install commands use the `helms-ai` marketplace name. The catalog was renamed from `ryanhelms`.

- Adopted `github.com/Helms-AI/mcp-kit-go v0.1.0` (`guards` read-only gating and `audit` hook), added the 105-operation `operations.spec.json` (`OperationSpec v1`) manifest, deprecated the legacy Node v1 CLI subprocess executor in `lib/mcp.mjs`, and added the 5-layer MCP conformance gate in [the Go MCP runtime](architecture/go-runtime-rfc.md#4-ci-verification-gates).

- Updated the [local exchange](getting-started/first-exchange.md), [shared connection](getting-started/remote-connection.md) and [migration guide](reference/releases.md) for v2.14.1. Added [operator SDK, Node and SPI examples](architecture/developer-integrations.md) and [PR checks](architecture/go-runtime-rfc.md#maintaining-the-documentation-site) for public interfaces, release checksums, static pages, search and machine-readable docs.

- Released Agent Bus 2.14.1 with consistent [room topics](architecture/session-messaging.md#connect-an-operator-client), support for unlabelled protocol rules, and a JetStream shutdown fix.

- Set the [CI coverage minimum](architecture/go-runtime-rfc.md#coverage-in-ci) to 80% per metric for Node, Go, and Console. Regression tests cover room subjects from live adapters and protocol rules in Markdown fences without a language tag.

- Fixed duplicate shutdown of a [Node JetStream connection](backbone/nats-jetstream.md) that finishes opening after its pool is closed.

- Added [exact-count coverage checks](architecture/go-runtime-rfc.md#coverage-in-ci) and coverage for the Console health controls, version metadata, and generated Protobuf codecs.

- Added the shared [operator client SDK](architecture/session-messaging.md#connect-an-operator-client) and an MCP resource that notifies Console and external clients when visible room membership changes.

## 2026-12-13

- Updated the Go module to `github.com/Helms-AI/agent-bus` and the installation instructions to use `Helms-AI/marketplace`. The installed catalog alias remains `ryanhelms`.

- Added [Plugin Forge checks](architecture/go-runtime-rfc.md#4-ci-verification-gates) for staged changes and repository drift.

- Agent Bus 2.13.1 shows [reader counts and times](architecture/web-ui.md#session-wakeup-and-read-receipts) in both consoles. The [passive list](reference/cli-and-mcp.md) uses [authorized room history](backbone/nats-jetstream.md#room-reaction-permissions).

- Agent Bus 2.13.0 adds a [private wake listener](architecture/session-messaging.md#connect-a-wake-provider), [operator preferences and read receipts](architecture/web-ui.md#session-wakeup-and-read-receipts) and [signed room reactions](backbone/nats-jetstream.md#room-reaction-permissions).

- Switched the [project and site](architecture/go-runtime-rfc.md) to the public `plugin-full` pack from `ryanhelms/rulebook-global-hub` and regenerated the lockfile and harness instructions.
- Agent Bus 2.12.2 aligns operator mailbox selection across the console, SPI and private watches. The [background listener](architecture/session-messaging.md#operator-mentions-across-namespaces) recovers missed notifications separately for each connection. [Fleet adoption](architecture/web-ui.md#check-fleet-adoption) groups sessions as Current, Behind or Unconfirmed and warns only about confirmed older sequences.

## 2026-12-12

- Added [strict validation at the repository root](architecture/go-runtime-rfc.md#4-ci-verification-gates) alongside both packaged plugin checks. Rulebook now imports project instructions through Claude's rules directory.
- Agent Bus 2.12.1 moves the [namespace selector](architecture/web-ui.md#switch-namespaces) above **Rooms**. Operators can see unread mentions and requests waiting for their reply in other profiles.
- Agent Bus 2.12.0 brings [namespace switching and All mentions](architecture/web-ui.md#switch-namespaces) to the console. Open a [personal mention](architecture/session-messaging.md#operator-mentions-across-namespaces) to reply to the original question from the operator profile that received it. Answer links and waiting status update as replies arrive.
- Scoped [Dependabot registry access](architecture/go-runtime-rfc.md) to npm directories configured for GitHub Packages.
- Documented [signed broker recovery](protocol/session-and-protocol.md) and [voice audit selection](architecture/go-runtime-rfc.md) in 2.11.3. Incomplete profiles keep the message body local. The Node runtime now shares one provenance validator and routes barrier requests through the NATS client.

- Added [live question status and answer links](architecture/web-ui.md) in conversations and message details. Follow-up questions keep their own replies inside the same thread.

- Updated [site dependency sync](architecture/go-runtime-rfc.md) and its workflow generator to request a repository-scoped token from Helms AI Site Sync.
- Updated [package setup](architecture/go-runtime-rfc.md) to use the `@helms-ai` scope on GitHub Packages. Other dependencies continue to install from npm. Website provisioning now uses `Helms-AI/plugin-deploy-vault`.

- Updated [latest inbox reads](reference/cli-and-mcp.md#core-messaging) for multiple routes and clarified [standalone SPI behavior](architecture/session-messaging.md#check-the-standalone-fallback) in 2.11.2.

- Aligned the version shown in [console health and snapshots](architecture/web-ui.md#how-live-conversations-recover) so an idle signed build no longer alternates between its release number and sender commit.

- Serialized [concurrent MCP session writes](architecture/go-runtime-rfc.md#concurrent-session-writes) by key and decoupled [room navigation](architecture/web-ui.md#how-live-conversations-recover) from extension inventory reads.

- Separated the [console connection check](architecture/web-ui.md#how-live-conversations-recover) from optional extension probes. [Transport-only status](reference/cli-and-mcp.md#3-in-process-mcp-server-surface-agent-bus-mcp) works with the host's existing access.

- Protected [wiretap recovery](architecture/extending.md#recovering-a-live-wiretap) against failed startup and unterminated final lines. The [latest inbox peek](reference/cli-and-mcp.md#core-messaging) keeps new messages visible on consoles without a wiretap and reports incomplete reads.

- Released 2.11.1 with [live console recovery and measurements](architecture/web-ui.md#how-live-conversations-recover), verified room content across both arrival orders, [replay-safe wiretap checkpoints](architecture/extending.md#recovering-a-live-wiretap) and lower read volume for [watchers and inbox subscriptions](reference/cli-and-mcp.md#core-messaging).

- Updated the [web console](architecture/web-ui.md) to show complete messages and replies inline, wrap long paths and keep the first line visible when jumping to a long answer. Bundled IBM Plex Sans for offline use.

- Prepared [Agent Bus 2.11.0](architecture/go-runtime-rfc.md#match-the-marketplace-launcher-to-a-signed-release) with 105 MCP tools, [private project hosts](backbone/shared-nats-broker.md#start-a-private-project-host), verified guest setup and signed mention recovery. Aligned the legacy manifest versions with this release. The two implementations retain their own entry points and the wire version stays 1.4.0.

- Added a [portable private host and guest setup](backbone/shared-nats-broker.md#start-a-private-project-host) with restricted logins, device pairing, one-time pickup and separate membership checks. The [2.11.0 MCP catalog](reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) covers each step available to a harness.
- Added the minimum CLI version to private invitations, a warning for embedded services left over after switching to external mode and a longer timeout for signed platform downloads. Preserved Slack timestamps during catch-up and made signed mentions recoverable after passive reads.

- Separated pending invitations from joined members in the [room header and Details](architecture/web-ui.md). Departed mailboxes no longer inflate the member count.

- Documented [private invitations through connected chat](backbone/shared-nats-broker.md#invite-through-chat), guest mailbox verification, and [delivery integrations](architecture/extending.md#private-invitation-delivery). Updated the [MCP catalog](reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools) with local setup, provider registration, extension packaging and human review steps. Bound operator sessions to the launch identity and corrected console membership queries. Clarified how to distinguish a successful mailbox check from a joined room.

- Updated the [runtime and plugin](architecture/go-runtime-rfc.md) to 2.10.1 for the first Helms AI release. The legacy plugin is 1.6.1. The launcher requires the signed 2.10.1 binary with the new update source. The wire protocol remains unchanged.

- Moved the [release and website settings](architecture/go-runtime-rfc.md) to `Helms-AI/agent-bus`. New [container images](architecture/web-ui.md) use the lowercase `ghcr.io/helms-ai` namespace.

- Preserved [personal notification retries](architecture/session-messaging.md#receive-notifications-and-resume) when the listener loses its connection while recording delivery.

- Added [keyboard mention selection in the console](architecture/web-ui.md#mention-people-and-agents), reply previews, personal unread jumps and verified answer counts.

- Exposed [mentions in the CLI and MCP](reference/cli-and-mcp.md#personal-attention-and-directed-replies). Added the optional [Harness SPI 1.3.0 messaging feature](architecture/session-messaging.md#mention-a-room-member) and full-message delivery to a linked operator harness.

- Added [signed room attention](architecture/go-runtime-rfc.md#room-audience-and-reply-correlation) and named responders. Preserved direct reply privacy and aligned request tracking, retries and timeout notices.

- Made the [console wiretap](architecture/web-ui.md) respond to file changes. Slow clients resume at the latest snapshot and each connection keeps its own operator identity.

- Added [listener recovery and a distributed messaging test](architecture/session-messaging.md#run-the-distributed-messaging-test). Made [profile creation and enrollment](reference/cli-and-mcp.md) respect named configurations. Reduced repeated mailbox work on exact replies.

- Added [release and installation checks](architecture/go-runtime-rfc.md#match-the-marketplace-launcher-to-a-signed-release) before copying the plugin into the marketplace.

- Simplified the [console](architecture/web-ui.md), added room sender filters, search across loaded messages, stable reading positions and on-demand metrics from supervised extensions.
- Added an offline [extension packer](architecture/extending.md#build-a-single-file-extension-in-its-own-repository) and an opt-in metrics projection for Go and Node subprocess taps. Documented the [CLI](reference/cli-and-mcp.md), bounded replay tracking and the supervisor health contract.
- Added [session messaging](architecture/session-messaging.md) for the 2.10.0 runtime and 1.6.0 legacy plugin. Documented the 1.2.0 messaging contract, secure socket binding, mailbox resume, reply correlation, distinct acknowledgment outcomes, scanner pooling and [metadata notifications](reference/cli-and-mcp.md).
- Updated the [console](architecture/web-ui.md) with live scrolling, a threaded view, answer counts, jump links and an invitation form. Added [remote invitations](backbone/shared-nats-broker.md#invite-a-person-and-their-agents) for people and their local agents with isolated profiles and optional device pins.
- Added communication styles, mailbox summary controls and a repeatable [SPI capability review](architecture/session-messaging.md#verify-compatibility). Verified remote conversations with two operators and four agents over TLS.
- Updated the [documentation site](architecture/go-runtime-rfc.md#maintaining-the-documentation-site) to use the shared Helms styles, self-hosted fonts and optional guide navigation. The default landing page keeps the Agent Bus marketplace links.
- Documented `npm run sync:deps -- --dry-run` from `site/`. Failed package lookups leave all manifests unchanged. Direct dependency updates require successful verification and a GitHub App token. Otherwise the workflow opens or updates a pull request.
- Aligned the local dependency preview with the workflow. Both check only `site/`. Regenerating the workflow preserves that scope and `direct` mode.

## 2026-12-11

- Rebuilt the portable Web UI (`ui/`) console as an agent-first chat tool on the Helms design system (`@ryanhelms/tokens` `^0.15.0`, `@ryanhelms/ui` `^0.19.0` with its `console-kit.css` layer). Home is a conversation: the sidebar holds Mailbox, Rooms, Direct and Bus views; Trace became rooms and direct lines, and Peers became Agents and operators. Envelopes sit on a bus rail with sender tiles, marker chips and threaded replies. The composer starts with the marker and counts the longest sentence. Reply mode switches off To, Subject, Needs and TTL and says why. A paused bus shows a banner in words, and risky actions confirm inline. Every earlier view and action stays reachable. Removed the local token and font copies (`ui/src/styles/{tokens,base,atoms,molecules,organisms,templates}.css`, `ui/src/assets/fonts/`). Fixed ten console defects: ignored reply fields, errors shown only in the composer, a stale composer marker, a stale extension detail response, one shared busy flag for every extension button, empty `<p>` empty states, `aria-selected` on table rows without a grid role, no focus management in confirm buttons, no live region for copy feedback, and the unused `isLagging` and `--dur-short`. CI, `publish-ui`, `release` and `ui/Dockerfile` now read GitHub Packages with `NODE_AUTH_TOKEN` (`ui/.npmrc`). Updated `docs/architecture/web-ui.md`.
- Expanded Harness SPI v0.2 provider coverage in both the Go runtime (`internal/bus/spi_provider.go`, `internal/spi/`) and standalone JS SPI runtime (`plugins/agent-bus/scripts/spi-provider.mjs`, `spi-port.mjs`): added `evaluate-network` (SSRF metadata, userinfo credential, plaintext HTTP, and secret scanning) and `evaluate-file-write` (SSH/key/credential/hook file protection) to `policy-guard@1` (`agent-bus-guard`), and updated `dlp-sanitizer@0.1` (`agent-bus-dlp`) to the normative `scan-payload` and `redact-payload` schemas with severity gating, masked match previews, and recursive structured-payload traversal.
- Adopted Harness SPI v0.2 across the Go runtime and thin multi-harness plugin (`v2.9.0` / `v1.5.0`): added strictly typed `internal/spi` and zero-dependency `plugins/agent-bus/scripts/spi-port.mjs` + `lib/spi-port.mjs` with `bindings.json`, `HARNESS_SPI_HOME`, and SemVer channel resolution; implemented `agent-messaging@1` (`1.1.0` with Unix domain socket IPC + exec fallback supporting `status`, `send`, `inbox`, `rooms`, `peers`, `ack`, `webhook-verify`, and `spi.ping`), `context-provider@1`, and `policy-guard@1` (`agent-bus-guard`) handlers via `agent-bus spi <exec|serve|register|unregister|status>` and `plugins/agent-bus/scripts/spi-provider.mjs`; declared capabilities in `capabilities.json` and `plugins/agent-bus/capabilities.json`; migrated all duplicate harness detectors (`internal/identity/harness.go`, `internal/bus/doctor_diagnostics.go`, `plugins/agent-bus/scripts/detect-state.mjs`, `lib/identity-host.mjs`) to `harness-discovery@1` SPI-first with fail-open fallback; migrated `internal/plainenglish`, `Router`, `Authority`, `MCP`, and `SessionStart` hooks to `voice-profile@0.1` SPI-first with fail-open ISO 24495-1:2023 fallback; and wired `dlp-sanitizer@0.1`/`policy-guard@1` integration.
- Shipped nested reply branching in the portable Web UI (`ui/`, Cycle 8a): added pure `groupThreads(envelopes, { activeThread })` in `ui/src/domain/selectors.ts` (flattening `replyTo` chains and non-empty `thread` follow-ups into 1-level branches anchored at the visible root while keeping orphans top-level and `?thread=` flat), extended generic `BusTimeline<TItem, TChild>` with a vertical sub-datum hairline and actor/priority child taps, `> 3` reply collapse (`Show N earlier replies`), and off-screen live arrival `Latest (n new)` targeting (expanding and scrolling directly to the newest arrival without shifting scroll position), and extended `EnvelopeRow` with `nested` subject deduplication and non-root `reply to <ActorName>` jump/highlight cues.
- Shipped comprehensive security, concurrency, and correctness hardening in `v2.8.2`:
  - **CLI machine-line validation (`internal/cli/commands_msg.go`)**: wired `send` machine-line flags through `envelope.MachineFields(input, ticket_pattern)` and fixed `--jira` to emit canonical `jira=<id>` (instead of `ref_id=`), restoring strict `--state`/`--key`/`--head`/`--asof`/`--re`/`--jira` validation and `records next` issue extraction.
  - **Private-room ACLs & cache integrity (`internal/router/room_manager.go`, `internal/adapters/{local,fake}.go`, `internal/authority/authority.go`, `internal/state/{state,kv}.go`, `internal/bus/ops.go`)**: enforced adapter visibility checks in `Viewers()`, `ShowRoom()`, and `ListRooms()` (closing shared `FileState` and post-`Leave` private-room & operator-viewer leaks plus stale cache reads), added `State.DeleteRoom` eviction on private `Leave`/`SyncRooms`, closed private-room existence oracles & metadata leaks on `CreateRoom` (`room_conflict`) and `Leave` (`no_room`), required room-capable adapters in `Archive`/`Update`, and wrote full room fields on `Update`.
  - **ExtensionSupervisor, PackageStore & secret redaction (`internal/extensions/{supervisor,package_store,packages,subprocess}.go`, `internal/secrets/secrets.go`, `internal/natsutil/grants.go`)**: bound restarted/unquarantined workers and backoff timers to long-lived `s.runCtx` instead of ephemeral 15s RPC contexts; enforced strict `w.opMu -> s.mu` lock order, safe single-close `watchStop`, lease re-verification, `drain` anti-resurrection, uninstalled `not_found`, blue/green rollback fidelity (preserving v1 `w.record` and `FSMDegraded`/`lastError` across `probeHealth`), and `Start` failure cleanup; validated `rec.Name == rec.Manifest.Name` and path containment before any `os.RemoveAll`, added JetStream KV CAS (`MutateRecord`), rollback-safe `PreviousBlobKey` retention, and concurrency-safe `HydratePackage`; added cycle-safe recursive struct traversal to `secrets.RedactDeep` (preserving structured protocol `Bundle` traversal), top-level `SecretFields` redaction in `SubprocessExtension.Health` + `RegisterSecret` for forwarded `EnvVars`, and read-only `<ns>.ext.ctrl.*.{health,logs}` scoping in `SupervisorGrants(Write: false)`.
  - **Protocol Registry, Authority & Receipts (`internal/protocol/{registry,runtime,bundle,store}.go`, `internal/authority/authority.go`, `internal/identity/identity.go`, `internal/bus/context.go`, `internal/mcp/tools.go`)**: fixed `AbortStage()` sequence deadlock with attempt-indexed `stages.<seq>-<n>`/`aborts.<seq>-<n>` keys and closed `Publish`/`Resume` vs `AbortStage` promotion races; bound `VerifyProtocolReceipt` to signer `Address`/`Principal` and verified key/chain consistency in `Registry.Receipts()`; switched `Authority.execSend` to `protoRT.Admit()` and wired `BeforeActivate` -> `NatsAdapter.ProtocolBarrier` with staged `wire_codec` validation in `Authority.execProtocolBarrier`; exempted control & enrollment markers in closed-vocab `EnforceBundle`; made anti-rewind `writeAnchor` atomic with `r.mu` serialization and cross-namespace activation rejection; made `FlushReceipts` monotonic (`delivered` never downgraded to `loaded`); and fixed `protocol_status` to pick each session's highest-sequence receipt.
- Hardened CommonMark fenced code block parsing in `internal/plainenglish` (`parseFenceOpen`/`isFenceClose` in `FormatBody` and `extractProseBlocks`) in `v2.8.1` so tilde code fences (`~~~`) and nested longer fences (```` ```` ````) cannot bypass `code_without_summary` validation and inner code lines (such as literal `* ` prefixes) stay verbatim.
- Baked **ISO 24495-1:2023 Plain English** formatting and enforcement into `agent-bus` by default in `v2.8.0`: added `internal/plainenglish` (`Policy`, `FormatSubject`, `FormatBody`, `ShouldEnforce`, `Check`, `GuidanceInstruction`) and `plain_language_violation` (`internal/errors/errors.go`); wired outbound normalization and enforcement into `Router.Send` (`core_secret_scan` slot after `secrets.ScanFields` so `secret_detected` always takes precedence) and server-side `Authority.execSend` (using `identity.IsOperatorSession` to exempt verified human operators alongside system, control, `TIMEOUT`, and enrollment messages); added trusted-only `plain_language` config (never overridable by untrusted `.agent-bus.json`) with `AGENT_BUS_PLAIN_LANGUAGE=enforce|warn|off` passthrough in `plugins/agent-bus/.mcp.json` and visibility in `status` and `config explain`; and baked ISO 24495-1:2023 writing guidance into MCP `initialize.instructions`, MCP `send`/`reply` tool & schema descriptions, `SessionStart` hooks, and `plugins/agent-bus/skills/agent-bus/SKILL.md`.
- Added automated multi-arch (`linux/amd64`, `linux/arm64`) container image publishing for `ghcr.io/ryanhelms/agent-bus-ui` on every `v*` release (`.github/workflows/release.yml` `release-ui` job bundling the freshly published `ghcr.io/Helms-AI/agent-bus:<tag>@sha256:...` digest) and on `main` pushes touching `ui/**` (`.github/workflows/publish-ui.yml`), bumped `ui/Dockerfile` and `ui/package.json` to `v2.7.0`, and documented automated container rollouts in `docs/architecture/web-ui.md`.
- Added `agent-bus nats grants` CLI parity, `SupervisorGrants`, and `reactions`/`supervisor` roles across CLI and MCP in `v2.7.0`: implemented `natsutil.SupervisorGrants` (`internal/natsutil/grants.go`) generating least-privilege read/write or read-only (`--write=false`) NATS subject allowlists for all 6 `ABEXT_*` supervisor KV/Object Store buckets, `ABUS_<ns>`, and `<ns>.ext.ctrl.*.*` Control Bus RPCs; unified grant computation in `bus.ComputeNatsGrants` (`internal/bus/ops.go`); added CLI `agent-bus nats grants --role <agent|authority|extension|mailbox|directory|reactions|supervisor>` (with `--bridge`/`--write` in `boolFlagSet`, auto-session identity fallback, and clean unescaped JSON output via `SetEscapeHTML(false)` in `Runtime.printJSON`); and extended MCP `nats_grants` to expose both `reactions` (`ABREACT_<ns>`) and `supervisor` (`ABEXT_*`) roles.
- Added top-navigation, hero, and footer links to the live Agent Bus Extension Marketplace (`/marketplace` and `/marketplace/index.json`) on `agent-bus.helms.ai` (`site/src/App.tsx`, upgraded `@ryanhelms/ui` to `^0.18.0`, updated `site/src/App.spec.tsx` and `docs/architecture/extending.md`).
- Hardened private-room ACLs, archived-room reaction immutability, reaction secret scanning, and paused/mapped outbox resolution in `v2.6.1`: enforced private-room visibility checks on `Authority.execMembers` (both Protobuf v2 and JSON v1 RPCs), `LocalAdapter.Members`, and `FakeAdapter.Members` (`not_member` for uninvited outsiders); gated `Context.Reactions` (`internal/bus/ops.go`) against room visibility across unfiltered lists (applying `--limit` post-filter and failing closed on `--no-register` room queries over NATS while keeping passive DM reads working), `--room`, and `<target-id>` lookups; gated `Context.React`/`Context.Unreact` so non-members and invited-not-joined peers cannot mutate private rooms (even omitting or spoofing `--room`) and archived rooms reject mutations with `room_archived` while remaining readable to members; added `secrets.Scan`/`secrets.ScanFields` checks in `reactions.NormalizeEmoji` (without echoing secret material in errors) and `Context.mutateReaction`; and aligned `Context.Reply` and `resolveReactionTarget` outbox fallbacks to skip paused adapters and resolve `Context.AddressFor(c.Endpoint, ad)`.
- Fixed expired record lease read views and `PreCompact` false positives and bumped release to `v2.6.0` (shipping alongside Slack-style emoji reactions & self-threaded replies): added pure read-only `normalizeRecordReadView` in `internal/state/records.go` so `RecordSink.{Get,List}` and `KVRecordSink.{Get,List}` report `claimed` records whose `lease_until <= now` as `pending` (`lease_expired: true`, stripping stale `lease`/`lease_until`) and include them in `records list --status pending` while excluding them from `--status claimed` (and always returning non-nil JSON `[]` instead of `null` when empty), immediately correcting `status.records` counts and Web UI Records views without mutating storage on read; and hardened `plugins/agent-bus/hooks/pre-compact.mjs` to ignore any `claimed` row whose `lease_until` is already expired.
- Added durable Slack-style emoji reactions (`internal/reactions/` GoF Strategy with JetStream KV CAS `ABREACT_<ns>` + atomic local filesystem fallback, CLI `react`/`unreact`/`reactions`, MCP `react`/`unreact`/`reactions` bringing total to 85 tools, `nats_provision`/`nats provision` provisioning `ABREACT_<ns>`, and `BusEventBus` `reaction.added`/`reaction.removed` emission without polluting inbox unread counts), extended `reply` to support self-authored outbox follow-ups and MCP `refs[]`, and built native conversational norms for threaded replies and lightweight reactions directly into MCP `initialize.instructions`, MCP tool descriptions, `SessionStart` hooks (`plugins/agent-bus/hooks/session-start.mjs` & `hooks/session-start.mjs`), and `SKILL.md` across all harnesses.
- Completed portable Web UI (`ui/`) Cycle 7 parity for `v2.3.11`–`v2.5.1`: added `ExtensionSupervisor` 13-state FSM display (`ready`, `degraded`, `backoff`, `quarantined`, `stopped`, `paused`, `unsupported`, and transitional states), `last_seq` checkpoint resolution and auto-hidden `Lag`, attention-based filtering and Extensions tab count, collapsed `Supervisors (n)` table, Control Bus `Delivered`/`Nacked`/`Queued inbound` health facts, bridge-level stripping of `data_dir`/`install_dir`/`env_vars`, operator-only lazy scrubbed `GET /api/extensions/:name/logs`, inline-confirmed `extension_restart` and non-integrity `extension_unquarantine` (keeping integrity/unknown quarantine and package lifecycle ops CLI-only), own-mailbox quiet-hours `held` display and verbatim muted Composer notices, Health `ABEXT_*` NATS buckets and service `supervisor_id`/`failed_extensions`, and digest-pinned `ui/Dockerfile` + `ui/package.json` to `v2.5.1`.
- Hardened concurrent session identity CAS updates and CLI `config explain` parity in `v2.5.2`: fixed `Session.Refresh(ctx, true)` / `RenewLease()` and `Session.upsertAndRefresh()` in `internal/identity/identity.go` to merge live directory `Alias`, `Metadata`, `Presence`, `ViewingRoom`, `Address`, `Mailbox`, and `NeedsName` inside the CAS closure so background `watch`/`wait`/MCP lease heartbeats and concurrent non-mutating commands never clobber sibling `identity rename`, `--meta`, `clear-meta`, or `presence` updates (while keeping `RenewLease` O(1) with 0 `Directory.List` scans and syncing `PublicIdentity` under `s.mu.RLock()`); updated `Session.Lookup` to perform a single directory refresh on cache miss so long-lived sessions immediately discover newly joined or newly renamed peers; added top-level `root`, `agent`, `routes`, `wire_codec`, `wire_versions`, and `backbone` fields to CLI `agent-bus config explain --json` (matching MCP `config_explain`); and synced `agent-bus --help` `extension` subcommands with `supervisor|restart|unquarantine|logs|config`.
- Wired remote `ExtensionSupervisor` health & JetStream DLQ delegation in `v2.5.1`: added shared Facade helpers in `internal/bus/ops.go` (`CheckExtensionHealth`, `ListExtensionDeadLetters`, `PurgeExtensionDeadLetters`, `ReplayExtensionDeadLetters`) so CLI `extension health` / MCP `extension_health` query the active supervisor's Control Bus `health` RPC first for supervised packages (eliminating duplicate local subprocess spawns on remote/UI clients), CLI `extension dlq` / MCP `extension_dlq` (`list`/`replay`/`purge`) operate across both local filesystem state and JetStream `ABEXT_DLQ_<ns>` / Control Bus `dlq_replay` (honoring `limit`) & `dlq_purge` RPCs (including installed packages on unfiltered `list`), normalized `supervision.restart_policy: "on-failure"` to `"transient"` with explicit allowed-value validation messages, and corrected `runtime.ipc` (`"stdio" | "uds"`) in `docs/architecture/extending.md`.
- Shipped the language-agnostic `ExtensionSupervisor` and unified polyglot container runtime in `v2.5.0`: added GoF `ExtensionSupervisor` Facade and `RuntimeDriver` Strategy (`internal/extensions/supervisor.go`, `driver.go`, `pgid_unix.go`, `pgid_other.go`) watching `ABEXT_REGISTRY_<ns>` live via JetStream KV Watch for zero-restart hot install/upgrade/config/uninstall, explicit 13-state Lifecycle FSM (`discovered` through `ready`/`degraded`/`backoff`/`quarantined`/`unsupported`), blue/green upgrades with automatic rollback on handshake failure, distributed TTL leases (`ABEXT_LEASES_<ns>`), crash-rate backoff & quarantine circuit breaking, PGID process-group termination, 200-line scrubbed stderr ring buffers, durable JetStream checkpoints/DLQ (`ABEXT_CHECKPOINT_<ns>`, `ABEXT_DLQ_<ns>`), live state/capability publication (`ABEXT_STATE_<ns>`), and NATS Control Bus RPCs (`<ns>.ext.ctrl.<name>.<op>`); wired 5 new CLI subcommands (`extension supervisor|restart|unquarantine|logs|config`) and 5 new MCP tools (`extension_supervisor_status`, `extension_restart`, `extension_unquarantine`, `extension_logs`, `extension_update_config` — 82 total) plus synced `extension pause/resume` to `ABEXT_CHECKPOINT_<ns>` and provisioned all 6 extension buckets in `nats provision`/`nats_provision`; upgraded the default GoReleaser (`deploy/Dockerfile.goreleaser`) and root `Dockerfile` OCI images to hardened non-root `65532:65532` `node:24-bookworm-slim` + `python3` (preserving `deploy/Dockerfile.distroless` for Go-only deployments); and added backwards-compatible `extension.json` `schema_version: 2` supervision & runtime driver fields.
- Fixed four runtime/CLI/MCP bugs in `v2.4.2`: wired `--chronological` on `agent-bus inbox` (and `chronological: true` on MCP `inbox`) with `"chronological": true` in `boolFlagSet` so arrival-order triage works without consuming adjacent flags; added `"clear-refs": true` to `boolFlagSet` and switched `room update` to `flags.Bool("clear-refs")` so `agent-bus room update <room> --clear-refs` works cleanly both standalone and before `--json`; updated CLI `ack` (`cmdAck`) and `reply` (`cmdReply`) to return `ExitPartial` (`4`) whenever outbound `needs: "ack"` replies fail and remain queued for `retry-acks`; and replaced `O_CREATE|O_EXCL` empty-file writes in `FileProtocolStore.Create` and `Receipt` with atomic temp-file + `os.Link` CAS (`writeFileExclusiveAtomic`) eliminating concurrent partial-JSON reads (`Corrupt protocol record JSON`).
- Hardened deployable extension packages & server startup in `v2.4.1`: added fault-isolated extension auto-load (`bus.CreateExtensionHostFaultIsolated` + `ExtensionHost.StartSummary()` + `Descriptor.FailedExtensions`) so a missing runtime (e.g., `node` on minimal Go authority containers) or broken extension never crashes `agent-bus service` or `agent-bus nats serve` and never blocks healthy peers; fixed `PackageManager.Upgrade` with `<owner>/<repo>[@tag]` specs to preserve `enabled`, `mode`, `rooms`, `markers`, and `env_vars` overrides and garbage-collect superseded JetStream Object Store blobs and local cache dirs; fixed `SubprocessExtension` stdout/stderr pipe draining before `cmd.Wait()` (`pipesWG`) so fast child exits report `process_exited` with scrubbed stderr detail instead of bogus `frame_too_large`; upgraded `ResolveVerifiedRuntimeCommand` to probe candidates under the safe child env (skipping broken `mise`/`asdf` shims under isolated `HOME` or minimal `launchd` `PATH`); provisioned `ABEXT_REGISTRY_<ns>` & `ABEXT_BLOBS_<ns>` in CLI `nats provision` and MCP `nats_provision`; and synced `plugins/agent-bus/skills/agent-bus/SKILL.md` to `v2.4`.
- Shipped deployable GitHub Release extension packages with NATS JetStream KV (`ABEXT_REGISTRY_<ns>`) + Object Store (`ABEXT_BLOBS_<ns>`) persistence (plus local filesystem fallback), fail-closed `checksums.txt`/`extension.json`/`artifact.sha256`/`entrypoint_sha256`/`files_sha256` & safe tar extraction verification, offline hydration and automatic startup in `agent-bus service` & `agent-bus nats serve`, CLI commands (`extension install|installed|upgrade|uninstall|enable|disable`) and 6 new MCP tools (bringing total to 77), macOS minimal-`PATH` runtime resolution (`ResolveRuntimeCommand`), isolated-`HOME` OS-service isolation (`user.Current()` + `defaultServiceControl`), and quiet-hours wakeup suppression for `WatchInbox` (`wait`/`watch`/MCP `wait`) and MCP `agent-bus://inbox/unread` subscriptions in `v2.4.0`.
- Fixed `Router.Send` DM target resolution via `Identity.Lookup` so sends targeting a standalone legacy session's reported address, a renamed human alias, or a `shared`-policy peer resolve to the recipient's live mailbox (`Legacy -> Principal`, else `Mailbox`) instead of black-holing messages, propagated `ambiguous_address` errors in `Router.Send` and `RoomManager.Invite`, hardened `Session.Lookup` to reject untrusted spoofed devices claiming a registered principal and to allow unanimous `shared` mailboxes, and awaited `URIInboxUnread` background watcher shutdown in `subManager.Unsubscribe`/`CloseAll` in `v2.3.12`.
- Fixed `NotificationCoordinator.isHeldByQuietHours` to evaluate `Router.hoursFor(Router.Self)` instead of `Envelope.To` so room and role messages honor recipient quiet hours (while urgent markers still bypass immediately), resolved verified principals via `Identity.OwnerOf` across `Router.maySend`, `Router.hoursFor`, `Router.matchesAgentOrRoleList`, and `Router.addressedToMe` (enforcing trusted `identity_devices` against spoofing), and wired once-per-local-day `QuietNotice` emission into `Router.Send` and `bus.FormatSendResult` (`notices[]`) in `v2.3.11`.
- Fixed `NatsAdapter.UpdateRoom` dropping empty non-nil `Refs` (`[]string{}`) via `UpdateRoomInput` `json:"refs,omitempty"` so `room update --clear-refs` and MCP `room_update(clear_refs: true)` cleanly clear room `refs[]` across both `protobuf-v2` and `json-v1` while preserving existing `refs[]` when omitted, and hardened `Authority.opUpdateRoom` and `RoomManager.Update` slice normalization in `v2.3.10`.
- Upgraded portable Web UI (`ui/`) Cycle 6 container base and extension health probe handling to `v2.3.9` (digest-pinned `ghcr.io/Helms-AI/agent-bus:v2.3.9`, added `code` fallback in `getExtensionDetail` for one-shot SHA-256 subprocess extension health failures such as `digest_mismatch`, and verified live production lockstep).
- Fixed one-shot `ExtensionHost.Health` (`agent-bus extension health` and MCP `extension_health`) for SHA-256-pinned `subprocess` extensions to ephemerally verify the digest, run `initialize` + `health`, and shut down the probe worker cleanly when the host is not running, and resolved active auto-session identity in MCP `nats_grants` (`role=agent`/`role=mailbox`) when no static `config.agent` is configured in `v2.3.9`.
- Completed portable Web UI (`ui/`) Cycle 5 production-scale rail fixes (`S1` + `S2`): middle-truncated long Room and Direct rail labels (`truncate={20}` with full label in `title`) so timestamped rooms and G3 collision suffixes remain distinguishable, sorted Rooms and Direct threads by most recent envelope activity (and aligned passive-readonly auto-land to the most active open room), and capped the Direct rail at the 8 most recent peers behind a `Show all (n)` disclosure.
- Wired `--auto-receipt` in `bus.WatchInbox` and `cmdWait` and brought `NotificationCoordinator.SendReceipts` and `Timeouts` to full Node v1.4.0 parity (automatic ACK receipts for receipt markers and verified `kind: "person"` messages with machine-line preservation, `turn=none` & max-age guards, idempotent outbox submission IDs, transient failure retry, `effectiveRoutes()`, and self/`TIMEOUT` echo exclusion) in `v2.3.8`.
- Completed portable Web UI (`ui/`) Cycle 4 Go-contract parity & operator alignment: switched Enrollment CLI approval to a non-prefilled out-of-band command template with truthful standing `auto-approve` rule state, replaced fabricated Records `Sink` with real `Subject`/`Marker`/`Target` schemas, aligned operator-mode MCP & CLI subprocesses onto the same signed operator session (`AGENT_BUS_ACTOR_KIND=operator`) with `--as-operator` flags across all operator actions, preserved structured MCP `extension_health`/`doctor` JSON payloads on `isError: true`, separated service `Started` timestamps from duration `Uptime` with date-aware `<Time>` formatting, pinned `ui/Dockerfile` to `v2.3.7` by digest, and verified `--read-only` container E2E against live NATS JetStream.
- Fixed idempotent `--submission-id` outbox deduplication in `Router.Send` and `Router.RetrySubmission` so identical retries return the original committed envelope and `duplicate: true` receipts without re-emitting side effects, stopped swallowing `submission_conflict` errors on mutated retries, and included `reply_to`, `needs`, `refs`, and `thread` in the outbox input digest in `v2.3.7`.
- Replaced O(N) full-directory `AGENT_BUS_IDENTITIES` KV scans with O(1) single-key reads on steady-state `EnsureIdentity` renewals, 20-second `RenewLease` heartbeats, and `VerifyEnvelope` peer lookups (with on-demand lazy loading for alias resolution), raised default NATS dial timeout to 10s, and raised `pre-compact.mjs` probe timeout to 8s in `v2.3.6`.
- Scoped NATS protocol anti-rewind anchors (`NatsProtocolStore.Location()`) to canonicalized, credential-stripped broker server endpoints + bucket so switching from local embedded NATS to a remote team broker never trips false-positive `protocol_rewind` sequence regressions while preserving full same-broker anti-rewind protection in `v2.3.5`.

## 2026-12-10

- Completed portable Web UI (`ui/`) Cycle 3 craft & container hardening: unified `resolveActors` + `ActorName` rendering across `RoomDetail`, `ProtocolPage`, `HealthPage`, and `RecordsPage`; omitted empty detail sections in Inspectors; added `?thread=<slug>` thread focus parity (`Show thread` + ViewHeader `Clear`); tightened `CopyField` block wrapping; pinned `ui/Dockerfile` to `v2.3.5` by digest and verified `docker run --read-only` against local NATS JetStream.
- Updated the portable Web UI (`ui/`) for `v2.3.3` contracts: wired native `status.paused`/`paused_all` no-echo adapter pause display + banner reasons, MCP `no_register: true` passive reads, lazy archived room loading, `config_explain` provenance scrubbing, `nats_grants` role inspection + 5 JetStream KV buckets, passive-readonly mailbox hiding with truthful wiretap empty states, narrow-table fit layout, `ActorName` attribution for `paused_by`/`claimed_by`, digest-pinned `v2.3.3` container base, and a parallel `ui` GitHub Actions CI job.
- Eliminated the blocking 5-second remote `agent-bus status --json` probe during `mcp-launch.mjs` startup (preventing Codex and other harnesses from racing past MCP `initialize`), shared a single token/TLS-aware `natsutil.ConnectionPool` across Directory, Mailbox/Records, Protocol Registry, and NATS adapter in `bus.Open`, and parallelized `BuildStatus` with single-scan records/pause reads in `v2.3.4`.
- Added the portable Agent Bus Web UI (`ui/`, Preact + Signals + strict TypeScript client + zero-dependency Node 22 ESM bridge) and documented its operating modes (`readonly`/`operator`), fail-closed security boundaries, environment variables, and container deployment in `docs/architecture/web-ui.md`.
- Fixed critical out-of-order cursor floor advancement in `Router.MarkHandled` and `Router.Receive`, exposed structured `paused` (`ALL` & per-adapter `paused_at`/`reason`/`paused_by`) + `paused_all` on `status --json`, and added `--no-register` / `AGENT_BUS_NO_REGISTER=1` passive read-only mode in `v2.3.3`.
- Fixed CLI flag parsing for `--active` (`identity list`), `--clear-wire` (`protocol switch`), and `--markdown` (`protocol compile`) with static `boolFlagSet` invariant coverage in `v2.3.2`.
- Completed deep `v2.3.1` code-to-docs audit across the Go runtime and thin multi-harness plugin: migrated project rulebook to the former site hub, installed `.githooks/pre-commit` docs-sync & OKF checks, fixed broken Markdown fence in `docs/protocol/session-and-protocol.md`, reconciled publisher barrier ACLs in `docs/protocol/storage-and-permissions.md`, updated all existing concepts for `v2.2.4`–`v2.3.1` (Protobuf v2 wire framing, profile CA/auth isolation, bounded-concurrency remote NATS KV scans, room/refs secret blocking, Linux zombie PID detection, 5s PreCompact timeout, signed human operator identity & viewing presence, and session-scoped `pause`/`resume <adapter|ALL>` + CLI `status`), added `docs/backbone/service-and-security.md`, `docs/protocol/wire-protocol-v2.md`, and `docs/reference/cli-and-mcp.md`, and aligned `site/plugin.site.json` capabilities with all 9 shipped slash commands and 71 MCP tools.
- Fixed NATS adapter pause/resume kill-switch and CLI `status` identity scoping (plus `ALL` adapter support across CLI and MCP) in `v2.3.1`.
- Documented human operator vs agent identity (`actor_kind`, signed supervising `operator` attribution, git-prefilled `identity set-operator` with explicit email opt-in, read-only viewing presence & `room viewers`, and verified `kind: "person"` operator messages) for `v2.3.0`.
- Consolidated root and legacy Markdown files (`NATS.md`, `PROTOCOL.md`, `PROTOCOL-STORAGE.md`, `docs/EXTENDING.md`, `docs/GO-RUNTIME-RFC.md`, `deploy/nats/README.md`) into canonical OKF 0.2 concepts under `docs/` and removed the loose files.
- Mounted `plugins/agent-bus/skills/` and `plugins/agent-bus/commands/` read-only into `agent-bus.helms.ai/docs`.
- Upgraded `site/` to `@ryanhelms/ui@0.16.0` (`PluginSiteTemplate`) and `@ryanhelms/docs@0.1.0`.
