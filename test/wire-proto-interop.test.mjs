import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, it } from 'node:test';
import { fileURLToPath } from 'node:url';

import {
  CONTENT_TYPE_JSON_V1,
  CONTENT_TYPE_PROTOBUF_V2,
  MAGIC_V2,
  NEEDS,
  ProtoReader,
  ProtoWriter,
  ROOM_STATE,
  WIRE_CODEC_KIND,
  WIRE_TYPE,
  WIRE_VERSION_V2,
  decodeBackboneEvent,
  decodeEnvelope,
  decodeFieldValue,
  decodeSealedFrame,
  decodeSignedFrame,
  encodeBackboneEvent,
  encodeEnvelope,
  encodeFieldValue,
  encodeSealedFrame,
  encodeSignedFrame,
  frameV2,
  isProtobufV2,
  needsFromString,
  needsToString,
  roomStateFromString,
  roomStateToString,
  signFrame,
  unframeV2,
  verifyFrame,
  wireCodecKindFromString,
  wireCodecKindToString,
} from '../lib/wire-proto.mjs';

const ROOT = fileURLToPath(new URL('../', import.meta.url));
const TEST_DIGEST = 'a'.repeat(64);
const TEST_REVISION = 'b'.repeat(64);
const TEST_PREVIOUS = 'c'.repeat(64);
const TEST_SESSION_ID = 'd'.repeat(64);

function makeEd25519Material() {
  const { publicKey, privateKey } = crypto.generateKeyPairSync('ed25519');
  const publicKeyPem = publicKey.export({ type: 'spki', format: 'pem' });
  const privateKeyPem = privateKey.export({ type: 'pkcs8', format: 'pem' });
  const jwk = privateKey.export({ format: 'jwk' });
  const seed = Buffer.from(jwk.d, 'base64url');
  const pubRaw = Buffer.from(jwk.x, 'base64url');
  return { publicKey, privateKey, publicKeyPem, privateKeyPem, seed, pubRaw };
}

function makeRichEnvelope(sigBytes) {
  return {
    id: 'env-interop-001',
    room: 'ops-bridge',
    thread: 'PROJ-42',
    from: 'agent-alpha',
    to: 'ops-bridge',
    marker: 'REQUEST',
    subject: 'PROJ-42 verify binary protobuf v2 interop',
    body: 'Line 1: UTF-8 check \u2713 \u03bb\nLine 2: end.',
    refs: ['https://example.test/pr/42', 'urn:agent-bus:claim:99'],
    reply_to: 'env-interop-000',
    needs: NEEDS.ANSWER,
    ts: '2026-12-10T18:00:00.123456789Z',
    ts_unix_ns: 1796925600123456789n,
    ttl: 300.5,
    via: ['nats', 'slack'],
    v: '1234567890ab',
    protocol: {
      id: 'acme.core',
      sequence: 7,
      revision: TEST_REVISION,
      digest: TEST_DIGEST,
    },
    protocol_fields: {
      dry_run: false,
      empty_str: '',
      env: 'staging',
      negative_delta: -987654321,
      priority: 3,
      urgent: true,
      zero_count: 0,
    },
    session_auth: {
      id: TEST_SESSION_ID,
      signature: sigBytes,
      signature_b64: sigBytes.toString('base64'),
    },
  };
}

function makeAllBackboneEvents(env) {
  return [
    {
      v: 2,
      seq: 101,
      cursor: '101',
      ts: '2026-12-10T18:01:00Z',
      ts_unix_ns: 1796925660000000000n,
      source: 'authority',
      body: {
        kind: 'post',
        post: {
          envelope: env,
          targets: ['agent-beta', 'agent-gamma'],
        },
      },
    },
    {
      v: 2,
      seq: 102,
      cursor: '102',
      ts: '2026-12-10T18:02:00Z',
      ts_unix_ns: 1796925720000000000n,
      source: 'authority',
      body: {
        kind: 'create_room',
        create_room: {
          room: {
            name: 'ops-bridge',
            owner: 'agent-alpha',
            purpose: 'Release coordination',
            subject: 'v2 rollout',
            private: true,
            state: ROOM_STATE.OPEN,
            refs: ['https://example.test/doc/1'],
            created_at: '2026-12-10T18:02:00Z',
            archived_at: '',
            created_unix_ns: 1796925720000000000n,
            archived_unix_ns: 0n,
          },
        },
      },
    },
    {
      v: 2,
      seq: 103,
      cursor: '103',
      ts: '2026-12-10T18:03:00Z',
      ts_unix_ns: 1796925780000000000n,
      source: 'authority',
      body: {
        kind: 'update_room',
        update_room: {
          name: 'ops-bridge',
          changes: {
            purpose: 'Updated rollout coordination',
            clear_subject: true,
            subject: 'phase-2',
            replace_refs: true,
            refs: ['https://example.test/doc/2', 'https://example.test/doc/3'],
          },
        },
      },
    },
    {
      v: 2,
      seq: 104,
      cursor: '104',
      ts: '2026-12-10T18:04:00Z',
      ts_unix_ns: 1796925840000000000n,
      source: 'authority',
      body: {
        kind: 'members',
        members: {
          name: 'ops-bridge',
          changes: [
            { address: 'agent-beta', status: 'invited' },
            { address: 'agent-gamma', status: 'joined' },
          ],
        },
      },
    },
    {
      v: 2,
      seq: 105,
      cursor: '105',
      ts: '2026-12-10T18:05:00Z',
      ts_unix_ns: 1796925900000000000n,
      source: 'authority',
      body: {
        kind: 'archive_room',
        archive_room: {
          name: 'ops-bridge',
          at: '2026-12-10T18:05:00Z',
        },
      },
    },
    {
      v: 2,
      seq: 106,
      cursor: '106',
      ts: '2026-12-10T18:06:00Z',
      ts_unix_ns: 1796925960000000000n,
      source: 'authority',
      body: {
        kind: 'protocol_barrier',
        protocol_barrier: {
          previous: TEST_PREVIOUS,
          ref: {
            id: 'acme.core',
            sequence: 8,
            revision: TEST_REVISION,
            digest: TEST_DIGEST,
          },
        },
      },
    },
    {
      v: 2,
      seq: 107,
      cursor: '107',
      ts: '2026-12-10T18:07:00Z',
      ts_unix_ns: 1796926020000000000n,
      source: 'authority',
      body: {
        kind: 'binding',
        binding: {
          endpoint: 'agent-alpha',
          principal: 'principal-alpha',
        },
      },
    },
    {
      v: 2,
      seq: 108,
      cursor: '108',
      ts: '2026-12-10T18:08:00Z',
      ts_unix_ns: 1796926080000000000n,
      source: 'runtime',
      body: {
        kind: 'runtime',
        runtime: {
          id: 'evt-rt-001',
          event_type: 'extension.checkpoint',
          tier: 'runtime',
          actor: 'wiretap-1',
          data_json: '{"seq":108,"ok":true}',
        },
      },
    },
  ];
}

