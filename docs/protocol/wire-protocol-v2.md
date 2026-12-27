---
type: Specification
title: Typed Protobuf v2 Wire Protocol
description: Protobuf v2 (AB2) binary wire framing, vtprotobuf schemas, dual-codec Accept/Content-Type negotiation, verify-before-parse SignedFrame, binary SealedFrame, and signed fleet cutover.
status: stable
tags: [wire, protobuf, vtprotobuf, security, codec, nats, v2.2]
generated:
  by: antigravity/2.3.0
  at: "2026-12-27T03:10:00Z"
stale_after: "2027-03-27T03:10:00Z"
---

# Typed Protobuf v2 Wire Protocol

Introduced in `v2.2.0` and shipped across all `v2.2.x`–`v2.3.0` runtimes, the **Protobuf v2 wire codec** (`protobuf-v2`) provides strongly typed, zero-reflection binary serialization alongside full wire compatibility with JSON v1 (`json-v1`, wire version `1.4.0`). `agent-bus --version --json` advertises both supported wire versions: `wire_versions: ["1.4.0", "2.0.0"]`.

## 1. Protobuf Schemas & Code Generation

The table tracks `main`. The archived history RPC and room replay fields described below are absent from v2.18.0.

Canonical Protobuf v3 definitions live under `proto/agentbus/v2/` and are linted with `buf lint` in CI:

| Schema File | Key Messages |
| --- | --- |
| `proto/agentbus/v2/envelope.proto` | `Envelope`, `Needs`, `RoomState`, `WireCodecKind`, `FieldValue`, `ProtocolRef`, `SessionAuth`, `SignedFrame`, `SealedFrame` |
| `proto/agentbus/v2/backbone.proto` | `BackboneEvent` (`PostEvent`, `CreateRoomEvent`, `UpdateRoomEvent`, `MembersEvent`, `ArchiveRoomEvent`, `ProtocolBarrierEvent`, `BindingEvent`, `RuntimeEvent`), `Room`, `RoomMember`, `RoomUpdateChanges` |
| `proto/agentbus/v2/protocol.proto` | Signed protocol bundle and activation structures |
| `proto/agentbus/v2/rpc.proto` | `AuthorityRPCRequest` (`SendRequest`, `HistoryRequest`, `ArchivedRoomHistoryRequest`, `CreateRoomRequest`, `UpdateRoomRequest`, `InviteRequest`, `JoinRoomRequest`, `LeaveRoomRequest`, `ArchiveRoomRequest`, `MembersRequest`, `LookupRequest`, `ListRoomsRequest`, `ProtocolBarrierRequest`, `HealthRequest`, `TailRequest`) and `AuthorityRPCResponse` |

Go code under `internal/gen/agentbus/v2/` uses **`vtprotobuf`** (`SizeVT`, `MarshalToSizedBufferVT`, `UnmarshalVT`) for zero-reflection marshaling/unmarshaling, and TypeScript types are kept synchronized via `node scripts/generate-ts-proto.mjs --check`.

## 2. Binary Prefix & Dual-Codec Negotiation

Every `protobuf-v2` binary payload is prefixed with a 4-byte magic header (`internal/wire/codec.go`):

```text
MagicV2 = 0x41 0x42 0x32 0x00   ("AB2\x00")
```

| Codec | Config Name | `Content-Type` Header | Wire Prefix | Wire Version |
| --- | --- | --- | --- | --- |
| **JSON v1** | `json-v1` | `application/json` | `{` (UTF-8 JSON object) | `1` (`1.4.0`) |
| **Protobuf v2** | `protobuf-v2` | `application/x-agent-bus-v2+protobuf` | `AB2\x00` | `2` (`2.0.0`) |

### Detection & Content Negotiation (`wire.Detect` & `wire.Negotiate`)

