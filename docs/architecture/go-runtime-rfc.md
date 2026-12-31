---
type: Architecture
title: Go v2 Runtime Architecture
description: Single-binary Go module boundaries, pure-Go crypto and TLS, typed Protobuf v2 wire framing, thin multi-harness plugin layout, and CI verification gates.
status: stable
tags: [architecture, go, runtime, crypto, protobuf, mcp, plugin, supervisor]
generated:
  by: process:codex
  at: "2026-12-31T14:06:00Z"
stale_after: "2027-03-31T14:06:00Z"
---

# Agent Bus Go v2 Runtime Architecture

`agent-bus` ships as a **single static Go binary** (`github.com/Helms-AI/agent-bus`) paired with a thin, text-only multi-harness plugin under `plugins/agent-bus/` and a default polyglot OCI container image (`Go + Node 24 + Python 3`, non-root `65532:65532`). It maintains 100% cryptographic and wire interoperability with Node v1.4.0 (`wire_version: "1.4.0"`) while adding typed Protobuf v2 wire framing (`wire_versions: ["1.4.0", "2.0.0"]`), embedded NATS JetStream with pure-Go TLS, in-process MCP (`105` tools + `5` subscribable resources + `4` resource templates), durable Slack-style emoji reactions (`ABREACT_<ns>` KV + local fallback), a live language-agnostic `ExtensionSupervisor` backed by 6 JetStream buckets (`ABEXT_REGISTRY/BLOBS/STATE/LEASES/CHECKPOINT/DLQ_<ns>`) and Control Bus RPCs, signed binary auto-updates, and Ed25519-authenticated human operator attribution (`v2.3.0`).

## 1. Core Architectural Invariants

1. **Transport-only boundary:** `agent-bus` transports envelopes, enforces signed protocols, manages room membership and Claim Check `refs[]`, queues `RecordSink` items, and hosts Backbone Extensions. It never tracks tasks, calls external ticket tracker APIs, or schedules agent work.
2. **NATS JetStream canonical backbone:** `ABUS_<namespace>` is the authoritative event journal; `ABNONCE_<namespace>` guards one-time replay nonces; JetStream KV buckets back the session identity directory (`AGENT_BUS_IDENTITIES`), signed protocol history (`AGENT_BUS_PROTOCOL` / `TEAM_PROTOCOL`), per-agent mailboxes (`<base>_<sha256[:32]>`), and shared records (`<base>_RECORDS`).
3. **Dual-codec wire compatibility:** `internal/wire` supports both JSON v1 (`application/json`) and zero-reflection Protobuf v2 (`application/x-agent-bus-v2+protobuf` + `AB2\x00` prefix) with verify-before-parse `SignedFrame` and binary `SealedFrame` — see [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md).
4. **Offline & legacy fallback:** Standalone `routes: ["local"]` filesystem mailboxes and `routes: ["slack"]` configurations remain fully compatible with v1.4.0 on-disk and wire formats.
5. **Pure-Go cryptography & TLS:** Zero runtime dependencies on `node`, `bash`, or `openssl` inside the binary. Ed25519, X25519 (`crypto/ecdh`), HKDF-SHA256 (`crypto/hkdf`), AES-256-GCM (`crypto/cipher`), X.509/TLS (`crypto/x509`, ECDSA P-256), and NKeys Curve (`xkv1` / XSalsa20-Poly1305) execute natively in Go.
6. **Canonical JSON parity:** `internal/canonical` serializes deterministic JSON with HTML escaping disabled (`<`, `>`, `&` preserved literally to match ECMAScript `JSON.stringify`), sorted keys, compact framing, and strict rejection of unsafe keys (`__proto__`, `constructor`, `prototype`).

### Concurrent session writes

Concurrent MCP calls can open separate directory handles for the same session. Within a process, the NATS directory serializes updates to each session key. A canceled request stops waiting, and the last caller removes the idle queue. Lease checks read the clock after acquiring the turn. Independent session keys can proceed in parallel. JetStream compare-and-swap and the existing lease and signature checks still protect updates across processes.

### Room audience and reply correlation

