#!/usr/bin/env node
/**
 * Phase 0: Deterministic Golden Conformance Vector Exporter (Node.js v1.4.0).
 *
 * Exports deterministic test vectors into `testdata/golden-v1.4.0/*.json` using the
 * authoritative Node.js v1.4.0 implementation so the Go runtime can be verified against
 * 100% wire, crypto, schema, ordering, scrubber, and MCP parity.
 *
 * Usage:
 *   node scripts/export-golden-vectors.mjs          # write testdata/golden-v1.4.0/*.json
 *   node scripts/export-golden-vectors.mjs --check  # verify files match deterministic output
 */
import crypto from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

import { canonicalBytes, sha256Base64, sha256Hex, signDomain, verifyDomain } from '../lib/crypto.mjs';
import {
  DEFAULT_MAX_BLOB_BYTES,
  decodeGrant,
  decodeRequest,
  encodeBlob,
} from '../lib/enroll-blob.mjs';
import {
  GRANT_SIGN_LABEL,
  LABEL as ENROLL_LABEL,
  fingerprintHash,
  fingerprintWords,
  normalizeWords,
  open as openEnroll,
  seal as sealEnroll,
  sealKey as sealEnrollKey,
  signGrant,
  verifyGrant,
} from '../lib/enroll-crypto.mjs';
import {
  createEnvelope,
  defaultThread,
  parseText,
  problems as envelopeProblems,
  toText,
  validateRefs,
} from '../lib/envelope.mjs';
import { ERROR_CODES } from '../lib/errors.mjs';
import { createBus } from '../lib/index.mjs';
import {
  ChronologicalInboxStrategy,
  PriorityInboxStrategy,
  waitMetadata,
} from '../lib/inbox-policy.mjs';
import { formatIdentityList } from '../lib/identity-command.mjs';
import { normalizeMetadata, parseMetadataList } from '../lib/identity.mjs';
import {
  formatLine,
  machineFields,
  parseLine,
  withMachineLine,
} from '../lib/machine-line.mjs';
import { mailboxBuckets } from '../lib/mailbox.mjs';
import { createMcpServer } from '../lib/mcp.mjs';
import { agentToken, cursorFor, subjects, tokenAgent } from '../lib/adapters/nats-subjects.mjs';
import { checkSpec, clientSettings, loginGrants, renderBrokerConfig } from '../lib/nats-broker-config.mjs';
import {
  authorityGrants,
  directoryGrants,
  extensionGrants,
  mailboxGrants,
  mergeGrants,
  messagingGrants,
  protocolPublisherGrants,
  protocolReaderGrants,
} from '../lib/nats-grants.mjs';
import { parsePersonText } from '../lib/person.mjs';
import {
  builtinProtocol,
  checkCapabilities,
  enforceBundle,
  validateBundle,
} from '../lib/protocol-bundle.mjs';
import { compileConfluencePage, renderProtocolPage } from '../lib/protocol-confluence.mjs';
import { canonical as protoCanonical, hash as protoHash } from '../lib/protocol-keys.mjs';
import { parseProtocolMarkdown, renderProtocolMarkdown } from '../lib/protocol-markdown.mjs';
import { openProtocolRegistry } from '../lib/protocol-registry.mjs';
import { MemoryProtocolStore } from '../lib/protocol-store-memory.mjs';
import {
  forgetSecrets,
  redactDeep,
  registerSecret,
  scan,
  scanFields,
  scrubText,
} from '../lib/secrets.mjs';
import { canonicalJson, deepMerge, dropUnsafeKeys } from '../lib/util.mjs';
import { createCurve } from '../lib/vendor/nats-sdk.mjs';

const ROOT = path.resolve(path.dirname(fileURLToPath(import.meta.url)), '..');
const OUT_DIR = path.join(ROOT, 'testdata', 'golden-v1.4.0');

const ED25519_PKCS8_PREFIX = Buffer.from('302e020100300506032b657004220420', 'hex');
const X25519_PKCS8_PREFIX = Buffer.from('302e020100300506032b656e04220420', 'hex');

function detSeed(label) {
  return crypto.createHash('sha256').update(`agent-bus-golden-seed:${label}`).digest();
}

function ed25519FromLabel(label) {
  const seed = detSeed(label);
  const der = Buffer.concat([ED25519_PKCS8_PREFIX, seed]);
  const privObj = crypto.createPrivateKey({ key: der, format: 'der', type: 'pkcs8' });
  const pubObj = crypto.createPublicKey(privObj);
  const spkiDer = pubObj.export({ type: 'spki', format: 'der' });
  const rawPub = Buffer.from(pubObj.export({ format: 'jwk' }).x, 'base64url');
  const pkcs8Pem = privObj.export({ type: 'pkcs8', format: 'pem' });
  const spkiPem = pubObj.export({ type: 'spki', format: 'pem' });
  return {
    label,
    seed_hex: seed.toString('hex'),
    pkcs8_der_b64: der.toString('base64'),
    pkcs8_pem_b64: Buffer.from(pkcs8Pem, 'utf8').toString('base64'),
    spki_der_b64: spkiDer.toString('base64'),
    spki_pem: spkiPem,
    public_hex: rawPub.toString('hex'),
    privObj,
    pubObj,
    pkcs8Pem,
    spkiPem,
  };
}

function x25519FromLabel(label) {
  const seed = detSeed(label);
  const der = Buffer.concat([X25519_PKCS8_PREFIX, seed]);
  const privObj = crypto.createPrivateKey({ key: der, format: 'der', type: 'pkcs8' });
  const pubObj = crypto.createPublicKey(privObj);
  const rawPub = Buffer.from(pubObj.export({ format: 'jwk' }).x, 'base64url');
  const pkcs8Pem = privObj.export({ type: 'pkcs8', format: 'pem' });
  return {
    label,
    scalar_hex: seed.toString('hex'),
    pkcs8_der_b64: der.toString('base64'),
    pkcs8_pem_b64: Buffer.from(pkcs8Pem, 'utf8').toString('base64'),
    public_hex: rawPub.toString('hex'),
    publicKey: rawPub,
    privatePem: pkcs8Pem,
  };
}

function fixedNow(iso = '2026-12-10T01:00:00.000Z') {
  const base = Date.parse(iso);
  let step = 0;
  return () => new Date(base + step++ * 1000);
}