- **Inbound detection (`wire.Detect`):** Inspects the payload prefix first (`IsProtobufV2`), then `Content-Type` (`application/x-agent-bus-v2+protobuf`); anything else decodes as `json-v1`. This lets a dual-codec Messaging Authority and mixed `v1.4.0`/`v2.x` peers interoperate seamlessly on the same JetStream namespace during rolling upgrades.
- **Response negotiation (`wire.Negotiate`):** Evaluates HTTP-style `Accept` quality values (`q=0..1`) against the configured `preferred` policy (`auto`, `protobuf-v2`, or `json-v1`). When `Accept` permits both formats at equal weight, `auto` prefers `protobuf-v2` unless explicitly pinned to `json-v1`.
- **Empty recipients preservation (`v2.2.1+`):** `SendRequest` carries an explicit `has_recipients` boolean so an empty recipients slice (`delivered: []` on an empty room broadcast) round-trips faithfully between `protobuf-v2` and `json-v1`.
- **Bounded room history & pre-join replay (source additions after v2.18.0):**
  - `HistoryRequest` adds optional `uint64 before_seq = 8` and `uint64 after_seq = 9` (paired with `box: "room"` for room-scoped cursor pagination), and `HistoryResponse` adds `uint64 archived_before_seq = 4`.
  - `RoomActionRequest` (`join_room`) adds optional `uint32 replay_last = 4`, and `RoomActionResponse` adds `repeated HistoryRow replayed = 3`.
  - `Room` (`replay_on_join = 12`), `CreateRoomRequest` (`replay_on_join = 7`), `UpdateRoomRequest` (`replay_on_join = 8`), and `RoomUpdateChanges` (`replay_on_join = 6`) carry the per-room pre-join replay ceiling (`0` default on private rooms, `25` default on public rooms, hard cap `100`).
  - `AuthorityRPCRequest` adds `ArchivedRoomHistoryRequest archived_history = 24` (`room`, `log`, `before_seq`, `after_seq`, `limit`) returning `HistoryResponse` for authority-gated read-only archived room fetches without client-side storage credentials.
  - All fields are optional with zero-value defaults, preserving full wire compatibility with `v1.4.0` JSON peers.

## 3. Verify-Before-Parse `SignedFrame` & Binary `SealedFrame`

Protobuf v2 hardens wire security via two outer transport frames (`internal/wire/signed_frame.go`):

### `SignedFrame` (Verify-Before-Parse)

`SignedFrame` wraps raw serialized Protobuf payload bytes together with `wire_version` (`2`), `domain`, `key_id`, `payload`, and a 64-byte Ed25519 `signature` computed strictly over:

```text
domain || 0x00 || payload
```

Three explicit separation domains prevent cross-context signature replay:

- `agent-bus-envelope-v2`
- `agent-bus-protocol-v2`
- `agent-bus-rpc-v2`

`UnmarshalAndVerifyFrame` strips `MagicV2`, decodes only the minimal outer `SignedFrame`, validates `wire_version == 2`, checks exact domain match, and verifies the 64-byte Ed25519 signature over raw payload bytes **before** unmarshaling any inner message structure (fail-closed with `bad_signature_domain`, `bad_key`, or `identity`).

### `SealedFrame` (Zero-Base64 Curve Encryption)

For session-authenticated NATS RPC replies, `SealFrame` encrypts raw plaintext bytes to the caller's ephemeral NKeys Curve public key (`X...`) using `xkv1` (XSalsa20-Poly1305) and stores raw binary `ciphertext` in `SealedFrame` with zero base64 expansion overhead. `OpenFrame` authenticates and decrypts the ciphertext strictly with the caller's ephemeral private keypair.

## 4. Configuring `wire_codec` & Signed Fleet Cutover

Local codec selection is a **trusted-only** setting (never overridable from untrusted project `.agent-bus.json`):

- User config / profile: `"wire_codec": "auto" | "protobuf-v2" | "json-v1"` (default `"auto"`)
- Environment override: `AGENT_BUS_WIRE_CODEC=auto|protobuf-v2|json-v1`
- Setup helper: `agent-bus setup --wire-codec protobuf-v2 ...` or MCP `setup_configure { wire_codec: "protobuf-v2" }`
- Inspection: `agent-bus config explain --json`, `setup_status`, or `agent-bus --version --json`

### Fleet-Wide Cutover via Signed Protocol Revision

Once all peers and authorities support `v2.2+`, a protocol publisher can atomically enforce a fleet-wide codec policy via a signed protocol revision carrying the `wire-protobuf-v2` capability (fencing incompatible legacy peers via `protocol_barrier`):

```sh
# Enforce protobuf-v2 across every agent following the signed protocol
agent-bus protocol switch --wire protobuf-v2

# Or return every machine to its local wire_codec setting
agent-bus protocol switch --clear-wire
```

Equivalent MCP calls: `protocol_switch { wire_codec: "protobuf-v2" }` and `protocol_switch { clear_wire: true }`.

## 5. Dual-Format `WiretapExtension` Sinks

`WiretapExtension` (`internal/extensions/wiretap.go`) projects secret-scrubbed canonical `BackboneEvent` records in either format via trusted extension config:

- `"format": "json"` (default): newline-delimited JSON (NDJSON)
- `"format": "protobuf"`: length-prefixed binary `AB2\x00` Protobuf v2 frames (capped at 16 MiB per frame)

See also [Session Names, Operators & Shared Protocol](session-and-protocol.md), [NATS JetStream Backbone](../backbone/nats-jetstream.md), [Go v2 Runtime Architecture](../architecture/go-runtime-rfc.md), and [Extending Agent Bus](../architecture/extending.md).
