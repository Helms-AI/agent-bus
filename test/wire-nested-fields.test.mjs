import assert from 'node:assert/strict';
import { test } from 'node:test';
import { ProtoWriter, decodeBackboneEvent, decodeEnvelope, frameV2 } from '../lib/wire-proto.mjs';

test('nested BackboneEvent decoders preserve known values across future fields', () => {
  const fixtureName = new ProtoWriter().writeString(1, 'fixture').finish();
  const nestedFixture = new ProtoWriter().writeMessage(1, fixtureName).finish();
  /** @type {Array<{field: number, kind: string, known: Buffer}>} */
  const variants = [
    { field: 10, known: nestedFixture, kind: 'post' },
    { field: 11, known: nestedFixture, kind: 'create_room' },
    { field: 12, known: fixtureName, kind: 'update_room' },
    { field: 13, known: fixtureName, kind: 'members' },
    { field: 14, known: fixtureName, kind: 'archive_room' },
    { field: 15, known: fixtureName, kind: 'protocol_barrier' },
    { field: 16, known: fixtureName, kind: 'binding' },
    { field: 17, known: fixtureName, kind: 'runtime' },
  ];
  const unknown = new ProtoWriter().writeFixed32(123, 0xff).finish();
  for (const { field, kind, known } of variants) {
    const complete = new ProtoWriter().writeMessage(field, known).finish();
    const forward = new ProtoWriter().writeMessage(field, Buffer.concat([known, unknown])).finish();
    const baseline = decodeBackboneEvent(complete);
    assert.equal(baseline.body?.kind, kind);
    assert.deepEqual(decodeBackboneEvent(frameV2(forward)), baseline);
  }
});

test('Envelope merges repeated protocol and session metadata while discarding unknown nested tags', () => {
  const firstProtocol = new ProtoWriter().writeString(1, 'fixture');
  firstProtocol.writeFixed32(99, 0xff);
  const secondProtocol = new ProtoWriter().writeUint64(2, 4n).writeString(3, 'revision');
  const firstAuth = new ProtoWriter().writeString(1, 'fixture-session').writeUint32(100, 1);
  const secondAuth = new ProtoWriter().writeBytes(2, Buffer.from([0, 1, 255]));
  const entry = new ProtoWriter().writeString(1, 'confirmed');
  const field = new ProtoWriter().writeBool(3, false, { explicit: true });
  entry.writeMessage(2, field.finish());
  entry.writeFixed64(100, 2n);
  const wire = new ProtoWriter()
    .writeMessage(17, firstProtocol.finish())
    .writeMessage(19, firstAuth.finish())
    .writeMessage(17, secondProtocol.finish())
    .writeMessage(18, entry.finish())
    .writeMessage(19, secondAuth.finish())
    .finish();
  const result = decodeEnvelope(wire);
  assert.deepEqual(result.protocol, { id: 'fixture', sequence: 4, revision: 'revision', digest: '' });
  assert.deepEqual(result.protocol_fields, { confirmed: false });
  assert.equal(result.session_auth?.id, 'fixture-session');
  assert.deepEqual(result.session_auth?.signature, Buffer.from([0, 1, 255]));
});
