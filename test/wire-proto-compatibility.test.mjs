import assert from 'node:assert/strict';
import { generateKeyPairSync } from 'node:crypto';
import { test } from 'node:test';
import {
  decodeBackboneEvent,
  encodeBackboneEvent,
  encodeSignedFrame,
  signFrame,
  verifyFrame,
} from '../lib/wire-proto.mjs';

test('SignedFrame verifies the same payload across supported Ed25519 key representations', () => {
  const { privateKey, publicKey } = generateKeyPairSync('ed25519');
  const privateDer = privateKey.export({ format: 'der', type: 'pkcs8' });
  const publicDer = publicKey.export({ format: 'der', type: 'spki' });
  const publicRaw = Buffer.from(publicKey.export({ format: 'jwk' }).x, 'base64url');
  const domain = 'agent-bus.fixture';
  const payload = new Uint8Array([0, 1, 255]);
  const variants = [
    { privateKey, publicKey },
    { privateKey: privateDer, publicKey: publicDer },
    { privateKey: privateDer.toString('base64'), publicKey: publicDer.toString('base64') },
    {
      privateKey: Buffer.from(privateKey.export({ format: 'pem', type: 'pkcs8' })),
      publicKey: Buffer.from(publicKey.export({ format: 'pem', type: 'spki' })),
    },
    { privateKey, publicKey: publicRaw.toString('hex') },
    { privateKey, publicKey: publicRaw },
  ];
  const expected = signFrame({ privateKey, domain, payload, keyId: 'fixture' });
  for (const variant of variants) {
    const signed = signFrame({ privateKey: variant.privateKey, domain, payload, key_id: 'fixture' });
    assert.deepEqual(signed, expected);
    assert.deepEqual(verifyFrame(encodeSignedFrame(signed), {
      expectedDomain: domain, publicKey: variant.publicKey,
    }), expected);
  }
  assert.throws(() => signFrame({ privateKey, domain: '', payload }), /non-empty string/);
  assert.throws(() => signFrame({ privateKey: publicKey, domain, payload }), /Expected an Ed25519 private key/);
  assert.throws(() => signFrame({ domain, payload }), /Unsupported Ed25519 private key format/);
  assert.throws(() => verifyFrame(expected, { publicKey: privateKey }), /Expected an Ed25519 public key/);
  assert.throws(() => verifyFrame(expected), /Unsupported Ed25519 public key format/);
});

test('BackboneEvent merges repeated same-kind messages and replaces a different oneof body', () => {
  const first = encodeBackboneEvent({ runtime: { id: 'fixture', event_type: 'opened' } });
  const second = encodeBackboneEvent({ body: { kind: 'runtime', value: { actor: 'operator' } } });
  const merged = decodeBackboneEvent(Buffer.concat([first, second]));
  assert.equal(merged.body?.kind, 'runtime');
  assert.deepEqual(merged.body?.runtime, {
    id: 'fixture', event_type: 'opened', actor: 'operator', tier: '', data_json: '',
  });
  const changedKind = encodeBackboneEvent({ archive_room: { room: 'room' } });
  assert.deepEqual(decodeBackboneEvent(Buffer.concat([first, second, changedKind])), decodeBackboneEvent(changedKind));
  assert.throws(() => encodeBackboneEvent({ body: { kind: 'unsupported' } }), /Unknown BackboneEvent body kind/);
});