describe('TypeScript protobuf declaration generator', () => {
  it('exits 0 under --check and contains all v2 enums, messages, and discriminated oneofs', () => {
    const res = execFileSync(
      process.execPath,
      [path.join(ROOT, 'scripts', 'generate-ts-proto.mjs'), '--check'],
      { cwd: ROOT, encoding: 'utf8' },
    );
    assert.equal(res, '');

    const dts = fs.readFileSync(path.join(ROOT, 'types', 'agentbus-v2.d.ts'), 'utf8');
    const requiredDecls = [
      'export enum Needs',
      'export enum RoomState',
      'export enum WireCodecKind',
      'export type FieldValueValue =',
      'export interface FieldValue',
      'export interface Envelope',
      'export interface SignedFrame',
      'export interface SealedFrame',
      'export type BackboneEventBody =',
      'export interface BackboneEvent',
      'export type AuthorityRPCRequestPayload =',
      'export interface AuthorityRPCRequest',
      'export type AuthorityRPCResponseResult =',
      'export interface AuthorityRPCResponse',
      'export interface ProtocolBundle',
      'export interface SessionRecord',
      'export interface RecordItem',
    ];
    for (const decl of requiredDecls) {
      assert.ok(dts.includes(decl), `types/agentbus-v2.d.ts missing: ${decl}`);
    }

    // Also verify --check exits non-zero when target declaration file is stale
    const staleDir = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-ts-check-'));
    try {
      const staleFile = path.join(staleDir, 'agentbus-v2.d.ts');
      fs.writeFileSync(staleFile, '// stale\n', 'utf8');
      assert.throws(() => {
        execFileSync(
          process.execPath,
          [path.join(ROOT, 'scripts', 'generate-ts-proto.mjs'), '--check', '--out', staleFile],
          { cwd: ROOT, stdio: 'pipe' },
        );
      });
    } finally {
      fs.rmSync(staleDir, { recursive: true, force: true });
    }
  });
});