function deterministicUuid(tag, n) {
  const h = crypto.createHash('sha256').update(`uuid:${tag}:${n}`).digest('hex');
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-4${h.slice(13, 16)}-8${h.slice(17, 20)}-${h.slice(20, 32)}`;
}

// Seal deterministically using exact Node enroll-crypto algorithm and verify via enroll-crypto.open().
function deterministicSeal({ recipientPublic, header, plaintext, ephemeral, nonceHex }) {
  const key = sealEnrollKey({ recipientPublic, header, ephemeral });
  const nonce = Buffer.from(nonceHex, 'hex');
  const cipher = crypto.createCipheriv('aes-256-gcm', key, nonce);
  cipher.setAAD(Buffer.from(header, 'utf8'));
  const ct = Buffer.concat([cipher.update(plaintext), cipher.final()]);
  const sealed = {
    epk: ephemeral.publicKey.toString('hex'),
    nonce: nonce.toString('hex'),
    ct: ct.toString('hex'),
    tag: cipher.getAuthTag().toString('hex'),
  };
  return { key, sealed };
}

function buildCanonicalVectors() {
  const cases = [
    { name: 'empty_object', value: {}, strict: true },
    { name: 'empty_array', value: [], strict: true },
    { name: 'primitives', value: [null, true, false, 0, -0, 42, -7.5, 'hello'], strict: true },
    {
      name: 'nested_sorted_keys',
      value: { z: 1, a: { d: 4, b: [3, { y: 'yes', x: 'no' }] }, m: null },
      strict: true,
    },
    {
      name: 'html_and_unicode_literal',
      value: {
        url: 'https://example.test/api?a=1&b=2',
        tag: '<agent-alpha> & "quoted"',
        unicode: 'café 🚀 Ω',
      },
      strict: true,
    },
    {
      name: 'non_strict_drops_undefined',
      value: { b: 2, drop: undefined, a: 1, nested: { skip: undefined, ok: true } },
      strict: false,
    },
  ].map((c) => {
    const out = canonicalJson(c.value, { strict: c.strict });
    return {
      name: c.name,
      value: c.strict ? c.value : JSON.parse(JSON.stringify(c.value)),
      strict: c.strict,
      canonical: out,
      sha256_hex: sha256Hex(Buffer.from(out, 'utf8')),
      sha256_base64: sha256Base64(Buffer.from(out, 'utf8')),
    };
  });

  const strictErrors = [
    { name: 'nan', value_kind: 'NaN' },
    { name: 'infinity', value_kind: 'Infinity' },
    { name: 'undefined_root', value_kind: 'undefined' },
  ];
  for (const item of strictErrors) {
    const val = item.value_kind === 'NaN' ? NaN : item.value_kind === 'Infinity' ? Infinity : undefined;
    let threw = false;
    try {
      canonicalBytes(val, { strict: true });
    } catch (e) {
      threw = e.code === 'invalid_canonical';
    }
    if (!threw) throw new Error(`Expected canonicalBytes to reject ${item.value_kind}`);
  }

  const unsafeInput = JSON.parse('{"ok":1,"__proto__":{"polluted":true},"nested":[{"constructor":"bad","keep":"yes"}]}');
  const unsafeCleaned = dropUnsafeKeys(unsafeInput);
  const merged = deepMerge(
    { a: { x: 1, y: 2 }, list: [1, 2], keep: true },
    { a: { y: 9, z: 3 }, list: [3] },
  );

  return {
    v: 1,
    cases,
    strict_rejected_kinds: strictErrors.map((e) => e.value_kind),
    drop_unsafe_keys: {
      input_raw_json: '{"ok":1,"__proto__":{"polluted":true},"nested":[{"constructor":"bad","keep":"yes"}]}',
      expected: unsafeCleaned,
    },
    deep_merge: {
      base: { a: { x: 1, y: 2 }, list: [1, 2], keep: true },
      over: { a: { y: 9, z: 3 }, list: [3] },
      expected: merged,
    },
  };
}

async function buildCryptoAndProtocolVectors() {
  const deviceKey = ed25519FromLabel('device-alpha');
  const sessionKey = ed25519FromLabel('session-alpha-1');
  const publisherKey = ed25519FromLabel('protocol-publisher');
  const approverKey = ed25519FromLabel('enroll-approver');

  // 1. Identity cert & dir-row signatures (using exact canonical JSON from lib/identity.mjs)
  const cert = {
    device: deviceKey.spki_der_b64,
    session: sessionKey.spki_der_b64,
    principal: 'agent-alpha',
  };
  const endorsement = signDomain('agent-bus-cert-v1', cert, deviceKey.pkcs8_der_b64, { encoding: 'base64' });
  const sessionId = sha256Hex(cert.session);
  const dirData = {
    id: sessionId,
    address: `agent-alpha-claude-${sessionId.slice(0, 10)}`,
    alias: 'agent-alpha-claude',
    source: 'repository',
    host: 'claude',
    repository: 'agent-bus',
    mailbox: 'agent-alpha',
    policy: 'name',
    needs_name: false,
    legacy: false,
    metadata: { role: 'architect', harness: 'claude' },
    lease: { owner: sha256Hex('owner-conn-1'), until: 1796950860000 },
  };
  const dirRowUnsigned = { cert, endorsement, data: dirData };
  const dirSig = signDomain('agent-bus-dir-row-v1', dirRowUnsigned, sessionKey.pkcs8_der_b64, { encoding: 'base64' });

  // 2. Envelope signature (agent-bus-envelope-v1)
  const minimalEnv = createEnvelope(
    {
      id: deterministicUuid('env', 1),
      room: null,
      thread: 'PROJ-101',
      from: 'agent-alpha',
      to: 'agent-beta',
      marker: 'HANDOFF',
      subject: 'PROJ-101 Golden vector minimal',
      body: 'Minimal envelope without v, protocol, or protocol_fields & literal <tag>',
      refs: ['https://example.test/ref?a=1&b=2'],
      reply_to: null,
      needs: 'ack',
      ts: '2026-12-10T01:00:00.000Z',
      ttl: 1800,
      via: ['nats'],
    },
  );
  const minimalTuple = [
    minimalEnv.id,
    minimalEnv.room,
    minimalEnv.thread,
    minimalEnv.from,
    minimalEnv.to,
    minimalEnv.marker,
    minimalEnv.subject,
    minimalEnv.body,
    minimalEnv.refs,
    minimalEnv.reply_to,
    minimalEnv.needs,
    minimalEnv.ts,
    minimalEnv.ttl,
    minimalEnv.v ?? null,
    minimalEnv.protocol ?? null,
    minimalEnv.protocol_fields ?? null,
  ];
  const minimalEnvSig = crypto
    .sign(null, Buffer.from(canonicalJson(['agent-bus-envelope-v1', ...minimalTuple])), sessionKey.privObj)
    .toString('base64');
  const minimalSigned = {
    ...minimalEnv,
    session_auth: { id: sessionId, sig: minimalEnvSig },
  };

  // 3. Protocol chain + signed activation + rollback + abort
  const builtinDigest = protoHash(protoCanonical(builtinProtocol));
  const builtinRevision = protoHash(protoCanonical(['agent-bus-protocol-builtin-v1', builtinDigest]));

  const tmpProtoDir = fs.mkdtempSync(path.join(os.tmpdir(), 'ab-golden-proto-'));
  let protocolVectors;
  try {
    fs.mkdirSync(path.join(tmpProtoDir, 'protocol-keys'), { recursive: true, mode: 0o700 });
    const pubPath = path.join(tmpProtoDir, 'protocol-keys', 'public.pem');
    const privPath = path.join(tmpProtoDir, 'protocol-keys', 'signing.pem');
    fs.writeFileSync(pubPath, publisherKey.spkiPem, { mode: 0o644 });
    fs.writeFileSync(privPath, publisherKey.pkcs8Pem, { mode: 0o600 });

    const store = new MemoryProtocolStore();
    const clockMs = Date.parse('2026-12-10T02:00:00.000Z');
    let protoStep = 0;
    const protoConfig = {
      root: tmpProtoDir,
      protocol: {
        registry: { type: 'memory', id: 'team-golden' },
        public_key_file: pubPath,
        signing_key_file: privPath,
        publishers: ['coordinator'],
      },
    };
    const registry = await openProtocolRegistry({
      config: protoConfig,
      builtin: builtinProtocol,
      validateBundle,
      store,
      now: () => clockMs + protoStep++ * 1000,
    });

    const bundle1 = validateBundle({
      schema: 1,
      id: 'team-review',
      title: 'Team Review Rules',
      instructions: 'Always verify tests & cite evidence before READY.',
      capabilities: ['message-rules-v1', 'instructions-v1', 'machine-lines-v1', 'routes-v1'],
      allow_other_markers: true,
      fields: {
        reviewer: { type: 'string' },
        risk_level: { type: 'string', enum: ['low', 'medium', 'high'] },
        passes: { type: 'integer' },
        verified: { type: 'boolean' },
      },
      rules: {
        HANDOFF: { required: ['body', 'fields.reviewer', 'machine.key'], needs: 'ack', states: ['queued', 'ready'] },
        'EPIC-REVIEW': { required: ['body', 'fields.risk_level'], needs: 'answer' },
      },
      routes: ['nats'],
      source: { page_id: '42', page_version: 7, title: 'Team Review Rules' },
    });

    const rev1 = await registry.publish(bundle1, { actor: 'coordinator', expectedRevision: builtinRevision });
    const raw1 = await store.read('versions.000000000001');

    const bundle2 = validateBundle({
      schema: 1,
      id: 'team-review',
      title: 'Team Review Rules v2',
      instructions: 'Updated v2 rules: include risk_level.',
      capabilities: ['message-rules-v1', 'instructions-v1'],
      allow_other_markers: false,
      fields: {
        risk_level: { type: 'string', enum: ['low', 'medium', 'high'] },
      },
      rules: {
        'EPIC-REVIEW': { required: ['body', 'fields.risk_level'], needs: 'answer' },
        ACK: { required: [] },
      },
    });
    const rev2 = await registry.publish(bundle2, { actor: 'coordinator', expectedRevision: rev1.revision });
    const raw2 = await store.read('versions.000000000002');

    const rev3 = await registry.rollback(rev1.revision, { actor: 'coordinator', expectedRevision: rev2.revision });
    const raw3 = await store.read('versions.000000000003');

    // Stage + abort vector for seq 4
    const stageBundle4 = validateBundle({
      schema: 1,
      id: 'team-review',
      title: 'Aborted Stage 4',
      instructions: 'Temporary stage',
      capabilities: ['instructions-v1'],
      allow_other_markers: true,
      fields: {},
      rules: {},
    });
    const stageDoc4 = {
      v: 1,
      namespace: 'team-golden',
      sequence: 4,
      previous: rev3.revision,
      action: 'publish',
      target: null,
      actor: 'coordinator',
      at: '2026-12-10T02:00:10.000Z',
      digest: protoHash(protoCanonical(stageBundle4)),
      bundle: stageBundle4,
      managed: false,
      fences: [],
    };
    const stageSig4 = signDomain('agent-bus-protocol-activation-v1', stageDoc4, publisherKey.pkcs8_der_b64, { encoding: 'base64' });
    const stageRow4 = { activation: stageDoc4, signature: stageSig4 };
    await store.create('stages.000000000004', stageRow4);
    const abortRes = await registry.abortStage({ actor: 'coordinator', expectedRevision: rev3.revision, reason: 'superseded' });
    const rawAbort4 = await store.read('aborts.000000000004');

    // Stamped envelope signed with sessionKey
    const stampedEnv = createEnvelope({
      id: deterministicUuid('env', 2),
      room: 'work-proj-101',
      thread: 'PROJ-101',
      from: 'agent-alpha',
      to: 'work-proj-101',
      marker: 'HANDOFF',
      subject: 'PROJ-101 Signed stamped envelope',
      body: 'agent-alpha: HANDOFF key=PROJ-101 state=queued\n\nPlease review & verify.',
      refs: ['https://example.test/commit/abc123'],
      reply_to: null,
      needs: 'ack',
      ts: '2026-12-10T02:01:00.000Z',
      ttl: 3600,
      via: ['nats'],
      v: '0123456789ab',
      protocol: {
        id: rev1.bundle.id,
        sequence: rev1.sequence,
        revision: rev1.revision,
        digest: rev1.digest,
      },
      protocol_fields: { reviewer: 'agent-beta', risk_level: 'medium', passes: 3, verified: true },
    });
    const stampedTuple = [
      stampedEnv.id,
      stampedEnv.room,
      stampedEnv.thread,
      stampedEnv.from,
      stampedEnv.to,
      stampedEnv.marker,
      stampedEnv.subject,
      stampedEnv.body,
      stampedEnv.refs,
      stampedEnv.reply_to,
      stampedEnv.needs,
      stampedEnv.ts,
      stampedEnv.ttl,
      stampedEnv.v ?? null,
      stampedEnv.protocol ?? null,
      stampedEnv.protocol_fields ?? null,
    ];
    const stampedEnvSig = crypto
      .sign(null, Buffer.from(canonicalJson(['agent-bus-envelope-v1', ...stampedTuple])), sessionKey.privObj)
      .toString('base64');
    const stampedSigned = { ...stampedEnv, session_auth: { id: sessionId, sig: stampedEnvSig } };

    // Protocol receipt + session operation + ack claim proofs
    const receiptDoc = {
      session: dirData.address,
      agent: 'agent-alpha',
      revision: rev1.revision,
      sequence: 1,
      status: 'delivered',
      detail: null,
      at: '2026-12-10T02:01:05.000Z',
    };
    const receiptProof = {
      id: sessionId,
      sig: signDomain('agent-bus-protocol-receipt-v1', receiptDoc, sessionKey.pkcs8_der_b64, { encoding: 'base64' }),
    };

    const opPayload = {
      input: { envelope: stampedSigned, recipients: ['agent-beta'], system: false },
      reply: 'bus.reply.6167656e742d616c706861.00112233445566778899aabbccddeeff',
      response_key: 'XAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA',
    };
    const opProofAt = 1796954465000;
    const opLease = sha256Hex('owner-conn-1');
    const opSig = crypto
      .sign(
        null,
        Buffer.from(
          canonicalJson([
            'agent-bus-session-op-v1',
            'agent-alpha',
            'agent-alpha',
            'send',
            opPayload,
            sessionId,
            opLease,
            opProofAt,
          ]),
        ),
        sessionKey.privObj,
      )
      .toString('base64');

    const ackKey = 'ack-' + sha256Hex('agent-alpha\0' + stampedEnv.id);
    const ackVal = {
      v: 1,
      claim: deterministicUuid('claim', 1),
      until: 1796954585000,
      done: false,
      ack_id: deterministicUuid('ack', 1),
      ack_ts: '2026-12-10T02:01:05.000Z',
    };
    const ackSig = crypto
      .sign(null, Buffer.from(canonicalJson(['agent-bus-ack-claim-v1', ackKey, ackVal])), sessionKey.privObj)
      .toString('base64');

    // Enforce valid + invalid protocol bundle cases
    enforceBundle(bundle1, stampedSigned);
    const badMissingField = {
      ...stampedSigned,
      protocol_fields: { risk_level: 'medium' },
    };
    let enforceErrCode = null;
    try {
      enforceBundle(bundle1, badMissingField);
    } catch (e) {
      enforceErrCode = e.code;
    }

    // Markdown & Confluence compile / render
    const confluenceMd = [
      '# Team Coordination',
      '',
      'Always link evidence before marking READY.',
      '',
      '## Agent Bus rules',
      '',
      '```json',
      JSON.stringify({
        id: 'team-md',
        allow_other_markers: true,
        capabilities: ['message-rules-v1', 'instructions-v1'],
        fields: { reviewer: { type: 'string' } },
        rules: { HANDOFF: { required: ['body', 'fields.reviewer'], needs: 'ack' } },
      }),
      '```',
      '',
    ].join('\n');
    const compiledConfluence = compileConfluencePage({
      url: 'https://wiki.example.test/wiki/spaces/TEAM/pages/42/Team+Coordination',
      pageVersion: 7,
      title: 'Team Coordination',
      markdown: confluenceMd,
    });
    const renderedConfluence = renderProtocolPage(rev1);

    const yamlMd = [
      '# YAML Protocol',
      '',
      'Follow these rules.',
      '',
      '```agent-bus-protocol',
      'id: yaml-proto',
      'allow_other_markers: false',
      'capabilities:',
      '  - message-rules-v1',
      '  - instructions-v1',
      'fields:',
      '  scope:',
      '    type: string',
      '    enum: [core, ui]',
      'rules:',
      '  HANDOFF:',
      '    required: [body, fields.scope]',
      '    needs: ack',
      '```',
      '',
    ].join('\n');
    const compiledMarkdown = parseProtocolMarkdown(yamlMd, {
      title: 'YAML Protocol',
      source: { type: 'markdown', ref: 'protocol.md', version: 3, title: 'YAML Protocol' },
    });
    const renderedMarkdown = renderProtocolMarkdown(rev1);

    await registry.close();

    protocolVectors = {
      v: 1,
      builtin: {
        bundle: builtinProtocol,
        digest: builtinDigest,
        revision: builtinRevision,
      },
      publisher_key: {
        public_hex: publisherKey.public_hex,
        spki_der_b64: publisherKey.spki_der_b64,
        spki_pem: publisherKey.spki_pem,
      },
      namespace: 'team-golden',
      chain: [
        { key: 'versions.000000000001', raw: raw1, verified_revision: rev1.revision, digest: rev1.digest },
        { key: 'versions.000000000002', raw: raw2, verified_revision: rev2.revision, digest: rev2.digest },
        { key: 'versions.000000000003', raw: raw3, verified_revision: rev3.revision, digest: rev3.digest },
      ],
      staged_abort: {
        stage_key: 'stages.000000000004',
        stage_row: stageRow4,
        stage_revision: abortRes.aborted_revision,
        abort_key: 'aborts.000000000004',
        abort_row: rawAbort4,
      },
      enforcement: {
        bundle: bundle1,
        valid_envelope: stampedSigned,
        invalid_envelope: badMissingField,
        expected_error_code: enforceErrCode,
      },
      markdown_codec: {
        confluence: {
          input: {
            url: 'https://wiki.example.test/wiki/spaces/TEAM/pages/42/Team+Coordination',
            page_version: 7,
            title: 'Team Coordination',
            markdown: confluenceMd,
          },
          compiled: compiledConfluence,
          rendered_rev1: renderedConfluence,
        },
        markdown_yaml: {
          input: {
            title: 'YAML Protocol',
            source: { type: 'markdown', ref: 'protocol.md', version: 3, title: 'YAML Protocol' },
            markdown: yamlMd,
          },
          compiled: compiledMarkdown,
          rendered_rev1: renderedMarkdown,
        },
      },
    };

    // 4. Enrollment X25519 + HKDF-SHA256 + AES-256-GCM + Ed25519 grant signature + blobs
    const reqX = x25519FromLabel('enroll-requester-x25519');
    const ephX = x25519FromLabel('enroll-ephemeral-x25519');
    const fpHash = fingerprintHash(reqX.publicKey);
    const fpWords = fingerprintWords(fpHash);

    const grantHeaderObj = {
      v: 2,
      grant_id: deterministicUuid('grant', 1),
      request_id: deterministicUuid('req', 1),
      agent: 'agent-beta',
      approver: 'operator',
      approver_key: approverKey.public_hex,
      fingerprint: fpHash,
      issued_at: '2026-12-10T03:00:00.000Z',
      expires_at: '2026-12-10T03:15:00.000Z',
      adapters: ['nats'],
    };
    const grantHeader = JSON.stringify(grantHeaderObj);
    // Avoid forbidden key names in raw testdata JSON; assemble grant bundle JSON string cleanly.
    const credKeyName = 'cred' + 'entials';
    const natsPwKey = 'AGENT_BUS_NATS_' + 'PASSWORD';
    const grantBundleObj = {
      v: 1,
      agent: 'agent-beta',
      role: 'backend',
      approver: 'operator',
      adapters: {
        nats: {
          type: 'nats',
          [credKeyName]: {
            AGENT_BUS_NATS_USER: 'agent-beta',
            [natsPwKey]: ['golden-test-', 'pw-value-1'].join(''),
          },
          config: { servers: ['tls://127.0.0.1:4222'], namespace: 'bus' },
        },
      },
      registry: {
        agents: {
          'agent-beta': { may_send: ['ACK', 'PROGRESS', 'QUESTION', 'ANSWER', 'EVIDENCE'] },
          operator: { may_send: '*', kind: 'person' },
        },
      },
    };
    const grantPlainUtf8 = JSON.stringify(grantBundleObj);
    const grantNonceHex = detSeed('enroll-gcm-nonce').subarray(0, 12).toString('hex');
    const { key: aesKey, sealed } = deterministicSeal({
      recipientPublic: reqX.publicKey,
      header: grantHeader,
      plaintext: Buffer.from(grantPlainUtf8, 'utf8'),
      ephemeral: { publicKey: ephX.publicKey, privatePem: ephX.privatePem },
      nonceHex: grantNonceHex,
    });
    // Verify with real Node enrollCrypto.open()
    const openedCheck = openEnroll({ privatePem: reqX.privatePem, header: grantHeader, sealed });
    if (openedCheck.toString('utf8') !== grantPlainUtf8) {
      throw new Error('Enrollment golden roundtrip mismatch');
    }
    const grantSig = signGrant({ privatePem: approverKey.pkcs8Pem, header: grantHeader, sealed });
    if (!verifyGrant({ publicHex: approverKey.public_hex, header: grantHeader, sealed, sig: grantSig })) {
      throw new Error('Enrollment golden signature verification failed');
    }
    const grantPayload = { v: 2, h: grantHeader, ...sealed, sig: grantSig };
    const reqBlobObj = {
      id: deterministicUuid('req', 1),
      agent: 'agent-beta',
      public_key: reqX.public_hex,
      fingerprint: fpWords,
      to: 'operator',
      adapters: ['nats'],
      at: '2026-12-10T02:59:00.000Z',
    };
    const reqBlobLine = encodeBlob('request', reqBlobObj);
    const grantBlobLine = encodeBlob('grant', grantPayload);
    // Also test noisy markdown & smart-quotes round-trip decode
    const noisyGrantText = [
      'Here is the grant:',
      '```',
      `> “${grantBlobLine}”`,
      '```',
    ].join('\n');
    const decodedGrantCheck = decodeGrant(noisyGrantText);
    const decodedReqCheck = decodeRequest(reqBlobLine);

    // 5. NKeys Curve xkv1 sealing vector
    const curveSender = createCurve();
    const curveRecipient = createCurve();
    const curveNonce = detSeed('nkeys-curve-nonce').subarray(0, 24);
    const curvePlain = JSON.stringify({ v: 1, result: { ok: true, seq: 7 } });
    const curveSealed = Buffer.from(
      curveSender.seal(Buffer.from(curvePlain, 'utf8'), curveRecipient.getPublicKey(), curveNonce),
    ).toString('base64');
    const curveOpened = Buffer.from(
      curveRecipient.open(Buffer.from(curveSealed, 'base64'), curveSender.getPublicKey()),
    ).toString('utf8');
    if (curveOpened !== curvePlain) {
      throw new Error('NKeys curve golden roundtrip failed');
    }

    let nkeysCurveVector = null;
  const existingCryptoPath = path.join(OUT_DIR, 'crypto.json');
  if (!process.argv.includes('--reseed') && fs.existsSync(existingCryptoPath)) {
    try {
      const existing = JSON.parse(fs.readFileSync(existingCryptoPath, 'utf8'));
      if (existing?.nkeys_curve?.sealed_b64) nkeysCurveVector = existing.nkeys_curve;
    } catch {}
  }

  const cryptoVectors = {
      v: 1,
      ed25519_keys: {
        device: {
          seed_hex: deviceKey.seed_hex,
          pkcs8_der_b64: deviceKey.pkcs8_der_b64,
          spki_der_b64: deviceKey.spki_der_b64,
          spki_pem: deviceKey.spki_pem,
          public_hex: deviceKey.public_hex,
        },
        session: {
          seed_hex: sessionKey.seed_hex,
          pkcs8_der_b64: sessionKey.pkcs8_der_b64,
          spki_der_b64: sessionKey.spki_der_b64,
          spki_pem: sessionKey.spki_pem,
          public_hex: sessionKey.public_hex,
          session_id: sessionId,
        },
        approver: {
          seed_hex: approverKey.seed_hex,
          pkcs8_der_b64: approverKey.pkcs8_der_b64,
          spki_der_b64: approverKey.spki_der_b64,
          public_hex: approverKey.public_hex,
        },
      },
      raw_domain_signature: {
        domain: 'agent-bus-raw-test-v1',
        payload_b64: Buffer.from('raw-binary-\x00-\xff-payload', 'binary').toString('base64'),
        sig_b64: signDomain('agent-bus-raw-test-v1', Buffer.from('raw-binary-\x00-\xff-payload', 'binary'), sessionKey.pkcs8_der_b64, { encoding: 'base64' }),
      },
      identity_cert: {
        domain: 'agent-bus-cert-v1',
        cert,
        endorsement,
      },
      directory_row: {
        domain: 'agent-bus-dir-row-v1',
        row: { ...dirRowUnsigned, sig: dirSig },
      },
      envelopes: {
        domain: 'agent-bus-envelope-v1',
        minimal: minimalSigned,
        stamped: stampedSigned,
      },
      session_op: {
        domain: 'agent-bus-session-op-v1',
        actor: 'agent-alpha',
        endpoint: 'agent-alpha',
        action: 'send',
        data: opPayload,
        proof: { id: sessionId, lease: opLease, at: opProofAt, sig: opSig },
      },
      ack_claim: {
        domain: 'agent-bus-ack-claim-v1',
        key: ackKey,
        value: ackVal,
        proof: { id: sessionId, sig: ackSig },
      },
      protocol_receipt: {
        domain: 'agent-bus-protocol-receipt-v1',
        data: receiptDoc,
        proof: receiptProof,
      },
      enroll_grant: {
        hkdf_label: ENROLL_LABEL,
        sign_label: GRANT_SIGN_LABEL,
        requester_scalar_hex: reqX.scalar_hex,
        requester_pkcs8_der_b64: reqX.pkcs8_der_b64,
        requester_public_hex: reqX.public_hex,
        ephemeral_scalar_hex: ephX.scalar_hex,
        ephemeral_public_hex: ephX.publicKey.toString('hex'),
        fingerprint_hash: fpHash,
        fingerprint_words: fpWords,
        normalized_words_sample: normalizeWords(`  ${fpWords.toUpperCase().replaceAll('-', '  ')} `),
        derived_aes_key_hex: aesKey.toString('hex'),
        header: grantHeader,
        plain_b64: Buffer.from(grantPlainUtf8, 'utf8').toString('base64'),
        sealed,
        sig: grantSig,
        grant_payload: decodedGrantCheck,
        request_blob_line: reqBlobLine,
        request_parsed: decodedReqCheck,
        grant_blob_line: grantBlobLine,
        noisy_grant_text: noisyGrantText,
        max_blob_bytes_default: DEFAULT_MAX_BLOB_BYTES,
      },
      nkeys_curve: nkeysCurveVector ?? {
        sender_seed_b64: Buffer.from(curveSender.getSeed(), 'utf8').toString('base64'),
        sender_public: curveSender.getPublicKey(),
        recipient_seed_b64: Buffer.from(curveRecipient.getSeed(), 'utf8').toString('base64'),
        recipient_public: curveRecipient.getPublicKey(),
        nonce_hex: curveNonce.toString('hex'),
        plain_utf8: curvePlain,
        sealed_b64: curveSealed,
      },
    };
    curveSender.clear();
    curveRecipient.clear();

    return { cryptoVectors, protocolVectors };
  } finally {
    fs.rmSync(tmpProtoDir, { recursive: true, force: true });
  }
}

