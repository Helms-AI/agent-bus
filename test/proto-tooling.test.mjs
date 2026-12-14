import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { generateTypesFromProtoDir, parseProto } from '../scripts/generate-ts-proto.mjs';

const schema = `syntax = "proto3";
package fixture.transport;
import public "types.proto";
import weak "annotations.proto";
option java_package = "fixture.\\"transport";
;
/**
 * Signed metadata.
 * leading stars are part of the input comment syntax.
 */
message Envelope {
  ;
  reserved 8 to 10;
  option deprecated = true;
  enum Code {
    option allow_alias = true;
    reserved 7;
    CODE_UNKNOWN = 0;
    CODE_ERROR = -1 [deprecated = true];
    CODE_READY = 0xA;
  }
  message Payload {
    optional bytes body = 1;
  }
  map<string, Payload> fields = 1;
  repeated uint64 timestamps = 2 [packed = true];
  Code code = 3;
  oneof result_kind {
    option (fixture.metadata) = 1;
    string text = 4;
    Payload payload = 5;
  }
}
// Final comment.
`;

test('protobuf parser preserves declared types, metadata, and variant fields', () => {
  const parsed = parseProto(schema, 'fixture.proto');
  assert.equal(parsed.syntax, 'proto3');
  assert.equal(parsed.packageName, 'fixture.transport');
  assert.deepEqual(parsed.imports, ['types.proto', 'annotations.proto']);
  const envelope = parsed.declarations[0];
  assert.ok(envelope && envelope.kind === 'message');
  assert.equal(envelope.name, 'Envelope');
  assert.match(envelope.comments.join('\n'), /Signed metadata/);
  assert.deepEqual(envelope.nestedEnums[0]?.values.map(({ number }) => number), [0, -1, 10]);
  assert.deepEqual(envelope.fields.map(({ name, kind }) => [name, kind]), [
    ['fields', 'map'], ['timestamps', 'field'], ['code', 'field'],
  ]);
  assert.equal(envelope.nestedMessages[0]?.fields[0]?.name, 'body');
  assert.deepEqual(envelope.oneofs[0]?.fields.map(({ name, number }) => [name, number]), [
    ['text', 4], ['payload', 5],
  ]);
});

test('protobuf diagnostics preserve the fixture name and describe malformed tokens', () => {
  const badInputs = [
    ['\n/* unfinished\n', /fixture\.proto:2: unterminated block comment/],
    ['syntax = "proto3', /fixture\.proto:1: unterminated string literal/],
    ['message Thing { string s = @; }', /fixture\.proto:1: unexpected character "@"/],
    ['message Thing { string s =', /fixture\.proto: expected number, got EOF/],
    ['message Thing { string s = one; }', /expected number, got ident\(one\) at line 1/],
    ['service Example {}', /fixture\.proto: unsupported top-level keyword "service"/],
  ];
  for (const entry of badInputs) {
    const [source, pattern] = entry;
    assert.equal(typeof source, 'string');
    assert.ok(pattern instanceof RegExp);
    assert.throws(() => parseProto(source, 'fixture.proto'), pattern);
  }
});

test('protobuf CLI writes checked declarations for a disposable source tree', (t) => {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-proto-tools-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  const proto = join(root, 'proto');
  mkdirSync(proto);
  writeFileSync(join(proto, 'z.proto'), schema);
  writeFileSync(join(proto, 'a.proto'), 'message Small { repeated bytes value = 1; }\n');
  writeFileSync(join(proto, 'README'), 'This is not a protobuf source.\n');
  const generated = generateTypesFromProtoDir(proto);
  assert.ok(generated.indexOf('interface Small') < generated.indexOf('interface Envelope'));
  assert.match(generated, /export enum Envelope_Code/);
  assert.match(generated, /CODE_ERROR = -1/);
  assert.match(generated, /body\?: Uint8Array/);
  assert.match(generated, /timestamps: Int64Like\[\]/);
  assert.match(generated, /result_kind\?: EnvelopeResultKind/);
  assert.doesNotMatch(generated, /README/);

  const script = fileURLToPath(new URL('../scripts/generate-ts-proto.mjs', import.meta.url));
  const out = join(root, 'nested', 'generated.d.ts');
  const run = (...args) => spawnSync(process.execPath, [script, '--proto-dir', proto, '--out', out, ...args], {
    cwd: root, encoding: 'utf8',
  });
  const missing = run('--check');
  assert.equal(missing.status, 1);
  assert.match(missing.stderr, /is out of date/);
  assert.equal(run().status, 0);
  assert.equal(readFileSync(out, 'utf8'), generated);
  assert.equal(run('--check').status, 0);
  writeFileSync(join(proto, 'a.proto'), 'message Small { bytes value = 1; }\n');
  const stale = run('--check');
  assert.equal(stale.status, 1);
  assert.match(stale.stderr, /out of date/);
  assert.equal(readFileSync(out, 'utf8'), generated);
});