describe('wire-proto constants, framing, and low-level primitives', () => {
  it('exports canonical v2 constants and enum mappings', () => {
    assert.deepEqual(MAGIC_V2, Buffer.from([0x41, 0x42, 0x32, 0x00]));
    assert.equal(CONTENT_TYPE_JSON_V1, 'application/json');
    assert.equal(CONTENT_TYPE_PROTOBUF_V2, 'application/x-agent-bus-v2+protobuf');
    assert.equal(WIRE_VERSION_V2, 2);

    assert.equal(NEEDS.NEEDS_UNSPECIFIED, 0);
    assert.equal(NEEDS.NEEDS_NONE, 1);
    assert.equal(NEEDS.NEEDS_ACK, 2);
    assert.equal(NEEDS.NEEDS_ANSWER, 3);
    assert.equal(needsToString(NEEDS.ACK), 'ack');
    assert.equal(needsFromString('answer'), NEEDS.ANSWER);

    assert.equal(ROOM_STATE.ROOM_STATE_OPEN, 1);
    assert.equal(ROOM_STATE.ROOM_STATE_ARCHIVED, 2);
    assert.equal(roomStateToString(ROOM_STATE.OPEN), 'open');
    assert.equal(roomStateFromString('archived'), ROOM_STATE.ARCHIVED);

    assert.equal(WIRE_CODEC_KIND.WIRE_CODEC_KIND_JSON_V1, 1);
    assert.equal(WIRE_CODEC_KIND.WIRE_CODEC_KIND_PROTOBUF_V2, 2);
    assert.equal(wireCodecKindToString(WIRE_CODEC_KIND.PROTOBUF_V2), 'protobuf-v2');
    assert.equal(wireCodecKindFromString('protobuf-v2'), WIRE_CODEC_KIND.PROTOBUF_V2);
  });

  it('frames, detects, and unframes AB2\\x00 payloads cleanly', () => {
    const raw = Buffer.from([0x0a, 0x02, 0x68, 0x69]);
    assert.equal(isProtobufV2(raw), false);
    assert.equal(isProtobufV2(Buffer.from('{"id":"1"}')), false);
    assert.equal(isProtobufV2(Buffer.from([0x41, 0x42])), false);

    const framed = frameV2(raw);
    assert.equal(isProtobufV2(framed), true);
    assert.deepEqual(framed.subarray(0, 4), MAGIC_V2);
    assert.deepEqual(unframeV2(framed), raw);

    assert.throws(() => unframeV2(raw), /magic prefix/);
  });

  it('handles negative varints, 64-bit bounds, packed repeated fields, and unknown field skipping', () => {
    const w = new ProtoWriter();
    w.writeInt32(1, -1);
    w.writeInt64(2, -(1n << 63n));
    w.writeInt64(3, (1n << 63n) - 1n);
    w.writeUint64(4, (1n << 64n) - 1n);
    w.writeDouble(5, -123.456789);
    w.writeFixed32(6, 0xdeadbeef);
    w.writeFixed64(7, 0x0123456789abcdefn);
    w.writePackedVarints(8, [1, 150, -5], (v) => BigInt.asUintN(64, BigInt(v)));
    w.writePackedDoubles(9, [0.5, -2.25, 42.125]);
    w.writeString(99, 'unknown-forward-compat');

    const bytes = w.finish();
    const r = new ProtoReader(bytes);
    const parsed = {};
    while (!r.eof()) {
      const { fieldNumber, wireType } = r.readTag();
      if (fieldNumber === 1) parsed.i32 = r.readInt32();
      else if (fieldNumber === 2) parsed.minI64 = r.readInt64();
      else if (fieldNumber === 3) parsed.maxI64 = r.readInt64();
      else if (fieldNumber === 4) parsed.maxU64 = r.readUint64();
      else if (fieldNumber === 5) parsed.dbl = r.readDouble();
      else if (fieldNumber === 6) parsed.f32 = r.readFixed32();
      else if (fieldNumber === 7) parsed.f64 = r.readFixed64();
      else if (fieldNumber === 8) parsed.packedInts = r.readPacked((sub) => sub.readInt32());
      else if (fieldNumber === 9) parsed.packedDoubles = r.readPacked((sub) => sub.readDouble());
      else r.skipField(wireType);
    }

    assert.equal(parsed.i32, -1);
    assert.equal(parsed.minI64, -(1n << 63n));
    assert.equal(parsed.maxI64, (1n << 63n) - 1n);
    assert.equal(parsed.maxU64, (1n << 64n) - 1n);
    assert.equal(parsed.dbl, -123.456789);
    assert.equal(parsed.f32, 0xdeadbeef);
    assert.equal(parsed.f64, 0x0123456789abcdefn);
    assert.deepEqual(parsed.packedInts, [1, 150, -5]);
    assert.deepEqual(parsed.packedDoubles, [0.5, -2.25, 42.125]);

    // Malformed varint (>10 bytes) and truncated length-delimited field reject cleanly
    const overlongVarint = Buffer.from([0x08, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02]);
    assert.throws(() => {
      const bad = new ProtoReader(overlongVarint);
      bad.readTag();
      bad.readVarintBigInt();
    }, /overflow/);

    const truncatedLen = Buffer.from([0x0a, 0x10, 0x61, 0x62]);
    assert.throws(() => decodeEnvelope(truncatedLen), /truncated/i);

    const wrongWireType = Buffer.from([(1 << 3) | WIRE_TYPE.VARINT, 0x01]);
    assert.throws(() => decodeEnvelope(wrongWireType), /wire type mismatch/i);
  });
});