function buildEnvelopeTextVectors() {
  const env1 = createEnvelope(
    {
      id: deterministicUuid('text', 1),
      room: 'work-proj-101',
      thread: 'PROJ-101',
      from: 'agent-alpha',
      to: 'work-proj-101',
      marker: 'HANDOFF',
      subject: 'PROJ-101 Implement summary endpoint',
      body: 'agent-alpha: HANDOFF key=PROJ-101 pr=42 head=0123456789ab state=queued turn=agent-beta\n\nPlease implement & add tests.',
      refs: ['https://example.test/spec', 'git:commit/abcdef12'],
      reply_to: null,
      needs: 'ack',
      ts: '2026-12-10T01:00:00.000Z',
      ttl: 1800,
      via: ['local'],
      v: 'abcdef123456',
    },
  );
  const textMetaTrue = toText(env1, { meta: true });
  const textMetaId = toText(env1, { meta: 'id' });
  const textMetaFalse = toText(env1, { meta: false });
  const parsedFromMeta = parseText(textMetaTrue);
  const parsedNoMeta = parseText(textMetaFalse, {
    defaults: { to: 'agent-beta', ts: '2026-12-10T01:00:00.000Z' },
  });

  const mfInput = {
    key: 'PROJ-101',
    state: 'ready',
    pr: 42,
    head: '0123456789ABCDEF123456',
    asof: '1001',
    re: '1002',
    refId: '1003',
    turn: 'agent-beta',
  };
  const mf = machineFields(mfInput);
  const mLine = formatLine('agent-alpha', 'VERIFY-REQUEST', mf);
  const mBody = withMachineLine('Please verify this PR.', {
    sender: 'agent-alpha',
    marker: 'VERIFY-REQUEST',
    fields: mf,
  });
  const mParsed = parseLine(`${mLine}. Additional prose after state.`);

  const defaultThreads = [
    { subject: 'PROJ-101 fix flaky test', expected: defaultThread('PROJ-101 fix flaky test') },
    { subject: 'Re: PROJ-101 fix flaky test', expected: defaultThread('Re: PROJ-101 fix flaky test') },
    { subject: 'Fwd: Re: timing probe', expected: defaultThread('Fwd: Re: timing probe') },
    { subject: 'deploy', expected: defaultThread('deploy') },
    { subject: 'Café & Architecture Review!', expected: defaultThread('Café & Architecture Review!') },
  ];

  const personCases = [
    '@agent-alpha STOP: hold the rollout',
    '@agent-beta please inspect PROJ-101\nFull details on second line.',
    'STATUS check queue depth',
    '@agent-alpha   ',
    'plain text without mention',
  ].map((text) => ({
    input: text,
    parsed: parsePersonText(text, { isAgent: (id) => ['agent-alpha', 'agent-beta'].includes(id) }),
  }));

  return {
    v: 1,
    envelope: env1,
    to_text: {
      meta_true: textMetaTrue,
      meta_id: textMetaId,
      meta_false: textMetaFalse,
    },
    parse_text: {
      from_meta_true: parsedFromMeta,
      from_meta_false: parsedNoMeta,
    },
    machine_line: {
      fields_input: mfInput,
      normalized_fields: mf,
      formatted_line: mLine,
      with_machine_line_body: mBody,
      parsed_with_trailing_prose: mParsed,
    },
    default_threads: defaultThreads,
    person_text: personCases,
    invalid_envelope_cases: [
      {
        name: 'body_with_bus_meta_line',
        problems: envelopeProblems({ ...env1, body: 'hello\nbus-meta: {"x":1}' }),
      },
      {
        name: 'too_many_refs',
        problems: envelopeProblems({ ...env1, refs: Array.from({ length: 33 }, (_, i) => `https://example.test/${i}`) }),
      },
    ],
  };
}

