import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import test from 'node:test';
import { DEFAULTS } from '../lib/config.mjs';
import { ensureIdentity } from '../lib/identity.mjs';

test('shared claim heartbeat retains a live claim and reports a transferred one', async (t) => {
  const root = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-heartbeat-'));
  t.after(() => fs.rmSync(root, { recursive: true, force: true }));
  const directory = path.join(root, 'directory');
  fs.mkdirSync(directory);
  t.mock.timers.enable({ apis: ['setInterval'] });
  let clock = Date.UTC(2026, 5, 1);
  const events = [];
  const opts = {
    config: {
      ...structuredClone(DEFAULTS), root, agent: 'owner',
      identity: { directory, collision_policy: 'shared' },
    },
    cwd: root, host: 'codex', session: 'anchor',
    env: { HOME: root, AGENT_BUS_CONNECTION_ID: 'heartbeat-fixture' },
    now: () => clock, events: { emit: (event) => events.push(event) },
  };
  const anchor = await ensureIdentity(opts);
  const peer = await ensureIdentity({ ...opts, session: 'peer', join: anchor.address });
  assert.equal(peer.mailbox, anchor.mailbox);

  const first = [{ envelope: { id: 'heartbeat-live' } }];
  await anchor.withAckClaims(first, (messages, signal) => {
    assert.deepEqual(messages, first);
    assert.equal(signal.aborted, false);
    clock += 40_000;
    t.mock.timers.tick(40_000);
  });
  assert.equal(await anchor.handled('heartbeat-live'), true);

  const second = [{ envelope: { id: 'heartbeat-transfer' } }];
  let lostSignal;
  await assert.rejects(anchor.withAckClaims(second, async (messages, signal) => {
    assert.deepEqual(messages, second);
    lostSignal = signal;
    clock += 120_001;
    await peer.withAckClaims(second, (messages) => {
      assert.deepEqual(messages, second);
    });
    t.mock.timers.tick(40_000);
  }), { code: 'claim_lost' });
  assert.equal(lostSignal.aborted, true);
  assert.ok(events.some((event) => event.type === 'identity.ack_claim_lost' &&
    event.data.message_ids.includes('heartbeat-transfer')));
  assert.equal(await peer.handled('heartbeat-transfer'), true);
});