A post goes to the room only when `to` equals `room`. A direct reply stays bound to its mailbox, even when it carries room context or a mailbox shares a name with another room. The wiretap verifies post signatures for the console. Direct posts with room context never select a shared Slack channel.

The signed `urn:agent-bus:attention:v1?` reference carries up to 12 verified member addresses and a subset of expected responders. It changes neither membership nor command authority. The outbox retains the selected recipients across retries. The router reconciles each expected address with authenticated answers on the original message and thread. A single pending set drives inbox triage, requests and deadlines.

## 2. Go Module & Package Layout (`github.com/Helms-AI/agent-bus`)

| Package | Architectural Role | Responsibility |
| --- | --- | --- |
| `cmd/agent-bus` | Entrypoint | Wires `cli.Run` with `service`, `setup`, and `updater` handlers and returns POSIX exit codes (`0`/`1`/`2`/`3`/`4`). |
| `internal/version` | Release Metadata | `Version` (see [releases](../reference/releases.md)), `WireVersion` (`1.4.0`), `WireVersions` (`["1.4.0", "2.0.0"]`), `DefaultWireCodec` (`auto`), `SenderTag`, and `--version --json` descriptor. |
| `internal/errors` | Error Taxonomy | Canonical `BusError` catalog (`category`, `retryable`, `cliExit`, `mcpCode`) aligned with `lib/errors.mjs`. |
| `internal/canonical` | Canonicalizer | Deterministic canonical JSON bytes, `DecodeRaw`, `DropUnsafeKeys`, `DeepMerge`. |
| `internal/crypto` | Crypto Primitives | Ed25519 domain signatures, X25519+HKDF-SHA256+AES-256-GCM grant seal/open, 8-word fingerprints, NKeys Curve `xkv1`. |
| `internal/secrets` | Guard & Scrubber | 16 RE2-safe secret patterns, 2,048-entry LRU process secret registry, `Scan`, `ScanFields`, `ScrubText`, `RedactDeep`. |
| `internal/spi` | [Harness SPI v0.2 port](session-messaging.md) | Strictly typed Go generics/interfaces for `agent-messaging@1` (`1.3.0`), `harness-discovery@1`, `voice-profile@0.1`, `context-provider@1`, `policy-guard@1`, and `dlp-sanitizer@0.1` over Unix IPC, exec, state, and static transports. |
| `internal/plainenglish` | Plain English Guard & Formatter | Uses the built-in ISO 24495-1:2023 policy when `voice-profile@0.1` is missing, incomplete or contains null entries in its formatting rules or principles. After a local pass, `CheckWithSPI` sends text only to the provider that supplied the validated profile and explicitly advertised `audit-text`. An unavailable, malformed or mismatched audit preserves the local result. A valid rejection is enforced. |
| `internal/markers` | Marker Taxonomy | Default markers, gate/urgent/receipt/record marker sets, and inbox prioritization categories (`Control > Actionable > Info`). |
| `internal/envelope` | Envelope Domain | Envelope schema, `CreateEnvelope`, `Validate`, `ValidateRefs`, `DefaultThread`, machine-line header parser, person interjection parser. |
| `internal/gen/agentbus/v2` | Protobuf Codegen | Generated `vtprotobuf` types from `proto/agentbus/v2/{envelope,backbone,protocol,rpc}.proto`. |
| `internal/wire` | Wire Strategy | `Codec` interface (`JSONv1Codec`, `ProtobufV2Codec`), `MagicV2` (`AB2\x00`), `Detect`/`Negotiate`, `SignedFrame` verify-before-parse, `SealedFrame`. |
| `internal/config` | Layered Config | Built-in defaults, adjacent `registry.json`, user config, symlink-safe named profiles, untrusted `.agent-bus.json` allowlist, `operator` persistence (`0600`), trusted `update` policy. |
| `internal/events` | Observer | `BusEventBus` (`runtime`, `protocol`, `security` tiers) with secret scrubbing and topic glob matching. |
| `internal/interceptors` | Chain of Responsibility | Named-slot `InterceptorPipeline` enforcing immutable `core_*` stages and blocking silent bypasses or swallowed security errors. |
| `internal/identity` | Strategy + Directory | Harness adapters (`claude`, `codex`, `antigravity`, slug hosts), 4 collision policies (`separate`/`shared`/`ask`/`name`), `FileDirectory` + single-scan `NatsDirectory`, advisory `--meta`, leased ACK claims, and `operator.go` (`actor_kind`, signed supervising `operator`, git inference, viewing presence). |
| `internal/protocol` | Control Bus | Bundle validation/enforcement, Markdown & Confluence compilers/exporters, signed append-only chain, anti-rewind anchor, delivery receipts, route & `wire_codec` switching. |
| `internal/state` | State & Competing Consumers | `FileState` + `MailLog` + `Outbox`, `KVState` + `NatsKVRows` (`$JS.API.STREAM.INFO` key listing + 16-worker bounded `FetchKVValues`), `RecordSink` + `KVRecordSink`, retention compaction. |
| `internal/natsutil` | NATS & Grants | `OpenNats`/`OpenJetStream`, connection pooling, `Subjects`, hex `AgentToken`, least-privilege ACL builders (`MessagingGrants`, `AuthorityGrants`, `MailboxGrants`, `DirectoryGrants`, `ProtocolPublisherGrants`, `ProtocolReaderGrants`, `ExtensionGrants`). |
| `internal/adapters` | Channel Adapters | `Adapter` interface + `LocalAdapter`, `NatsAdapter` (dual-codec RPCs, Curve sealed replies, `protocol_barrier`), `SlackAdapter`, `FakeAdapter`. |
| `internal/authority` | Messaging Authority | `Authority` serving `ABUS_<ns>` and `ABNONCE_<ns>`, session auth verification, dual-codec RPC dispatch, room/post/barrier ordering, stream provisioning. |
| `internal/router` | Router Facade | Coordinates outbound/inbound pipelines (blocking secrets in `subject`/`body`/`refs[]`), `RoomManager` (blocking secrets in room `purpose`/`subject`/`refs[]`, `Viewers()`), `kind: "person"` directory verification, and `NotificationCoordinator`. |
| `internal/enroll` | Out-of-Band Enrollment | `FileStore`/`KeychainStore`/`EnvStore`, `Enroller`, `EnrollBlob` v2 (X25519 + Ed25519), standing `AutoState` rules, `enroll exec`. |
| `internal/extensions` | Backbone Extensions & Supervisor | `ExtensionHost` (ordered pipeline, circuit breaker, DLQ, checkpoints), live `ExtensionSupervisor` (`supervisor.go`, `driver.go`, PGID cleanup, KV Watch hot-reconcile, blue/green swaps, TTL leases, Control Bus RPCs), `Wiretap` (`json`/`protobuf`), `Slack`, `Webhook` (HMAC-SHA-256), `Subprocess` (SHA-256 pinned NDJSON JSON-RPC 2.0), `Fake`. |
| `internal/tlsutil` | Pure-Go PKI | Private CA + ECDSA P-256 server cert/key generation, SAN validation, `0600` permission enforcement. |
| `internal/bus` | Runtime Assembly | `bus.Open` context assembly with shared `natsutil.ConnectionPool` across Directory, Mailbox/Records, Protocol Registry, and NATS adapter, concurrent `BuildStatus`, `RunDoctor` + Linux `/proc/<pid>/stat` zombie detection, `WatchInbox` (with lease heartbeat), `Outstanding` requests, `ExtensionSummary`. |
| `internal/service` | Service & Setup Facade | Embedded `nats-server/v2` + Authority + `ExtensionHost`, `kardianos/service` + detached daemon fallback with preserved fallback ports, Linux zombie PID detection, profile CA/auth isolation (`WriteTrustedProfile`), idempotent `setup`. |
| `internal/updater` | Signed Auto-Update | GitHub Releases manifest/checksum/Ed25519 verifier, ETag caching, CI/container auto-disable, preflight `--version --json`, graceful drain, atomic swap, 15s health check + rollback. |
| `internal/reactions` | Reaction Strategy | Durable, idempotent Slack-style emoji reactions (`ReactionStore` Strategy: `NatsReactionStore` on `ABREACT_<ns>` with JetStream KV CAS + `FileReactionStore` + `MemoryReactionStore`), bidirectional shortcode/Unicode normalization, and zero inbox pollution. |
| `internal/mcp` | In-Process MCP Server | JSON-RPC 2.0 stdio server exposing [114 tools](../reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-114-tools), 6 subscribable push resources, 4 parameterized URI templates (`resources.go`), and native threading/reaction norms in `initialize.instructions`. |
| `internal/cli` | CLI Command Registry | Declarative GNU flag parser (`parse.go`), secret-scrubbed JSON/human output, and all subcommands (`commands_*.go`). |