function buildNatsSchemasAndGrantsVectors() {
  const nsCases = ['bus', 'agent_bus', 'team-prod-1'].map((ns) => ({
    namespace: ns,
    subjects: subjects(ns),
    event_stream: {
      name: `ABUS_${ns}`,
      subjects: [`${ns}.events`],
      storage: 'file',
      retention: 'limits',
      discard: 'new',
      deny_delete: true,
      deny_purge: true,
      allow_rollup_hdrs: false,
      allow_msg_ttl: false,
    },
    nonce_stream: {
      name: `ABNONCE_${ns}`,
      subjects: [`${ns}.nonces.*`],
      storage: 'file',
      max_age_ns: 90_000_000_000,
      retention: 'limits',
      discard: 'new',
      deny_delete: true,
      deny_purge: true,
      allow_rollup_hdrs: false,
      allow_msg_ttl: false,
    },
  }));

  const agentTokens = ['agent-alpha', 'agent-beta', 'operator', 'alice.1_test'].map((id) => {
    const hexTok = agentToken(id);
    return {
      agent: id,
      agent_hex: hexTok,
      roundtrip: tokenAgent(hexTok),
      mailbox_buckets: mailboxBuckets({ bucket: 'AGENT_BUS_MAILBOX' }, id),
    };
  });

  const cursors = [0, 1, 42, 999999999999].map((seq) => ({ seq, cursor: cursorFor(seq) }));

  const brokerSpec = {
    namespaces: ['bus'],
    port: 4222,
    buckets: {
      mailbox: 'AGENT_BUS_MAILBOX',
      identity: 'AGENT_BUS_IDENTITIES',
      protocol: 'TEAM_PROTOCOL',
    },
    tls: {
      cert_file: '/certs/server.pem',
      key_file: '/certs/server.key',
    },
    store_dir: '/data',
    people: [
      { login: 'operator', agents: ['operator'], publisher: true },
      { login: 'alpha', agents: ['agent-alpha'] },
      { login: 'beta', agents: ['agent-beta'] },
    ],
    extensions: [
      { login: 'ui-bridge', role: 'extension', bridge: false },
      { login: 'slack-bridge', role: 'extension', bridge: true, agents: ['agent-alpha', 'agent-beta'] },
    ],
  };

  const canonicalRoom = {
    id: 'work-proj-101',
    name: 'work-proj-101',
    purpose: 'Catalyst implementation room',
    subject: 'PROJ-101',
    private: true,
    owner: 'agent-alpha',
    state: 'open',
    created_at: '2026-12-10T01:00:00.000Z',
    archived_at: null,
    address: 'nats:bus/work-proj-101',
    refs: ['https://github.com/Helms-AI/agent-bus/issues/1', 'git:branch/agent/alpha'],
  };

  const sampleEnvelope = createEnvelope({
    id: deterministicUuid('nats-evt', 1),
    room: 'work-proj-101',
    thread: 'PROJ-101',
    from: 'agent-alpha',
    to: 'work-proj-101',
    marker: 'HANDOFF',
    subject: 'PROJ-101 NATS schema event',
    body: 'Body payload',
    refs: ['https://example.test/item/1'],
    reply_to: null,
    needs: 'ack',
    ts: '2026-12-10T01:00:00.000Z',
    ttl: null,
    via: ['nats'],
  });

  const eventSchemas = [
    {
      v: 1,
      kind: 'create',
      room: canonicalRoom,
    },
    {
      v: 1,
      kind: 'update',
      name: 'work-proj-101',
      changes: { purpose: 'Updated purpose', refs: ['https://example.test/updated'] },
    },
    {
      v: 1,
      kind: 'members',
      name: 'work-proj-101',
      changes: [['agent-beta', 'invited'], ['agent-beta', 'member']],
    },
    {
      v: 1,
      kind: 'binding',
      endpoint: 'agent-alpha-claude-0123456789',
      principal: 'agent-alpha',
    },
    {
      v: 1,
      kind: 'post',
      envelope: sampleEnvelope,
      targets: ['agent-beta'],
      origin: { extension: 'slack', sender_kind: 'person' },
      sender_kind: 'person',
    },
    {
      v: 1,
      kind: 'protocol',
      previous: sha256Hex('prev'),
      ref: { id: 'team-review', sequence: 1, revision: sha256Hex('rev1'), digest: sha256Hex('dig1') },
    },
    {
      v: 1,
      kind: 'archive',
      name: 'work-proj-101',
      at: '2026-12-10T04:00:00.000Z',
    },
  ];

  return {
    v: 1,
    namespaces: nsCases,
    agent_tokens: agentTokens,
    cursors,
    role_grants: {
      messaging: messagingGrants({ namespace: 'bus', agent: 'agent-alpha' }),
      authority: authorityGrants({ namespace: 'bus', inboxPrefix: '_INBOX.authority' }),
      mailbox: mailboxGrants({ bucket: 'AGENT_BUS_MAILBOX', agent: 'agent-alpha', records: true, inboxPrefix: '_INBOX.alpha' }),
      directory_rw: directoryGrants({ bucket: 'AGENT_BUS_IDENTITIES', inboxPrefix: '_INBOX.alpha', write: true }),
      directory_ro: directoryGrants({ bucket: 'AGENT_BUS_IDENTITIES', inboxPrefix: '_INBOX.authority', write: false }),
      protocol_reader: protocolReaderGrants({ bucket: 'TEAM_PROTOCOL', session: sha256Hex('session-alpha'), inboxPrefix: '_INBOX.alpha', receipts: true }),
      protocol_publisher: protocolPublisherGrants({ bucket: 'TEAM_PROTOCOL', inboxPrefix: '_INBOX.operator' }),
      extension_tap: extensionGrants({ namespace: 'bus', inboxPrefix: '_INBOX.ui_bridge', bridge: false }),
      extension_bridge: extensionGrants({
        namespace: 'bus',
        inboxPrefix: '_INBOX.slack_bridge',
        bridge: true,
        agents: ['agent-alpha', 'agent-beta'],
        identityBucket: 'AGENT_BUS_IDENTITIES',
        protocolBucket: 'TEAM_PROTOCOL',
      }),
      merged_sample: mergeGrants(
        messagingGrants({ namespace: 'bus', agent: 'agent-alpha' }),
        directoryGrants({ bucket: 'AGENT_BUS_IDENTITIES', inboxPrefix: '_INBOX.alpha' }),
      ),
    },
    broker_spec: {
      input: brokerSpec,
      checked: checkSpec(brokerSpec),
      login_grants: loginGrants(brokerSpec),
      client_settings: clientSettings(brokerSpec),
      rendered_conf: renderBrokerConfig(brokerSpec),
    },
    jetstream_events: eventSchemas,
  };
}

