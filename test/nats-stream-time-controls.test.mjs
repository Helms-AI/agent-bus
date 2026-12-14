import assert from 'node:assert/strict';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { connect, jetstream, jetstreamManager, StorageType } from '../lib/vendor/nats-sdk.mjs';
import { binary, startJetStreamServer } from './helpers/nats-server.mjs';

test('JetStream schedules a future delivery while retaining an independent message TTL',
  { skip: !binary, timeout: 12_000 }, async () => {
    const broker = await startJetStreamServer();
    try {
      const connection = await connect({ servers: broker.servers, timeout: 2_000 });
      try {
        const js = jetstream(connection);
        const manager = await jetstreamManager(connection);
        const stream = 'FIXTURE_TIME_CONTROLS';
        const due = 'fixture.time.delivery';
        const scheduleSubject = 'fixture.time.schedule';
        const expiring = 'fixture.time.expiring';
        await manager.streams.add({
          name: stream, subjects: ['fixture.time.>'], storage: StorageType.Memory,
          allow_msg_schedules: true, allow_msg_ttl: true, allow_direct: true,
        });
        await assert.rejects(js.publish(scheduleSubject, undefined, {
          schedule: { specification: { every: '750ms' }, target: due },
        }), /interval must be at least 1s/);
        await assert.rejects(js.publish(scheduleSubject, undefined, {
          schedule: { specification: { every: 'unrecognized' }, target: due },
        }), /unrecognized duration format/);
        await assert.rejects(js.publish(scheduleSubject, undefined, {
          cancelSchedule: { scheduleSubject },
        }), /must not equal the publish subject/);
        const willExpire = await js.publish(expiring, Buffer.from('short lived'), { ttl: '1s' });
        const permanent = await js.publish('fixture.time.permanent', Buffer.from('retained'));
        assert.equal((await manager.direct.getMessage(stream, { seq: willExpire.seq }))?.string(), 'short lived');

        const name = 'scheduled_recipient';
        await manager.consumers.add(stream, { durable_name: name, ack_policy: 'explicit', filter_subject: due });
        const consumer = await js.consumers.get(stream, name);
        const when = new Date(Date.now() + 1_800);
        await js.publish(scheduleSubject, Buffer.from('due work'), { schedule: { specification: when, target: due } });
        assert.equal(await manager.direct.getMessage(stream, { last_by_subj: due }), null);
        const delivery = await consumer.next({ expires: 5_000 });
        assert(delivery);
        assert.equal(delivery.subject, due);
        assert.equal(delivery.string(), 'due work');
        assert(delivery.time.getTime() >= when.getTime() - 1);
        assert.equal(await delivery.ackAck(), true);
        for (let attempt = 0; attempt < 20; attempt += 1) {
          if (await manager.direct.getMessage(stream, { seq: willExpire.seq }) === null) break;
          await delay(25);
        }
        assert.equal(await manager.direct.getMessage(stream, { seq: willExpire.seq }), null);
        assert.equal((await manager.direct.getMessage(stream, { seq: permanent.seq }))?.string(), 'retained');
      } finally {
        await connection.close();
      }
    } finally {
      await broker.stop();
    }
  });
