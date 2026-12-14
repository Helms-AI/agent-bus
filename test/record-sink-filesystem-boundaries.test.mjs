import assert from 'node:assert/strict';
import { existsSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { createEnvelope } from '../lib/envelope.mjs';
import { claimedRecord, RecordSink } from '../lib/records.mjs';

test('filesystem record sink projects an interrupted claim without writing from read-only mode', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'agent-bus-record-inspection-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const writer = new RecordSink({ dir, owner: 'worker' });
  const reader = new RecordSink({ dir, readOnly: true });
  const envelope = createEnvelope({ id: 'inspection-fixture', from: 'worker', to: 'reader',
    marker: 'RECORD', subject: 'PROJ-42', body: 'fixture record' });
  assert.deepEqual(reader.target(envelope), { issue: 'PROJ-42', from: 'thread' });
  writer.write(envelope);
  const pending = writer.get(envelope.id)?.record;
  assert(pending);
  const claimed = claimedRecord(pending, 'worker', () => new Date());
  const intent = join(dir, '.transition.json');
  const journal = JSON.stringify({ from: 'pending', to: 'claimed', record: claimed });
  writeFileSync(intent, journal);

  assert.equal(reader.health().readOnly, true);
  assert.deepEqual(reader.list('pending'), []);
  assert.deepEqual(reader.list('claimed'), [claimed]);
  assert.deepEqual(reader.get(envelope.id), { state: 'claimed', record: claimed });
  assert.equal(reader.get('missing'), null);
  assert.deepEqual([...reader.unresolvedIds()], [envelope.id]);
  assert.throws(() => reader.claim(), { code: 'read_only' });
  await assert.rejects(reader.lockedAsync(() => reader.get(envelope.id)), { code: 'read_only' });
  assert.equal(readFileSync(intent, 'utf8'), journal);
  assert.equal(existsSync(join(dir, 'pending', envelope.id + '.json')), true);
  assert.equal(existsSync(join(dir, 'claimed', envelope.id + '.json')), false);

  await writer.lockedAsync(async () => {
    assert.equal(existsSync(intent), false);
    assert.equal(existsSync(join(dir, 'pending', envelope.id + '.json')), false);
    assert.equal(existsSync(join(dir, 'claimed', envelope.id + '.json')), true);
  });
  assert.deepEqual(reader.get(envelope.id), { state: 'claimed', record: claimed });
});

test('filesystem record sink emits completion once and sends terminal reasons through its scrubber', t => {
  const dir = mkdtempSync(join(tmpdir(), 'agent-bus-record-events-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  /** @type {Array<{type: string, actor: string | null, data: {reason?: string, permanent?: boolean}}>} */
  const events = [];
  const sink = new RecordSink({
    dir,
    owner: '',
    events: {
      /** @param {{type: string, actor: string | null, data: {reason?: string, permanent?: boolean}}} event */
      emit(event) { events.push(event); },
    },
    scrubber: {
      /** @param {{reason?: string}} data */
      redactDeep(data) {
        return data.reason === undefined ? data : { ...data, reason: 'fixture redacted' };
      },
    },
  });
  const envelope = createEnvelope({ id: 'events-fixture', from: 'worker', to: 'reader',
    marker: 'RECORD', subject: 'PROJ-42', body: 'fixture record' });
  sink.write(envelope);
  const first = sink.next();
  assert(first);
  assert.equal(sink.fail(envelope.id).status, 'pending');
  const retry = sink.next();
  assert(retry);
  assert.notEqual(retry.lease, first.lease);
  const finished = sink.skip(envelope.id);
  assert.equal(finished.reason, 'skipped');
  assert.deepEqual(sink.done(envelope.id), finished);
  assert.deepEqual(events.map(event => event.type),
    ['record.enqueued', 'record.claimed', 'record.failed', 'record.claimed', 'record.skipped']);
  assert(events.every(event => event.actor === null));
  assert.equal(events[2]?.data.reason, 'fixture redacted');
  assert.equal(events[2]?.data.permanent, false);
  assert.equal(events[4]?.data.reason, 'fixture redacted');
});
