import assert from 'node:assert/strict';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { setTimeout as delay } from 'node:timers/promises';
import { connect } from '../lib/vendor/nats-sdk.mjs';
import { binary, freePort, startBrokerOnConfig } from './helpers/nats-server.mjs';

/** @param {() => boolean} ready @param {string} failure @returns {Promise<void>} */
async function until(ready, failure) {
  for (let attempt = 0; attempt < 100; attempt += 1) {
    if (ready()) return;
    await delay(25);
  }
  assert.fail(failure);
}

test('NATS learns an advertised cluster peer and carries subscriptions over after losing the seed',
  { skip: !binary, timeout: 12_000 }, async () => {
    const root = mkdtempSync(join(tmpdir(), 'agent-bus-cluster-'));
    try {
      const firstClientPort = await freePort();
      const firstRoutePort = await freePort();
      const secondClientPort = await freePort();
      const secondRoutePort = await freePort();
      const firstFile = join(root, 'first.conf');
      const secondFile = join(root, 'second.conf');
      const cluster = { name: 'fixture-cluster', host: '127.0.0.1' };
      writeFileSync(firstFile, JSON.stringify({
        server_name: 'fixture-primary', host: '127.0.0.1', port: firstClientPort,
        cluster: { ...cluster, port: firstRoutePort },
      }));
      writeFileSync(secondFile, JSON.stringify({
        server_name: 'fixture-secondary', host: '127.0.0.1', port: secondClientPort,
        cluster: { ...cluster, port: secondRoutePort, routes: ['nats-route://127.0.0.1:' + firstRoutePort] },
      }));
      const first = await startBrokerOnConfig(firstFile);
      let firstStopped = false;
      try {
        const client = await connect({
          servers: ['nats://127.0.0.1:' + firstClientPort],
          timeout: 1_500, reconnectTimeWait: 20, reconnectJitter: 0,
        });
        try {
          const subject = 'fixture.cluster.request';
          const subscription = client.subscribe(subject, {
            callback(error, message) {
              assert.ifError(error);
              assert(message.respond(message.data));
            },
          });
          await client.flush();
          const second = await startBrokerOnConfig(secondFile);
          try {
            const listen = '127.0.0.1:' + secondClientPort;
            const peer = () => client.getServers().find(candidate => candidate.listen === listen);
            await until(() => Boolean(peer()), 'the seed did not advertise the cluster peer');
            assert.equal(peer()?.gossiped, true);
            assert(Object.isFrozen(peer()));
            const requester = await connect({ servers: ['nats://' + listen], timeout: 1_500 });
            try {
              assert.equal((await requester.request(subject, 'routed over cluster')).string(), 'routed over cluster');
              await first.stop();
              firstStopped = true;
              await until(() => client.getServer() === listen && Boolean(peer()?.didConnect),
                'the client did not reconnect to the discovered peer');
              await client.flush();
              assert.equal((await requester.request(subject, 'routed after failover')).string(), 'routed after failover');
              assert.equal(subscription.getReceived(), 2);
            } finally {
              await requester.close();
            }
          } finally {
            await second.stop();
          }
        } finally {
          await client.close();
        }
      } finally {
        if (!firstStopped) await first.stop();
      }
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
