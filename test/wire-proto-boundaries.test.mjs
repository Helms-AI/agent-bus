import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  ProtoReader,
  ProtoWriter,
  WIRE_TYPE,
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
  needsFromString,
  roomStateFromString,
  verifyFrame,
  wireCodecKindFromString,
} from '../lib/wire-proto.mjs';

test('protobuf scalar validation rejects values that would corrupt the wire representation', () => {
  const writer = new ProtoWriter(1);
  for (const operation of [
    () => writer.writeTag(0, WIRE_TYPE.VARINT),
    () => writer.writeUint32(1, -1),
    () => writer.writeInt32(1, 2 ** 31),
    () => writer.writeUint64(1, 2n ** 64n),
    () => writer.writeInt64(1, -(2n ** 63n) - 1n),
    () => writer.writeDouble(1, '1.5'),
    () => writer.writeFixed64(1, -1n),
    () => writer.writeFixed32(1, 2 ** 32),
    () => writer.writeString(1, 7),
    () => writer.writeBytes(1, {}),
  ]) {
    assert.throws(operation, /field|bytes/);
    assert.equal(writer.finish().length, 0);
  }
  assert.throws(() => writer.writeUint64(1, false), /bigint|integer/i);
  writer.writeInt32(1, 0).writeInt64(1, 0n).writeFixed64(1, 0n).writeFixed32(1, 0);
  writer.writeString(1, '').writeBytes(1, Buffer.alloc(0));
  writer.writePackedVarints(1, []).writePackedDoubles(1, []);
  assert.equal(writer.finish().length, 0);

  writer.writePackedVarints(1, [0, 128, -1]);
  writer.writeFixed32(2, 0xfedcba98);
  writer.writeFixed64(3, 0xffffffffffffffffn);
  const reader = new ProtoReader(writer.finish());
  assert.deepEqual(reader.readTag(), { fieldNumber: 1, wireType: WIRE_TYPE.LEN });
  assert.deepEqual(reader.readPacked(item => item.readInt64()), [0n, 128n, -1n]);
  assert.deepEqual(reader.readTag(), { fieldNumber: 2, wireType: WIRE_TYPE.FIXED32 });
  assert.equal(reader.readFixed32(), 0xfedcba98);
  assert.deepEqual(reader.readTag(), { fieldNumber: 3, wireType: WIRE_TYPE.FIXED64 });
  assert.equal(reader.readFixed64(), 0xffffffffffffffffn);
  assert(reader.eof());
});

test('protobuf rejects malformed tags, lengths and bounded reads', () => {
  assert.throws(() => new ProtoReader(Buffer.from([0x80])).readTag(), /truncated.*varint/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(10, 0x80)).readTag(), /overflow/);
  assert.throws(() => new ProtoReader(Buffer.from([0])).readTag(), /field number/);
  assert.throws(() => new ProtoReader(Buffer.from([0x0b])).readTag(), /wire type/);
  assert.throws(() => new ProtoReader(Buffer.from([2, 1])).readBytes(), /truncated length/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(7)).readDouble(), /truncated.*double/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(7)).readFixed64(), /truncated.*fixed64/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(3)).readFixed32(), /truncated.*fixed32/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(1), 0, 1, 128).subReader(), /max depth/);
  assert.throws(() => new ProtoReader(Buffer.alloc(3)).skipField(WIRE_TYPE.FIXED32), /truncated fixed32/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(7)).skipField(WIRE_TYPE.FIXED64), /truncated fixed64/i);
  assert.throws(() => new ProtoReader(Buffer.alloc(0)).skipField(7), /unsupported wire type/);
});

test('FieldValue retains typed values, explicit defaults and last oneof occurrence', () => {
  const str = { value: { kind: 'string_value', string_value: '' } };
  const int = { value: { kind: 'int_value', int_value: 2n ** 53n } };
  const bool = { value: { kind: 'bool_value', bool_value: false } };
  for (const [source, expected] of [
    [str, str], [int, int], [bool, bool],
    [str.value, str], [int.value, int], [bool.value, bool],
    [null, {}], [{}, {}],
  ]) {
    assert.deepEqual(decodeFieldValue(encodeFieldValue(source)), expected);
  }
  const unknownFixed = new ProtoWriter().writeFixed64(9, 1n).writeFixed32(10, 1).finish();
  assert.deepEqual(decodeFieldValue(Buffer.concat([encodeFieldValue(str), unknownFixed, encodeFieldValue(bool)])), bool);
  assert.throws(() => encodeFieldValue({ value: { kind: 'unknown' } }), /oneof kind/);
  assert.throws(() => encodeFieldValue(1.5), /Unsupported FieldValue/);
  assert.throws(() => decodeFieldValue(Buffer.from([0x08, 0])), /FieldValue.string_value/);
});

test('framed decoders keep unknown fields opaque and verification rejects malformed metadata', () => {
  const unknown = new ProtoWriter().writeFixed32(33, 22).finish();
  assert.deepEqual(decodeEnvelope(unknown), decodeEnvelope(Buffer.alloc(0)));
  assert.deepEqual(decodeBackboneEvent(unknown), decodeBackboneEvent(Buffer.alloc(0)));
  assert.deepEqual(decodeSignedFrame(unknown), decodeSignedFrame(Buffer.alloc(0)));
  assert.deepEqual(decodeSealedFrame(unknown), decodeSealedFrame(Buffer.alloc(0)));
  for (const encode of [encodeEnvelope, encodeBackboneEvent, encodeSignedFrame, encodeSealedFrame]) {
    assert.throws(() => encode(null), /must be an object/);
  }
  for (const mapping of [needsFromString, roomStateFromString, wireCodecKindFromString]) {
    assert.throws(() => mapping(null), /Invalid.*value/);
  }
  assert.throws(() => verifyFrame(null), /must be a Buffer/);
  assert.throws(() => verifyFrame({ domain: '' }), /missing domain/);
  assert.throws(() => verifyFrame({ domain: 'fixture' }, { expectedDomain: '' }), /non-empty string/);
  assert.throws(() => verifyFrame({ domain: 'fixture', signature: Buffer.alloc(32) }), /signature length/);
});