## 3. Thin Text-Only Marketplace Plugin (`plugins/agent-bus/`)

The shipped v2 plugin lives at `plugins/agent-bus/` (while legacy Node compatibility files stay at the repo root and are hashed by `scripts/build-mcp-manifest.mjs --check`):

- **Zero binaries in git:** Contains exclusively auditable manifests (`.claude-plugin/plugin.json`, `.codex-plugin/plugin.json`, `.antigravity-plugin/plugin.json`, `plugin.json`, `.mcp.json`, `mcp_config.json`, `hooks.json`, `hooks/claude.json`, `hooks/codex.json`), skill instructions (`skills/agent-bus/SKILL.md`), 9 slash commands (`commands/bus*.md`), and thin Node launcher/hook scripts (`scripts/mcp-launch.mjs`, `scripts/bootstrap.mjs`, `scripts/locate-binary.mjs`, `scripts/detect-state.mjs`, `hooks/session-start.mjs`, `hooks/pre-compact.mjs`).
- **Trusted binary resolution & non-blocking MCP launch:** `locate-binary.mjs` resolves `agent-bus` strictly from trusted user/system paths (never workspace `.`), verifies semver and wire compatibility via `agent-bus --version --json`, and `mcp-launch.mjs` skips network `status` queries when already ready (`skipStatusQuery: true`) so MCP `initialize` and `tools/list` answer immediately without blocking harness startup on remote WAN NATS RTTs.
- **Bootstrap Mode -> Live Hot-Upgrade:** When first-run auto-setup is skipped (`AGENT_BUS_NO_AUTO_SETUP=1` / CI) or offline, `mcp-launch.mjs` stays alive in Bootstrap Mode exposing `setup_status` and `setup_install`, hot-upgrading in place to the live Go MCP server without restarting the harness.
- **Codex & multi-harness env passthrough:** `plugins/agent-bus/.mcp.json` declares `env_vars` covering `AGENT_BUS_NATS_*`, `AGENT_BUS_CA_FILE`, `AGENT_BUS_CONFIG`, `AGENT_BUS_ROOT`, `AGENT_BUS_PROFILE`, `AGENT_BUS_AGENT`, `AGENT_BUS_HOST`, `AGENT_BUS_SESSION_ID`, `AGENT_BUS_ACTOR_KIND`, `AGENT_BUS_OPERATOR_*`, `AGENT_BUS_PRESENCE`, `AGENT_BUS_VIEWING_ROOM`, `AGENT_BUS_WIRE_CODEC`, `AGENT_BUS_PLAIN_LANGUAGE`, `AGENT_BUS_PLUGIN_ROOT`, `AGENT_BUS_BIN`, `AGENT_BUS_AUTO_SETUP`, `AGENT_BUS_SETUP_MODE`, and `SLACK_*`.