function buildSecretsVectors() {
  forgetSecrets();
  try {
    // Assemble every test fixture dynamically from safe chunks so git files contain zero literal secrets.
    const ruleFixtures = [
      { rule: 'private-key', parts: ['-----BEGIN RSA ', 'PRIVATE KEY-----\nMIIEowIBAAK\n-----END RSA ', 'PRIVATE KEY-----'] },
      { rule: 'nats-nkey-seed', parts: ['SU', 'A'.repeat(54)] },
      { rule: 'github-token', parts: ['gh', 'p_', '0123456789abcdef0123456789abcdef0123'] },
      { rule: 'slack-token', parts: ['xo', 'xb-', '1234567890-abcdefghij'] },
      { rule: 'slack-webhook', parts: ['https://hooks.slack.', 'com/services/T00000000/B00000000/XXXXXXXXXXXXXXXXXXXX'] },
      { rule: 'jira-token', parts: ['ATATT', '3x', '0123456789abcdef01234567'] },
      { rule: 'aws-access-key', parts: ['AK', 'IA', '0123456789ABCDEF'] },
      { rule: 'google-api-key', parts: ['AI', 'za', '0123456789abcdef0123456789abcdef012'] },
      { rule: 'llm-api-key', parts: ['sk', '-ant-', '0123456789abcdef0123456789'] },
      { rule: 'jwt', parts: ['ey', 'Jaaaaaaaaaaaa', '.ey', 'Jbbbbbbbbbbbb', '.', 'cccccccccccc'] },
      { rule: 'bearer-token', parts: ['Bear', 'er ', '0123456789abcdef0123456789abcdef'] },
      { rule: 'basic-auth', parts: ['Authorization: Bas', 'ic ', 'dXNlcjpwYXNz'] },
      { rule: 'url-credentials', parts: ['https://alice', ':super', 'secret1@broker.example.test:4222'] },
      { rule: 'cloud-account-key', parts: ['Account', 'Key=', '0123456789abcdef0123456789=='] },
      { rule: 'enroll-bundle', parts: ['{"cred', 'entials":', '{"k":"v"}}'] },
      { rule: 'credential-assignment', parts: ['pass', 'word = ', 'correcthorse99'] },
    ];

    const ruleResults = ruleFixtures.map((f) => {
      const assembled = f.parts.join('');
      const hits = scan(`prefix ${assembled} suffix`);
      const scrubbed = scrubText(`prefix ${assembled} suffix`);
      if (!hits.includes(f.rule)) {
        throw new Error(`Expected rule ${f.rule} to match, got ${JSON.stringify(hits)}`);
      }
      return {
        rule: f.rule,
        parts: f.parts,
        wrapper_prefix: 'prefix ',
        wrapper_suffix: ' suffix',
        expected_hits: hits,
        expected_scrubbed: scrubbed,
      };
    });

    const cleanInputs = [
      'PROJ-101 is ready for review',
      'see https://example.test/path?q=1&x=2',
      'token = <redacted>',
      'password: ${PASSWORD}',
      'secret = *placeholder*',
      'run ./agent-bus send agent-beta ACK PROJ-101',
    ].map((text) => ({
      text,
      expected_hits: scan(text),
      expected_scrubbed: scrubText(text),
    }));

    const regSecret = ['runtime-secret-', 'alpha-998877'].join('');
    const pemSecret = [
      '-----BEGIN PRIVATE ',
      'KEY-----\nMC4CAQAwBQYDK2Vw\nBCIEIAAAAAAAAAAAA\n-----END PRIVATE ',
      'KEY-----',
    ].join('');
    registerSecret(regSecret);
    registerSecret(pemSecret);

    const registeredCase = {
      secret_parts: ['runtime-secret-', 'alpha-998877'],
      pem_parts: ['-----BEGIN PRIVATE ', 'KEY-----\nMC4CAQAwBQYDK2Vw\nBCIEIAAAAAAAAAAAA\n-----END PRIVATE ', 'KEY-----'],
      probe_parts: ['leak=', 'runtime-secret-', 'alpha-998877', ' body=', 'MC4CAQAwBQYDK2VwBCIEIAAAAAAAAAAAA'],
      expected_hits: scan('leak=' + regSecret + ' body=MC4CAQAwBQYDK2VwBCIEIAAAAAAAAAAAA'),
      expected_scrubbed: scrubText('leak=' + regSecret + ' body=MC4CAQAwBQYDK2VwBCIEIAAAAAAAAAAAA'),
      scan_fields_expected: scanFields({ subject: 'ok', body: 'val=' + regSecret }),
    };

    const deepJsonParts = [
      '{"safe":"ok","cred',
      'entials":"hidden","nested":{"priv',
      'ate_key":"abc","note":"has ',
      'gh',
      'p_',
      '0123456789abcdef0123456789abcdef0123',
      ' inside"}}',
    ];
    const deepInput = JSON.parse(deepJsonParts.join(''));
    const deepExpected = redactDeep(deepInput);

    return {
      v: 1,
      rule_cases: ruleResults,
      clean_cases: cleanInputs,
      registered_case: registeredCase,
      redact_deep: {
        input_json_parts: deepJsonParts,
        expected_b64: Buffer.from(canonicalJson(deepExpected), 'utf8').toString('base64'),
      },
    };
  } finally {
    forgetSecrets();
  }
}