describe('Envelope, BackboneEvent, SignedFrame, and SealedFrame round-trips', () => {
  it('round-trips a full Envelope with optional fields, protocol_fields, and session_auth', () => {
    const sigBytes = crypto.randomBytes(64);
    const env = makeRichEnvelope(sigBytes);
    const raw = encodeEnvelope(env);
    const decoded = decodeEnvelope(raw);
    assert.deepEqual(decoded, env);

    // Also accepts AB2\x00 framed bytes seamlessly
    const framed = frameV2(raw);
    assert.deepEqual(decodeEnvelope(framed), env);

    // Optional rawFieldValues mode returns typed FieldValue oneof objects
    const rawMode = decodeEnvelope(raw, { rawFieldValues: true });
    assert.deepEqual(rawMode.protocol_fields.env, {
      value: { kind: 'string_value', string_value: 'staging' },
    });
    assert.deepEqual(rawMode.protocol_fields.priority, {
      value: { kind: 'int_value', int_value: 3 },
    });
    assert.deepEqual(rawMode.protocol_fields.dry_run, {
      value: { kind: 'bool_value', bool_value: false },
    });
  });

  it('preserves explicit presence vs absence on Envelope optional fields and string needs', () => {
    const minimal = {
      id: 'env-min',
      room: null,
      thread: 'general',
      from: 'alice',
      to: 'bob',
      marker: 'NOTE',
      subject: 'hello',
      body: 'world',
      refs: [],
      reply_to: null,
      needs: 'ack',
      ts: '2026-12-10T18:00:00Z',
      ttl: null,
      via: [],
    };
    const decoded = decodeEnvelope(encodeEnvelope(minimal));
    assert.equal(decoded.id, 'env-min');
    assert.equal(decoded.room, undefined);
    assert.equal(decoded.reply_to, undefined);
    assert.equal(decoded.ttl, undefined);
    assert.equal(decoded.v, undefined);
    assert.equal(decoded.protocol, undefined);
    assert.equal(decoded.session_auth, undefined);
    assert.equal(decoded.needs, NEEDS.ACK);
    assert.deepEqual(decoded.protocol_fields, {});

    // Explicit zero ttl and empty optional room survive round-trip
    const explicitZeros = decodeEnvelope(encodeEnvelope({ ...minimal, room: '', ttl: 0 }));
    assert.equal(explicitZeros.room, '');
    assert.equal(explicitZeros.ttl, 0);

    // FieldValue handles 64-bit integers beyond MAX_SAFE_INTEGER as bigint
    const huge = 900719925474099300n;
    const fvDecoded = decodeFieldValue(encodeFieldValue(huge));
    assert.deepEqual(fvDecoded, { value: { kind: 'int_value', int_value: huge } });
  });

  it('round-trips all 8 BackboneEvent oneof body kinds', () => {
    const env = makeRichEnvelope(crypto.randomBytes(64));
    const events = makeAllBackboneEvents(env);
    assert.equal(events.length, 8);

    const seenKinds = new Set();
    for (const ev of events) {
      seenKinds.add(ev.body.kind);
      const raw = encodeBackboneEvent(ev);
      const decoded = decodeBackboneEvent(raw);
      assert.deepEqual(decoded, ev, `Mismatch for BackboneEvent kind=${ev.body.kind}`);
      assert.deepEqual(decodeBackboneEvent(frameV2(raw)), ev);
    }

    assert.deepEqual(
      [...seenKinds].sort(),
      [
        'archive_room',
        'binding',
        'create_room',
        'members',
        'post',
        'protocol_barrier',
        'runtime',
        'update_room',
      ],
    );
  });

  it('signs and verifies SignedFrame (valid, tampered payload, wrong domain, wrong key)', () => {
    const keys = makeEd25519Material();
    const otherKeys = makeEd25519Material();
    const domain = 'agent-bus-envelope-v2';
    const payload = encodeEnvelope(makeRichEnvelope(crypto.randomBytes(64)));

    const signed = signFrame({
      domain,
      keyId: 'key-alpha',
      payload,
      privateKeyPem: keys.privateKeyPem,
    });
    assert.equal(signed.wire_version, WIRE_VERSION_V2);
    assert.equal(signed.signature.length, 64);

    const wireBytes = encodeSignedFrame(signed);
    const decoded = decodeSignedFrame(wireBytes);
    assert.deepEqual(decoded, signed);

    // Verify from wire bytes, framed bytes, and frame object
    const verifiedFromWire = verifyFrame(wireBytes, {
      expectedDomain: domain,
      publicKeyPem: keys.publicKeyPem,
    });
    assert.deepEqual(verifiedFromWire.payload, payload);

    const verifiedFromFramed = verifyFrame(frameV2(wireBytes), {
      expectedDomain: domain,
      publicKeyPem: keys.publicKeyPem,
    });
    assert.deepEqual(verifiedFromFramed.payload, payload);

    const verifiedFromObj = verifyFrame(signed, {
      expectedDomain: domain,
      publicKeyPem: keys.publicKeyPem,
    });
    assert.deepEqual(verifiedFromObj.payload, payload);

    // Tampered payload MUST be rejected before parsing
    const tamperedPayload = Buffer.from(payload);
    tamperedPayload[tamperedPayload.length - 1] ^= 0x01;
    const tamperedBytes = encodeSignedFrame({ ...signed, payload: tamperedPayload });
    assert.throws(
      () => verifyFrame(tamperedBytes, { expectedDomain: domain, publicKeyPem: keys.publicKeyPem }),
      /signature verification failed/i,
    );

    // Unparseable garbage payload with invalid signature MUST fail verification (verify-before-parse)
    const garbageFrame = encodeSignedFrame({
      ...signed,
      payload: Buffer.from([0xff, 0xff, 0xff, 0xff, 0x00]),
    });
    assert.throws(
      () => verifyFrame(garbageFrame, { expectedDomain: domain, publicKeyPem: keys.publicKeyPem }),
      /signature verification failed/i,
    );

    // Wrong expected domain MUST be rejected
    assert.throws(
      () => verifyFrame(wireBytes, { expectedDomain: 'agent-bus-other-v2', publicKeyPem: keys.publicKeyPem }),
      /domain mismatch/i,
    );

    // Wrong public key MUST be rejected
    assert.throws(
      () => verifyFrame(wireBytes, { expectedDomain: domain, publicKeyPem: otherKeys.publicKeyPem }),
      /signature verification failed/i,
    );
  });

  it('round-trips SealedFrame with binary ciphertext', () => {
    const sealed = {
      wire_version: WIRE_VERSION_V2,
      sender_curve_pub: 'XABC123CURVEPUBKEYEXAMPLE',
      ciphertext: crypto.randomBytes(96),
    };
    const raw = encodeSealedFrame(sealed);
    assert.deepEqual(decodeSealedFrame(raw), sealed);
    assert.deepEqual(decodeSealedFrame(frameV2(raw)), sealed);
  });
});