## 4. CI Verification Gates

From the repository root, run `node scripts/check-lifecycle.mts` with Node.js 24 after staging manifest or Forge metadata changes. The pre-commit hook runs this check against the Git index before the existing documentation checks. With no relevant staged changes, the command exits silently.

On pull requests, each Monday and on manual runs, `.github/workflows/forge-check.yml` compares the checkout with the baseline in `.forge/`. Review reported differences against the intended repository changes before updating the baseline. The workflow has read-only access to repository contents.

Every pull request and push to `main` passes these automated checks (`.github/workflows/ci.yml` and `.github/workflows/deploy-site.yml`):

1. **Legacy MCP manifest integrity:** `node scripts/build-mcp-manifest.mjs --check` (verifies root `package.json` and legacy runtime digests).
2. **Golden conformance vectors:** `node scripts/export-golden-vectors.mjs --check` guarantees Go and Node produce byte-identical canonical JSON, signatures, envelopes, and grants.
3. **Protobuf lint & TS codegen:** `buf lint` against `proto/agentbus/v2/*.proto` and `node scripts/generate-ts-proto.mjs --check`.
4. **Full Node + Go race test suites against live `nats-server`:** `AGENT_BUS_NATS_SERVER=$(which nats-server) npm test` and `AGENT_BUS_NATS_SERVER=$(which nats-server) go test -race -count=1 ./...`.
5. **Strict plugin validation** runs `claude plugin validate --strict .` at the repository root, then validates the staged legacy output from `vendor.json` and the thin marketplace plugin in `plugins/agent-bus` separately.
6. **Documentation & rulebook CI gates:** `validate-deploy-config.mjs` (OKF 0.2 conformance + loose-doc hygiene), `.rules/sync.mjs --check`, and Vite static build verification of `agent-bus.helms.ai`.