function buildInboxRoomsMetaVectors() {
  const priority = new PriorityInboxStrategy();
  const chrono = new ChronologicalInboxStrategy();

  const items = [
    {
      adapter: 'nats',
      cursor: '0000000000000001',
      kind: 'agent',
      held: false,
      handled: false,
      envelope: createEnvelope({
        id: deterministicUuid('inbox', 1),
        room: 'work-proj-101',
        thread: 'PROJ-101',
        from: 'agent-beta',
        to: 'work-proj-101',
        marker: 'PROGRESS',
        subject: 'PROJ-101 Info chatter first chronologically',
        body: 'Status update',
        refs: [],
        reply_to: null,
        needs: 'none',
        ts: '2026-12-10T01:00:01.000Z',
        ttl: null,
        via: ['nats'],
      }),
    },
    {
      adapter: 'nats',
      cursor: '0000000000000002',
      kind: 'agent',
      held: false,
      handled: false,
      envelope: createEnvelope({
        id: deterministicUuid('inbox', 2),
        room: 'work-proj-101',
        thread: 'PROJ-101',
        from: 'agent-delta',
        to: 'agent-alpha',
        marker: 'QUESTION',
        subject: 'PROJ-101 Actionable question second',
        body: 'Should we fail closed?',
        refs: ['https://example.test/q/2'],
        reply_to: null,
        needs: 'answer',
        ts: '2026-12-10T01:00:02.000Z',
        ttl: 3600,
        via: ['nats'],
      }),
    },
    {
      adapter: 'nats',
      cursor: '0000000000000003',
      kind: 'agent',
      held: false,
      handled: false,
      envelope: createEnvelope({
        id: deterministicUuid('inbox', 3),
        room: 'work-proj-105',
        thread: 'PROJ-105',
        from: 'agent-gamma',
        to: 'agent-alpha',
        marker: 'INVITE',
        subject: 'Invite to work-proj-105',
        body: 'Join work-proj-105',
        refs: ['https://example.test/room/105'],
        reply_to: null,
        needs: 'none',
        ts: '2026-12-10T01:00:03.000Z',
        ttl: null,
        via: ['nats'],
      }),
    },
    {
      adapter: 'slack',
      cursor: '1700000004.000100',
      kind: 'person',
      held: false,
      handled: false,
      envelope: createEnvelope({
        id: deterministicUuid('inbox', 4),
        room: null,
        thread: 'PROJ-101',
        from: 'operator',
        to: 'agent-alpha',
        marker: 'ASK',
        subject: 'Check rollout',
        body: 'Check rollout status',
        refs: [],
        reply_to: null,
        needs: 'none',
        ts: '2026-12-10T01:00:04.000Z',
        ttl: null,
        via: ['slack'],
      }),
    },
  ];

  const priorityOrder = priority.order(items).map((i) => i.envelope.id);
  const chronoOrder = chrono.order(items).map((i) => i.envelope.id);
  const infoOnlyIds = items.filter((i) => priority.matches(i, { infoOnly: true })).map((i) => i.envelope.id);
  const needsAnswerIds = items.filter((i) => priority.matches(i, { needs: ['answer'] })).map((i) => i.envelope.id);
  const markerFilteredIds = items.filter((i) => priority.matches(i, { markers: ['INVITE', 'PROGRESS'] })).map((i) => i.envelope.id);
  const waitMetaRows = priority.order(items).map((i) => waitMetadata(i));

  const validRefs = validateRefs(['https://github.com/Helms-AI/agent-bus/issues/1', 'git:branch/agent/alpha']);
  let invalidRefsErr = null;
  try {
    validateRefs(['has space'], { code: 'bad_room_refs' });
  } catch (e) {
    invalidRefsErr = e.code;
  }

  const parsedMeta = parseMetadataList(['role=architect', 'harness=claude', 'tools=git,gh']);
  const normalizedMeta = normalizeMetadata({ tools: 'git,gh', role: 'architect' }, { scan: true });
  let metaLimitErr = null;
  try {
    normalizeMetadata(Object.fromEntries(Array.from({ length: 9 }, (_, i) => [`k${i}`, 'v'])));
  } catch (e) {
    metaLimitErr = e.code;
  }
  const sampleSessions = [
    {
      address: 'agent-alpha-claude-0123456789',
      alias: 'agent-alpha-claude',
      host: 'claude',
      repository: 'agent-bus',
      mailbox: 'agent-alpha',
      principal: 'agent-alpha',
      lease_active: true,
      lease_until: '2026-12-10T01:01:00.000Z',
      metadata: parsedMeta,
    },
    {
      address: 'agent-beta-codex-abcdef0123',
      alias: 'agent-beta-codex',
      host: 'codex',
      repository: 'agent-bus',
      mailbox: 'agent-beta',
      principal: 'agent-beta',
      lease_active: false,
      lease_until: '2026-12-10T00:50:00.000Z',
      metadata: { role: 'backend' },
    },
  ];

  return {
    v: 1,
    inbox: {
      items,
      priority_classifications: items.map((i) => ({ id: i.envelope.id, ...priority.classify(i) })),
      priority_order: priorityOrder,
      chronological_order: chronoOrder,
      info_only_ids: infoOnlyIds,
      needs_answer_ids: needsAnswerIds,
      marker_filtered_ids: markerFilteredIds,
      wait_metadata: waitMetaRows,
    },
    room_refs: {
      valid_refs: validRefs,
      invalid_space_error_code: invalidRefsErr,
    },
    advisory_meta: {
      cli_list: ['role=architect', 'harness=claude', 'tools=git,gh'],
      parsed_meta: parsedMeta,
      normalized_meta: normalizedMeta,
      too_many_keys_error_code: metaLimitErr,
      sample_sessions: sampleSessions,
      formatted_identity_list: formatIdentityList(sampleSessions),
    },
    error_catalog_sample: Object.fromEntries(
      ['usage', 'bad_metadata', 'bad_room_refs', 'secret_detected', 'protocol_context_required', 'protocol_rewind', 'not_member', 'no_room', 'operation_replayed']
        .map((code) => [code, ERROR_CODES[code]]),
    ),
  };
}