const GO_INTEROP_HARNESS = `package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"

	v2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

type Input struct {
	SeedB64           string   \`json:"ed_seed_b64"\`
	PubB64            string   \`json:"ed_pub_b64"\`
	Domain            string   \`json:"domain"\`
	KeyID             string   \`json:"key_id"\`
	NodeEnvelopeB64   string   \`json:"node_envelope_b64"\`
	NodeEventsB64     []string \`json:"node_events_b64"\`
	NodeSignedB64     string   \`json:"node_signed_b64"\`
	NodeSealedB64     string   \`json:"node_sealed_b64"\`
}

type Output struct {
	GoEnvelopeB64 string   \`json:"go_envelope_b64"\`
	GoEventsB64   []string \`json:"go_events_b64"\`
	GoSignedB64   string   \`json:"go_signed_b64"\`
	GoSealedB64   string   \`json:"go_sealed_b64"\`
	VerifiedNode  struct {
		EnvelopeID     string   \`json:"envelope_id"\`
		Room           string   \`json:"room"\`
		ReplyTo        string   \`json:"reply_to"\`
		Needs          int32    \`json:"needs"\`
		TsUnixNs       int64    \`json:"ts_unix_ns,string"\`
		TTL            float64  \`json:"ttl"\`
		Refs           []string \`json:"refs"\`
		Via            []string \`json:"via"\`
		FieldEnv       string   \`json:"field_env"\`
		FieldPriority  int64    \`json:"field_priority"\`
		FieldNeg       int64    \`json:"field_neg"\`
		FieldUrgent    bool     \`json:"field_urgent"\`
		FieldDryRun    bool     \`json:"field_dry_run"\`
		EventKinds     []string \`json:"event_kinds"\`
		SignedVerified bool     \`json:"signed_verified"\`
		SignedKeyID    string   \`json:"signed_key_id"\`
		SealedPub      string   \`json:"sealed_pub"\`
		SealedLen      int      \`json:"sealed_len"\`
	} \`json:"verified_node"\`
}

func strPtr(s string) *string { return &s }
func f64Ptr(v float64) *float64 { return &v }

func mustB64(s string) []byte {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func signInput(domain string, payload []byte) []byte {
	out := make([]byte, 0, len(domain)+1+len(payload))
	out = append(out, []byte(domain)...)
	out = append(out, 0x00)
	out = append(out, payload...)
	return out
}

func eventKind(ev *v2.BackboneEvent) string {
	switch ev.Body.(type) {
	case *v2.BackboneEvent_Post:
		return "post"
	case *v2.BackboneEvent_CreateRoom:
		return "create_room"
	case *v2.BackboneEvent_UpdateRoom:
		return "update_room"
	case *v2.BackboneEvent_Members:
		return "members"
	case *v2.BackboneEvent_ArchiveRoom:
		return "archive_room"
	case *v2.BackboneEvent_ProtocolBarrier:
		return "protocol_barrier"
	case *v2.BackboneEvent_Binding:
		return "binding"
	case *v2.BackboneEvent_Runtime:
		return "runtime"
	default:
		return "unset"
	}
}

func main() {
	rawIn, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	var in Input
	if err := json.Unmarshal(rawIn, &in); err != nil {
		panic(err)
	}

	priv := ed25519.NewKeyFromSeed(mustB64(in.SeedB64))
	pub := ed25519.PublicKey(mustB64(in.PubB64))

	// 1. Decode and verify Node-encoded messages with Go vtprotobuf (UnmarshalVT)
	nodeEnv := &v2.Envelope{}
	if err := nodeEnv.UnmarshalVT(mustB64(in.NodeEnvelopeB64)); err != nil {
		panic(fmt.Errorf("UnmarshalVT node envelope: %w", err))
	}

	var out Output
	out.VerifiedNode.EnvelopeID = nodeEnv.GetId()
	out.VerifiedNode.Room = nodeEnv.GetRoom()
	out.VerifiedNode.ReplyTo = nodeEnv.GetReplyTo()
	out.VerifiedNode.Needs = int32(nodeEnv.GetNeeds())
	out.VerifiedNode.TsUnixNs = nodeEnv.GetTsUnixNs()
	out.VerifiedNode.TTL = nodeEnv.GetTtl()
	out.VerifiedNode.Refs = nodeEnv.GetRefs()
	out.VerifiedNode.Via = nodeEnv.GetVia()
	out.VerifiedNode.FieldEnv = nodeEnv.GetProtocolFields()["env"].GetStringValue()
	out.VerifiedNode.FieldPriority = nodeEnv.GetProtocolFields()["priority"].GetIntValue()
	out.VerifiedNode.FieldNeg = nodeEnv.GetProtocolFields()["negative_delta"].GetIntValue()
	out.VerifiedNode.FieldUrgent = nodeEnv.GetProtocolFields()["urgent"].GetBoolValue()
	out.VerifiedNode.FieldDryRun = nodeEnv.GetProtocolFields()["dry_run"].GetBoolValue()

	for idx, evB64 := range in.NodeEventsB64 {
		ev := &v2.BackboneEvent{}
		if err := ev.UnmarshalVT(mustB64(evB64)); err != nil {
			panic(fmt.Errorf("UnmarshalVT node event %d: %w", idx, err))
		}
		out.VerifiedNode.EventKinds = append(out.VerifiedNode.EventKinds, eventKind(ev))
	}

	nodeSigned := &v2.SignedFrame{}
	if err := nodeSigned.UnmarshalVT(mustB64(in.NodeSignedB64)); err != nil {
		panic(fmt.Errorf("UnmarshalVT node signed frame: %w", err))
	}
	if nodeSigned.GetDomain() != in.Domain {
		panic(fmt.Errorf("domain mismatch: %q != %q", nodeSigned.GetDomain(), in.Domain))
	}
	if !ed25519.Verify(pub, signInput(nodeSigned.GetDomain(), nodeSigned.GetPayload()), nodeSigned.GetSignature()) {
		panic("ed25519 verify failed for Node SignedFrame")
	}
	innerEnv := &v2.Envelope{}
	if err := innerEnv.UnmarshalVT(nodeSigned.GetPayload()); err != nil {
		panic(fmt.Errorf("UnmarshalVT verified inner envelope: %w", err))
	}
	if innerEnv.GetId() != nodeEnv.GetId() {
		panic("inner envelope id mismatch")
	}
	out.VerifiedNode.SignedVerified = true
	out.VerifiedNode.SignedKeyID = nodeSigned.GetKeyId()

	nodeSealed := &v2.SealedFrame{}
	if err := nodeSealed.UnmarshalVT(mustB64(in.NodeSealedB64)); err != nil {
		panic(fmt.Errorf("UnmarshalVT node sealed frame: %w", err))
	}
	out.VerifiedNode.SealedPub = nodeSealed.GetSenderCurvePub()
	out.VerifiedNode.SealedLen = len(nodeSealed.GetCiphertext())

	// 2. Marshal Go vtprotobuf messages -> Node
	goSigBytes := make([]byte, 64)
	for i := range goSigBytes {
		goSigBytes[i] = byte(i + 1)
	}
	goEnv := &v2.Envelope{
		Id:       "env-from-go-001",
		Room:     strPtr("go-room"),
		Thread:   "PROJ-99",
		From:     "go-authority",
		To:       "go-room",
		Marker:   "HANDOFF",
		Subject:  "PROJ-99 cross-language wire vector",
		Body:     "Hello from Go vtprotobuf \u2713",
		Refs:     []string{"https://example.test/go/1"},
		ReplyTo:  strPtr("env-from-go-000"),
		Needs:    v2.Needs_NEEDS_ACK,
		Ts:       "2026-12-10T18:30:00.987654321Z",
		TsUnixNs: 1796927400987654321,
		Ttl:      f64Ptr(600.25),
		Via:      []string{"nats"},
		V:        strPtr("abcdef123456"),
		Protocol: &v2.ProtocolRef{
			Id:       "acme.core",
			Sequence: 12,
			Revision: "` + TEST_REVISION + `",
			Digest:   "` + TEST_DIGEST + `",
		},
		ProtocolFields: map[string]*v2.FieldValue{
			"env":            {Value: &v2.FieldValue_StringValue{StringValue: "prod"}},
			"priority":       {Value: &v2.FieldValue_IntValue{IntValue: 5}},
			"negative_delta": {Value: &v2.FieldValue_IntValue{IntValue: -42}},
			"urgent":         {Value: &v2.FieldValue_BoolValue{BoolValue: true}},
			"dry_run":        {Value: &v2.FieldValue_BoolValue{BoolValue: false}},
		},
		SessionAuth: &v2.SessionAuth{
			Id:           "` + TEST_SESSION_ID + `",
			Signature:    goSigBytes,
			SignatureB64: b64(goSigBytes),
		},
	}
	goEnvBytes, err := goEnv.MarshalVT()
	if err != nil {
		panic(err)
	}
	out.GoEnvelopeB64 = b64(goEnvBytes)

	goEvents := []*v2.BackboneEvent{
		{
			V:        2,
			Seq:      201,
			Cursor:   "201",
			Ts:       "2026-12-10T18:31:00Z",
			TsUnixNs: 1796927460000000000,
			Source:   "go-authority",
			Body: &v2.BackboneEvent_Post{
				Post: &v2.PostEvent{
					Envelope: goEnv,
					Targets:  []string{"agent-node-1", "agent-node-2"},
				},
			},
		},
		{
			V:        2,
			Seq:      202,
			Cursor:   "202",
			Ts:       "2026-12-10T18:32:00Z",
			TsUnixNs: 1796927520000000000,
			Source:   "go-authority",
			Body: &v2.BackboneEvent_CreateRoom{
				CreateRoom: &v2.CreateRoomEvent{
					Room: &v2.Room{
						Name:          "go-room",
						Owner:         "go-authority",
						Purpose:       "Interop channel",
						Subject:       strPtr("proto-v2"),
						Private:       true,
						State:         v2.RoomState_ROOM_STATE_OPEN,
						Refs:          []string{"https://example.test/ref/a"},
						CreatedAt:     "2026-12-10T18:32:00Z",
						CreatedUnixNs: 1796927520000000000,
					},
				},
			},
		},
		{
			V:        2,
			Seq:      203,
			Cursor:   "203",
			Ts:       "2026-12-10T18:33:00Z",
			TsUnixNs: 1796927580000000000,
			Source:   "go-authority",
			Body: &v2.BackboneEvent_ProtocolBarrier{
				ProtocolBarrier: &v2.ProtocolBarrierEvent{
					Previous: "` + TEST_PREVIOUS + `",
					Ref: &v2.ProtocolRef{
						Id:       "acme.core",
						Sequence: 13,
						Revision: "` + TEST_REVISION + `",
						Digest:   "` + TEST_DIGEST + `",
					},
				},
			},
		},
		{
			V:        2,
			Seq:      204,
			Cursor:   "204",
			Ts:       "2026-12-10T18:34:00Z",
			TsUnixNs: 1796927640000000000,
			Source:   "go-authority",
			Body: &v2.BackboneEvent_Runtime{
				Runtime: &v2.RuntimeEvent{
					Id:        "evt-go-rt-1",
					EventType: "authority.ready",
					Tier:      "runtime",
					Actor:     "go-authority",
					DataJson:  "{\\"codec\\":\\"protobuf-v2\\"}",
				},
			},
		},
	}
	for _, ev := range goEvents {
		b, err := ev.MarshalVT()
		if err != nil {
			panic(err)
		}
		out.GoEventsB64 = append(out.GoEventsB64, b64(b))
	}

	goFrameSig := ed25519.Sign(priv, signInput(in.Domain, goEnvBytes))
	goSigned := &v2.SignedFrame{
		WireVersion: 2,
		Domain:      in.Domain,
		KeyId:       in.KeyID,
		Payload:     goEnvBytes,
		Signature:   goFrameSig,
	}
	goSignedBytes, err := goSigned.MarshalVT()
	if err != nil {
		panic(err)
	}
	out.GoSignedB64 = b64(goSignedBytes)

	goSealed := &v2.SealedFrame{
		WireVersion:    2,
		SenderCurvePub: "XGO999CURVEPUBKEY",
		Ciphertext:     []byte{0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04},
	}
	goSealedBytes, err := goSealed.MarshalVT()
	if err != nil {
		panic(err)
	}
	out.GoSealedB64 = b64(goSealedBytes)

	enc, err := json.Marshal(out)
	if err != nil {
		panic(err)
	}
	_, _ = os.Stdout.Write(enc)
}
`;