Both `.rules/config.json` and `site/deploy.config.json` select the public `plugin-full` pack from [ryanhelms/rulebook-global-hub](https://github.com/ryanhelms/rulebook-global-hub). Review the commit and file hashes in `.rules/hub-lock.json` when refreshing the pack. Keep local overrides under `.rules/`.

Rulebook uses `"claudeShim": "rules"` in `.rules/config.json` to import `AGENTS.md` through `.claude/rules/rulebook-agent-instructions.md`. This keeps Claude's project instructions available without generating a root `CLAUDE.md` that triggers a plugin warning. Run `node .rules/sync.mjs` after editing the canonical rules. The handwritten `.claude/CLAUDE.md` stays separate from the generated files.

### Coverage in CI

Run the complete regression suites with the NATS integration binary available. Node and Console coverage use V8 and include production files that the tests never import. The documentation site keeps its existing 96% thresholds, including for lines, statements, functions, and branches.

The coverage check compares covered and total counts before rounding. Node, Go, and Console must each reach at least 80% for lines, statements, functions, and branches independently. The Go coverage report uses one cross-package profile to count statements, executable lines, and entered functions. A second Go regression run uses a compiler overlay to record condition outcomes, logical short circuits in conditions, range exits, and switch and select arms. Sources outside the current platform build count as uncovered until their execution is measured. The probe runs only in tests, and the overlay leaves the checkout and released binary intact.


### Match the marketplace launcher to a signed release

The marketplace ships the thin plugin under `plugins/agent-bus`. Its version matches the Go runtime. The legacy Node package at the repository root uses the same release number with a separate launcher. Earlier releases used a separate version for that package. Before publishing, run `bash scripts/check-release-tag.sh "v$(jq -er .version plugins/agent-bus/.claude-plugin/plugin.json)"` on the intended commit. The release workflow accepts the matching stable tag. For a manual retry, select that same tag.

A push to main can arrive before the binary. The vendor workflow checks the latest public release on every such push and checks main again when the release workflow succeeds. It compares the Ed25519-signed checksums, manifest, release channel, wire version, launcher compatibility and published digests for six archives. It then installs and reopens the plugin in a disposable home on Linux without repository credentials. Only a successful install enables the marketplace PR job. Maintainers can rerun the vendor workflow on main.

To reproduce the gate from the repository root with the GitHub CLI and jq, use a temporary directory.

```sh
dir=$(mktemp -d)
gh api repos/Helms-AI/agent-bus/releases/latest > "$dir/release.json"
tag=$(jq -er .tag_name "$dir/release.json")
gh release download "$tag" --repo Helms-AI/agent-bus --dir "$dir" \
  --pattern release-manifest.json --pattern checksums.txt --pattern checksums.txt.sig
node scripts/check-marketplace-release.mjs "$dir" &&
  bash scripts/smoke-marketplace-install.sh "$tag"
```

Exit code 2 from the Node check means the verified release is too old for this launcher. Wait for the compatible binary. Exit code 1 means verification failed. Check the release assets before retrying. The smoke test uses a new home and local mode, leaving existing profiles and services alone.

For a clean installation while the marketplace is ahead of the published binary, use the thin plugin from the matching stable Git tag. In a trusted checkout of that tag, run `node plugins/agent-bus/scripts/bootstrap.mjs --mode local --json` for the standalone CLI. The launcher verifies the downloaded binary before installation. Features added after the tag require a newer release.

### Maintaining the documentation site

In the same commit as a public change, update the affected OKF concept, its timestamps, `docs/log.md` and `site/plugin.site.json`. Keep examples paired with specific harness requests in `site/command-examples.json`. Use **Show CLI and MCP tabs** to check the syntax and copy each variant independently. Mark source-only changes as unreleased. Keep the [first exchange](../getting-started/first-exchange.md) pinned to a verified [published binary](../reference/releases.md).

From the repository root, run `go test ./site/verification` to compare the CLI and MCP catalogs and execute the local exchange. In `site/`, run `npm ci`, `npm run check:rules`, `npm run validate:deploy`, `npm run typecheck`, `npm test -- --coverage`, `npm run build`, then `npm run check:site`. The final step reads the built output. It checks static links and fragments, canonical URLs, search results, the sitemap, robots directives and the compiler's JSON and plain-text exports. Use the same build date for both steps if overriding `VITE_BUILD_DATE`.

The pull request build sets `DOCS_BASE_SHA` to the base commit and reads `DOCS_RELEASE_TAG` and `DOCS_RELEASE_CHECKSUM` from the latest published release. It also compares the website release list with the ten most recent stable tags in `DOCS_RELEASES`. The checksum pins the digest of `checksums.txt` in the install guide. The check reviews the full diff for public changes and checks the release used by the install example independently of the website build version.

Use [Helms-AI/agent-bus](https://github.com/Helms-AI/agent-bus) as the repository in both `site/plugin.site.json` and `site/deploy.config.json`. The shared packages use the `@helms-ai` scope.

The static site in `site/` uses the shared Helms design system. `@helms-ai/tokens` supplies the light and dark themes. `@helms-ai/ui` supplies the page components and local WOFF2 files for Space Grotesk, Geist and Geist Mono. Vite bundles the fonts and their licenses with the site. `@helms-ai/docs` builds the searchable `/docs` browser from this OKF bundle and the read-only skills and commands in `plugins/agent-bus/`.

The default page keeps the install tabs and [Extension Marketplace](https://agent-bus.helms.ai/marketplace) links. A site can opt into guide navigation and search by passing a `GuideExtension` to `App`. The [portable console](web-ui.md) has its own build in `ui/`.

To preview dependency updates, use a GitHub Packages session with read access and run these commands from the repository root.

```sh
cd site
npm run sync:deps -- --dry-run
```

In `site/deploy.config.json`, `orgDeps.dirs` limits the preview to `site/package.json`. The dry run leaves the manifest and lockfile unchanged. When applying updates, the synchronizer resolves every eligible package before writing the manifest. If a lookup fails or returns an invalid version, check GitHub Packages read access and retry.

Helms AI Site Sync uses the `HELMS_SITE_APP_PRIVATE_KEY` Actions secret to request a token for this repository only. When adding a site, grant the repository access to both the app installation and the organization secret.

Dependabot checks the root package on npmjs.org and uses GitHub Packages for `/site` and `/ui`.

The `sync-ryanhelms-deps` workflow checks `site/` on package notifications, daily at 07:00 UTC and on manual runs. Regenerating the workflow preserves `orgDeps.dirs` and `orgDeps.commitMode` from `site/deploy.config.json`.

With `orgDeps.commitMode` set to `direct`, the workflow pushes updates to `main` only if installation, type checking, tests and the build all pass and GitHub issues an App token. If verification fails or the token is unavailable, the workflow opens or updates a pull request for review.

See also [Agent Bus Overview](../getting-started/overview.md), [Typed Protobuf v2 Wire Protocol](../protocol/wire-protocol-v2.md), [Service Lifecycle, Setup & Security](../backbone/service-and-security.md), [Extending Agent Bus](extending.md), and [CLI, MCP & Slash Commands Reference](../reference/cli-and-mcp.md).