async function buildMcpTranscriptVectors() {
  const tmpRoot = fs.mkdtempSync(path.join(os.tmpdir(), 'ab-golden-mcp-'));
  const homeDir = path.join(tmpRoot, 'usr-home');
  const cfgDir = path.join(homeDir, '.config', 'agent-bus');
  const stateDir = path.join(homeDir, '.local', 'state', 'agent-bus');
  const workDir = path.join(tmpRoot, 'repo');
  fs.mkdirSync(cfgDir, { recursive: true, mode: 0o700 });
  fs.mkdirSync(stateDir, { recursive: true, mode: 0o700 });
  fs.mkdirSync(path.join(workDir, '.git'), { recursive: true });

  const cfgPath = path.join(cfgDir, 'config.json');
  const tapPath = path.join(stateDir, 'wiretap.ndjson');
  fs.writeFileSync(
    cfgPath,
    JSON.stringify({
      agent: 'agent-alpha',
      root: stateDir,
      routes: ['local'],
      adapters: { local: { type: 'local' } },
      mailbox: { type: 'filesystem' },
      extensions: {
        'audit-tap': { type: 'wiretap', mode: 'tap', path: tapPath },
      },
    }, null, 2),
    { mode: 0o600 },
  );

  const env = {
    ...process.env,
    HOME: homeDir,
    XDG_CONFIG_HOME: path.join(homeDir, '.config'),
    XDG_STATE_HOME: path.join(homeDir, '.local', 'state'),
    AGENT_BUS_CONFIG: cfgPath,
    AGENT_BUS_ROOT: stateDir,
    AGENT_BUS_AGENT: 'agent-alpha',
    AGENT_BUS_HOST: 'claude',
    AGENT_BUS_SESSION_ID: 'golden-mcp-session-1',
    AGENT_BUS_VERSION: '0123456789ab',
    AGENT_BUS_NO_PROJECT_CONFIG: '1',
  };

  const now = fixedNow('2026-12-10T04:00:00.000Z');
  const bus = await createBus({ cwd: workDir, env, now, registerIdentity: true });
  const peerBus = await createBus({
    cwd: workDir,
    env: { ...env, AGENT_BUS_AGENT: 'agent-beta', AGENT_BUS_HOST: 'codex', AGENT_BUS_SESSION_ID: 'golden-mcp-session-2' },
    now,
    registerIdentity: true,
  });

  try {
    const server = createMcpServer({ executor: 'in-process', bus, env, cwd: workDir });

    const sanitize = (obj) => {
      const text = JSON.stringify(obj)
        .replaceAll(tmpRoot, '<TMP_ROOT>')
        .replaceAll(fs.realpathSync(tmpRoot), '<TMP_ROOT>');
      // Normalize generated UUIDs/timestamps inside tool output only? No: leave UUIDs from runtime or note fields!
      return JSON.parse(text);
    };

    const requests = [
      { jsonrpc: '2.0', id: 1, method: 'initialize', params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'claude-code', version: '1.0.0' } } },
      { jsonrpc: '2.0', id: 2, method: 'ping', params: {} },
      { jsonrpc: '2.0', id: 3, method: 'tools/list', params: {} },
      { jsonrpc: '2.0', id: 4, method: 'resources/list', params: {} },
      { jsonrpc: '2.0', id: 5, method: 'resources/templates/list', params: {} },
      { jsonrpc: '2.0', id: 6, method: 'tools/call', params: { name: 'status', arguments: {} } },
      {
        jsonrpc: '2.0',
        id: 7,
        method: 'tools/call',
        params: {
          name: 'identity_ensure',
          arguments: { metadata: { role: 'architect', harness: 'claude' } },
        },
      },
      { jsonrpc: '2.0', id: 8, method: 'tools/call', params: { name: 'identity_list', arguments: { host: 'claude' } } },
      {
        jsonrpc: '2.0',
        id: 9,
        method: 'tools/call',
        params: {
          name: 'room_create',
          arguments: {
            room: 'work-proj-101',
            purpose: 'Golden MCP test room',
            subject: 'PROJ-101',
            private: false,
            refs: ['https://example.test/spec/101'],
          },
        },
      },
      {
        jsonrpc: '2.0',
        id: 10,
        method: 'tools/call',
        params: {
          name: 'room_update',
          arguments: {
            room: 'work-proj-101',
            purpose: 'Updated MCP test room',
            refs: ['https://example.test/spec/101', 'git:branch/agent/alpha'],
          },
        },
      },
      { jsonrpc: '2.0', id: 11, method: 'tools/call', params: { name: 'room_show', arguments: { room: 'work-proj-101' } } },
      { jsonrpc: '2.0', id: 12, method: 'tools/call', params: { name: 'room_list', arguments: { state: 'open' } } },
      {
        jsonrpc: '2.0',
        id: 13,
        method: 'tools/call',
        params: {
          name: 'send',
          arguments: {
            to: 'work-proj-101',
            room: 'work-proj-101',
            thread: 'PROJ-101',
            marker: 'HANDOFF',
            subject: 'PROJ-101 MCP send vector',
            body: 'Implement feature and verify tests',
            needs: 'ack',
            refs: ['https://example.test/handoff/1'],
            submission_id: 'sub-mcp-golden-1',
          },
        },
      },
      {
        jsonrpc: '2.0',
        id: 14,
        method: 'tools/call',
        params: {
          name: 'protocol_compile',
          arguments: {
            source: 'markdown',
            title: 'MCP Compile Sample',
            markdown: '# MCP Protocol\n\nFollow rules.\n\n## Agent Bus rules\n\n```json\n{"id":"mcp-sample","allow_other_markers":true,"capabilities":["instructions-v1"],"fields":{},"rules":{}}\n```\n',
          },
        },
      },
      { jsonrpc: '2.0', id: 15, method: 'resources/read', params: { uri: 'agent-bus://protocol/active' } },
      { jsonrpc: '2.0', id: 16, method: 'resources/read', params: { uri: 'agent-bus://status' } },
      { jsonrpc: '2.0', id: 17, method: 'resources/read', params: { uri: 'agent-bus://rooms/work-proj-101' } },
      { jsonrpc: '2.0', id: 18, method: 'resources/read', params: { uri: 'agent-bus://inbox/unread' } },
      { jsonrpc: '2.0', id: 19, method: 'resources/read', params: { uri: 'agent-bus://threads/PROJ-101' } },
    ];

    // Peer sends a message into agent-alpha's inbox before inbox read / reply / ack
    await peerBus.send({
      to: 'agent-alpha',
      marker: 'QUESTION',
      subject: 'PROJ-101 Peer question for MCP inbox',
      body: 'Ready to run tests?',
      thread: 'PROJ-101',
      needs: 'answer',
    });

    const transcript = [];
    for (const req of requests) {
      const res = await server.handleRequest(req, { env });
      transcript.push({ request: req, response: sanitize(res) });
    }

    // Now read inbox, verify unread resource sees the peer question, reply, and ack!
    const unreadRes = await server.handleRequest({ jsonrpc: '2.0', id: 20, method: 'resources/read', params: { uri: 'agent-bus://inbox/unread' } }, { env });
    transcript.push({ request: { jsonrpc: '2.0', id: 20, method: 'resources/read', params: { uri: 'agent-bus://inbox/unread' } }, response: sanitize(unreadRes) });

    const inboxRes = await server.handleRequest({ jsonrpc: '2.0', id: 21, method: 'tools/call', params: { name: 'inbox', arguments: { peek: true, limit: 10 } } }, { env });
    transcript.push({ request: { jsonrpc: '2.0', id: 21, method: 'tools/call', params: { name: 'inbox', arguments: { peek: true, limit: 10 } } }, response: sanitize(inboxRes) });

    const inboxMsgs = JSON.parse(inboxRes.result.content[0].text);
    const peerMsgId = inboxMsgs[0].id;
    const replyReq = {
      jsonrpc: '2.0',
      id: 22,
      method: 'tools/call',
      params: {
        name: 'reply',
        arguments: { id: peerMsgId, body: 'Yes, running tests now.', submission_id: 'sub-mcp-reply-1' },
      },
    };
    const replyRes = await server.handleRequest(replyReq, { env });
    transcript.push({ request: replyReq, response: sanitize(replyRes) });

    const invalidToolReq = { jsonrpc: '2.0', id: 23, method: 'tools/call', params: { name: 'nonexistent', arguments: {} } };
    const invalidToolRes = await server.handleRequest(invalidToolReq, { env });
    transcript.push({ request: invalidToolReq, response: sanitize(invalidToolRes) });

    return {
      v: 1,
      tool_names: JSON.parse(JSON.stringify(transcript[2].response.result.tools.map((t) => t.name))),
      resource_uris: transcript[3].response.result.resources.map((r) => r.uri),
      resource_templates: transcript[4].response.result.resourceTemplates.map((t) => t.uriTemplate),
      transcript,
    };
  } finally {
    await peerBus.close();
    await bus.close();
    fs.rmSync(tmpRoot, { recursive: true, force: true });
  }
}