describe('live Go vtprotobuf <-> Node lib/wire-proto.mjs binary wire interop', () => {
  it('exchanges Envelope, BackboneEvent, SignedFrame (Ed25519), and SealedFrame bidirectionally', () => {
    const tmpDir = fs.mkdtempSync(path.join(os.tmpdir(), 'agent-bus-wire-interop-'));
    try {
      // Mount go.mod, go.sum, and internal/gen/agentbus/v2 in os.tmpdir() so zero files touch the repo.
      fs.copyFileSync(path.join(ROOT, 'go.mod'), path.join(tmpDir, 'go.mod'));
      fs.copyFileSync(path.join(ROOT, 'go.sum'), path.join(tmpDir, 'go.sum'));
      const genParent = path.join(tmpDir, 'internal', 'gen', 'agentbus');
      fs.mkdirSync(genParent, { recursive: true });
      fs.symlinkSync(
        path.join(ROOT, 'internal', 'gen', 'agentbus', 'v2'),
        path.join(genParent, 'v2'),
      );
      fs.writeFileSync(path.join(tmpDir, 'main.go'), GO_INTEROP_HARNESS, 'utf8');

      const keys = makeEd25519Material();
      const domain = 'agent-bus-interop-v2';
      const keyId = 'interop-key-1';

      const nodeEnv = makeRichEnvelope(crypto.randomBytes(64));
      const nodeEnvBytes = encodeEnvelope(nodeEnv);
      const nodeEvents = makeAllBackboneEvents(nodeEnv);
      const nodeEventsB64 = nodeEvents.map((ev) => encodeBackboneEvent(ev).toString('base64'));
      const nodeSignedBytes = encodeSignedFrame(
        signFrame({
          domain,
          keyId,
          payload: nodeEnvBytes,
          privateKeyPem: keys.privateKeyPem,
        }),
      );
      const nodeSealedBytes = encodeSealedFrame({
        wire_version: WIRE_VERSION_V2,
        sender_curve_pub: 'XNODE123CURVEPUB',
        ciphertext: Buffer.from([1, 2, 3, 4, 5, 6, 7, 8, 9, 10]),
      });

      const payload = JSON.stringify({
        ed_seed_b64: keys.seed.toString('base64'),
        ed_pub_b64: keys.pubRaw.toString('base64'),
        domain,
        key_id: keyId,
        node_envelope_b64: nodeEnvBytes.toString('base64'),
        node_events_b64: nodeEventsB64,
        node_signed_b64: nodeSignedBytes.toString('base64'),
        node_sealed_b64: nodeSealedBytes.toString('base64'),
      });

      const stdout = execFileSync('go', ['run', '.'], {
        cwd: tmpDir,
        input: payload,
        encoding: 'utf8',
        maxBuffer: 10 * 1024 * 1024,
      });
      const result = JSON.parse(stdout);

      // Verify Direction 2 (Node -> Go UnmarshalVT + Ed25519 verify)
      assert.equal(result.verified_node.envelope_id, nodeEnv.id);
      assert.equal(result.verified_node.room, nodeEnv.room);
      assert.equal(result.verified_node.reply_to, nodeEnv.reply_to);
      assert.equal(result.verified_node.needs, NEEDS.ANSWER);
      assert.equal(BigInt(result.verified_node.ts_unix_ns), nodeEnv.ts_unix_ns);
      assert.equal(result.verified_node.ttl, nodeEnv.ttl);
      assert.deepEqual(result.verified_node.refs, nodeEnv.refs);
      assert.deepEqual(result.verified_node.via, nodeEnv.via);
      assert.equal(result.verified_node.field_env, 'staging');
      assert.equal(result.verified_node.field_priority, 3);
      assert.equal(result.verified_node.field_neg, -987654321);
      assert.equal(result.verified_node.field_urgent, true);
      assert.equal(result.verified_node.field_dry_run, false);
      assert.deepEqual(result.verified_node.event_kinds, [
        'post',
        'create_room',
        'update_room',
        'members',
        'archive_room',
        'protocol_barrier',
        'binding',
        'runtime',
      ]);
      assert.equal(result.verified_node.signed_verified, true);
      assert.equal(result.verified_node.signed_key_id, keyId);
      assert.equal(result.verified_node.sealed_pub, 'XNODE123CURVEPUB');
      assert.equal(result.verified_node.sealed_len, 10);

      // Verify Direction 1 (Go MarshalVT -> Node decode + Ed25519 verifyFrame)
      const goEnvBytes = Buffer.from(result.go_envelope_b64, 'base64');
      const goEnv = decodeEnvelope(goEnvBytes);
      assert.equal(goEnv.id, 'env-from-go-001');
      assert.equal(goEnv.room, 'go-room');
      assert.equal(goEnv.thread, 'PROJ-99');
      assert.equal(goEnv.from, 'go-authority');
      assert.equal(goEnv.to, 'go-room');
      assert.equal(goEnv.marker, 'HANDOFF');
      assert.equal(goEnv.body, 'Hello from Go vtprotobuf \u2713');
      assert.deepEqual(goEnv.refs, ['https://example.test/go/1']);
      assert.equal(goEnv.reply_to, 'env-from-go-000');
      assert.equal(goEnv.needs, NEEDS.ACK);
      assert.equal(goEnv.ts_unix_ns, 1796927400987654321n);
      assert.equal(goEnv.ttl, 600.25);
      assert.deepEqual(goEnv.via, ['nats']);
      assert.equal(goEnv.v, 'abcdef123456');
      assert.deepEqual(goEnv.protocol, {
        id: 'acme.core',
        sequence: 12,
        revision: TEST_REVISION,
        digest: TEST_DIGEST,
      });
      assert.deepEqual(goEnv.protocol_fields, {
        env: 'prod',
        priority: 5,
        negative_delta: -42,
        urgent: true,
        dry_run: false,
      });
      assert.equal(goEnv.session_auth.id, TEST_SESSION_ID);
      assert.equal(goEnv.session_auth.signature.length, 64);
      assert.equal(goEnv.session_auth.signature[0], 1);
      assert.equal(goEnv.session_auth.signature[63], 64);
      assert.equal(goEnv.session_auth.signature_b64, goEnv.session_auth.signature.toString('base64'));

      // Verify Go-encoded BackboneEvents
      const goEvents = result.go_events_b64.map((b) => decodeBackboneEvent(Buffer.from(b, 'base64')));
      assert.equal(goEvents.length, 4);

      assert.equal(goEvents[0].seq, 201);
      assert.equal(goEvents[0].body.kind, 'post');
      assert.deepEqual(goEvents[0].body.post.targets, ['agent-node-1', 'agent-node-2']);
      assert.deepEqual(goEvents[0].body.post.envelope, goEnv);

      assert.equal(goEvents[1].seq, 202);
      assert.equal(goEvents[1].body.kind, 'create_room');
      assert.equal(goEvents[1].body.create_room.room.name, 'go-room');
      assert.equal(goEvents[1].body.create_room.room.state, ROOM_STATE.OPEN);
      assert.equal(goEvents[1].body.create_room.room.private, true);
      assert.equal(goEvents[1].body.create_room.room.subject, 'proto-v2');
      assert.equal(goEvents[1].body.create_room.room.archived_at, undefined);
      assert.equal(goEvents[1].body.create_room.room.created_unix_ns, 1796927520000000000n);

      assert.equal(goEvents[2].seq, 203);
      assert.equal(goEvents[2].body.kind, 'protocol_barrier');
      assert.equal(goEvents[2].body.protocol_barrier.previous, TEST_PREVIOUS);
      assert.equal(goEvents[2].body.protocol_barrier.ref.sequence, 13);

      assert.equal(goEvents[3].seq, 204);
      assert.equal(goEvents[3].body.kind, 'runtime');
      assert.equal(goEvents[3].body.runtime.event_type, 'authority.ready');
      assert.equal(goEvents[3].body.runtime.data_json, '{"codec":"protobuf-v2"}');

      // Verify Go-signed SignedFrame with Node verifyFrame (Ed25519 verify-before-parse)
      const goSignedBytes = Buffer.from(result.go_signed_b64, 'base64');
      const verifiedGoFrame = verifyFrame(goSignedBytes, {
        expectedDomain: domain,
        publicKeyPem: keys.publicKeyPem,
      });
      assert.equal(verifiedGoFrame.wire_version, 2);
      assert.equal(verifiedGoFrame.domain, domain);
      assert.equal(verifiedGoFrame.key_id, keyId);
      assert.deepEqual(decodeEnvelope(verifiedGoFrame.payload), goEnv);

      // Bit-identical wire bytes check: re-encoding Go-decoded frames/events matches Go MarshalVT byte-for-byte
      assert.deepEqual(encodeSignedFrame(verifiedGoFrame), goSignedBytes);
      assert.deepEqual(encodeBackboneEvent(goEvents[1]), Buffer.from(result.go_events_b64[1], 'base64'));
      assert.deepEqual(encodeBackboneEvent(goEvents[2]), Buffer.from(result.go_events_b64[2], 'base64'));
      assert.deepEqual(encodeBackboneEvent(goEvents[3]), Buffer.from(result.go_events_b64[3], 'base64'));

      // Verify Go-encoded SealedFrame (decoded values + bit-identical wire bytes)
      const goSealedBytes = Buffer.from(result.go_sealed_b64, 'base64');
      const goSealed = decodeSealedFrame(goSealedBytes);
      assert.equal(goSealed.wire_version, 2);
      assert.equal(goSealed.sender_curve_pub, 'XGO999CURVEPUBKEY');
      assert.deepEqual(goSealed.ciphertext, Buffer.from([0xde, 0xad, 0xbe, 0xef, 0x01, 0x02, 0x03, 0x04]));
      assert.deepEqual(encodeSealedFrame(goSealed), goSealedBytes);
    } finally {
      fs.rmSync(tmpDir, { recursive: true, force: true });
    }
  });
});
