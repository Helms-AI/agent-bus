import assert from 'node:assert/strict';
import { test } from 'node:test';
import {
  checkRecordSink,
  RECORD_SINK_METHODS,
  RECORD_SINK_OPTIONAL_METHODS,
  RecordSinkBase,
} from '../lib/record-sink-base.mjs';

test('record-sink placeholder operations fail before an incomplete adapter could acknowledge work', async () => {
  class IncompleteRecordSink extends RecordSinkBase {}
  const sink = new IncompleteRecordSink();
  const missing = RECORD_SINK_METHODS.join(', ');
  assert.throws(() => checkRecordSink(sink), {
    code: 'bad_store',
    message: `IncompleteRecordSink does not implement ${missing}`,
  });
  for (const name of RECORD_SINK_METHODS) {
    /** @type {unknown} */
    const operation = Reflect.get(sink, name);
    assert(typeof operation === 'function', `${name} is a required record sink operation`);
    await assert.rejects(async () => { await Reflect.apply(operation, sink, []); }, {
      code: 'bad_store',
      message: `IncompleteRecordSink does not implement ${name}`,
    });
  }
  assert.deepEqual(await sink.health(), { ok: true });
  assert.equal(await sink.close(), undefined);
});

test('record-sink contract permits optional capability omission while rejecting invalid registration', () => {
  const sink = Object.fromEntries(RECORD_SINK_METHODS.map(name => [name, () => undefined]));
  assert.equal(checkRecordSink(sink), sink);
  assert.throws(() => checkRecordSink(sink, { requireSubclass: true }), {
    code: 'bad_store', message: 'Object does not extend RecordSinkBase',
  });
  assert.throws(() => checkRecordSink(Object.create(null)), {
    code: 'bad_store', message: /^record sink does not implement target,/,
  });
  for (const name of RECORD_SINK_OPTIONAL_METHODS) {
    sink[name] = undefined;
    assert.equal(checkRecordSink(sink), sink);
    sink[name] = null;
    assert.throws(() => checkRecordSink(sink), {
      code: 'bad_store',
      message: `Object has non-function optional members: ${name}`,
    });
    sink[name] = () => undefined;
  }
  assert.equal(checkRecordSink(sink), sink);
  assert.throws(() => checkRecordSink(null), {
    code: 'bad_store', message: 'record sink must be an object',
  });
});