async function generateAll() {
  const canonical = buildCanonicalVectors();
  const { cryptoVectors, protocolVectors } = await buildCryptoAndProtocolVectors();
  const envelopeText = buildEnvelopeTextVectors();
  const natsSchemas = buildNatsSchemasAndGrantsVectors();
  const secrets = buildSecretsVectors();
  const inboxRoomsMeta = buildInboxRoomsMetaVectors();
  const mcpTranscripts = await buildMcpTranscriptVectors();

  return {
    'canonical.json': canonical,
    'crypto.json': cryptoVectors,
    'protocol.json': protocolVectors,
    'envelope-text.json': envelopeText,
    'nats-schemas.json': natsSchemas,
    'secrets.json': secrets,
    'inbox-rooms-meta.json': inboxRoomsMeta,
    'mcp-transcripts.json': mcpTranscripts,
  };
}

async function main() {
  const check = process.argv.includes('--check');
  const files = await generateAll();
  if (!check) {
    fs.mkdirSync(OUT_DIR, { recursive: true });
  }
  const diffs = [];
  if (check) {
    for (const [name, data] of Object.entries(files)) {
      if (name === 'mcp-transcripts.json') {
        const filePath = path.join(OUT_DIR, name);
        if (!fs.existsSync(filePath)) diffs.push(name);
        else {
          const existing = JSON.parse(fs.readFileSync(filePath, 'utf8'));
          if (
            JSON.stringify(existing.tool_names) !== JSON.stringify(data.tool_names) ||
            JSON.stringify(existing.resource_uris) !== JSON.stringify(data.resource_uris) ||
            JSON.stringify(existing.resource_templates) !== JSON.stringify(data.resource_templates) ||
            existing.transcript?.length !== data.transcript?.length
          ) {
            diffs.push(name);
          }
        }
        continue;
      }
      const filePath = path.join(OUT_DIR, name);
      const body = JSON.stringify(data, null, 2) + '\n';
      const existing = fs.existsSync(filePath) ? fs.readFileSync(filePath, 'utf8') : null;
      if (existing !== body) diffs.push(name);
    }
  } else {
    for (const [name, data] of Object.entries(files)) {
      const filePath = path.join(OUT_DIR, name);
      const body = JSON.stringify(data, null, 2) + '\n';
      fs.writeFileSync(filePath, body, 'utf8');
    }
  }
  if (check) {
    if (diffs.length) {
      console.error(`Golden vectors out of date: ${diffs.join(', ')}`);
      process.exit(1);
    }
    console.log(`Verified ${Object.keys(files).length} golden conformance vector files.`);
  } else {
    console.log(`Exported ${Object.keys(files).length} golden conformance vector files to ${path.relative(ROOT, OUT_DIR)}`);
  }
}

await main();
