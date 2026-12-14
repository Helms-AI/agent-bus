import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { describe, it } from 'node:test';
import { setImmediate } from 'node:timers/promises';
import { BusError } from '../lib/errors.mjs';
import { TypeRegistry, createTypeRegistry } from '../lib/registry-table.mjs';
import { FileCasStore, readPrivateFile, writeExclusiveHardLink } from '../lib/cas-file.mjs';
import {
  canonicalBytes,
  generateEd25519Keypair,
  sha256Base64,
  sha256Hex,
  signDomain,
  verifyDomain,
} from '../lib/crypto.mjs';
import { LeaseCoordinator, createMemoryLeaseBackend } from '../lib/lease.mjs';
import {
  NatsConnectionPool,
  NatsKvClient,
  isKvConflict,
  listKvKeys,
  natsPoolKey,
  sharedNatsPool,
} from '../lib/kv-nats.mjs';
import { sleep } from '../lib/util.mjs';
import { fakeJetStream } from './helpers/fake-jetstream.mjs';
import { binary as natsBinary, startJetStreamServer } from './helpers/nats-server.mjs';

function makeTmpDir(prefix = 'agent-bus-prim-') {
  return fs.mkdtempSync(path.join(os.tmpdir(), prefix));
}

describe('TypeRegistry (lib/registry-table.mjs)', () => {
  it('creates an immutable fixed table immune to prototype pollution', () => {
    const reg = createTypeRegistry(
      'adapter',
      {
        local: (name) => ({ kind: 'local', name }),
        nats: (name) => ({ kind: 'nats', name }),
      },
      {
        configSchemas: {
          local: { pathKeys: ['root'] },
        },
        validate: (inst) => {
          if (!inst?.kind) throw new BusError('bad_adapter', 'missing kind');
          return inst;
        },
      },
    );

    assert.ok(reg instanceof TypeRegistry);
    assert.equal(reg.name, 'adapter');
    assert.equal(reg.size, 2);
    assert.deepEqual(reg.types(), ['local', 'nats']);
    assert.equal(reg.has('local'), true);
    assert.equal(reg.has('toString'), false);
    assert.equal(reg.has('constructor'), false);
    assert.equal(reg.has('valueOf'), false);
    assert.equal(reg.has('__proto__'), false);
    assert.equal(reg.get('toString'), undefined);
    assert.equal(reg.get('constructor'), undefined);
    assert.deepEqual(reg.getConfigSchema('local'), { pathKeys: ['root'] });
    assert.equal(reg.getConfigSchema('toString'), undefined);

    assert.throws(
      () => reg.create('toString'),
      (err) => err instanceof BusError && err.code === 'bad_config',
    );
    assert.throws(
      () => reg.create('constructor'),
      (err) => err instanceof BusError && err.code === 'bad_config',
    );

    const created = reg.create('local', 'dev');
    assert.deepEqual(created, { kind: 'local', name: 'dev' });

    const objView = reg.asObject();
    assert.ok(Object.isFrozen(objView));
    assert.deepEqual(Object.keys(objView), ['local', 'nats']);
    assert.equal(Object.isFrozen(reg), true);
  });

  it('rejects unsafe keys and non-function factories', () => {
    const badProto = JSON.parse('{"__proto__": null}');
    badProto.__proto__ = () => ({});
    assert.throws(
      () => createTypeRegistry('adapter', Object.defineProperty({}, '__proto__', { value: () => ({}), enumerable: true })),
      (err) => err instanceof BusError && err.code === 'bad_config',
    );
    assert.throws(
      () => createTypeRegistry('adapter', { constructor: () => ({}) }),
      (err) => err instanceof BusError && err.code === 'bad_config',
    );
    assert.throws(
      () => createTypeRegistry('adapter', { bad: 'not-a-fn' }),
      (err) => err instanceof BusError && err.code === 'bad_config',
    );
  });

  it('layers programmatic overlays via extend() without mutating parent', () => {
    const validated = [];
    const base = createTypeRegistry(
      'extension',
      {
        wiretap: (cfg) => ({ type: 'wiretap', cfg }),
      },
      {
        errorCode: 'bad_extension',
        configSchemas: { wiretap: { pathKeys: ['path'] } },
        validate: (inst, type) => {
          validated.push(type);
          if (!inst?.type) throw new BusError('bad_extension', 'invalid instance');
          return inst;
        },
      },
    );

    const child = base.extend(
      {
        webhook: (cfg) => ({ type: 'webhook', cfg }),
      },
      {
        configSchemas: { webhook: { required: ['url'] } },
      },
    );

    // Parent unchanged
    assert.deepEqual(base.types(), ['wiretap']);
    assert.equal(base.has('webhook'), false);
    assert.equal(base.getConfigSchema('webhook'), undefined);
    assert.throws(
      () => base.create('webhook'),
      (err) => err instanceof BusError && err.code === 'bad_extension',
    );

    // Child contains both and inherits parent validator + errorCode
    assert.deepEqual(child.types(), ['wiretap', 'webhook']);
    assert.deepEqual(child.getConfigSchema('wiretap'), { pathKeys: ['path'] });
    assert.deepEqual(child.getConfigSchema('webhook'), { required: ['url'] });
    assert.deepEqual(child.create('webhook', { url: 'https://example.invalid' }), {
      type: 'webhook',
      cfg: { url: 'https://example.invalid' },
    });
    assert.deepEqual(validated, ['webhook']);

    // Child validation still enforces parent contract
    const brokenChild = base.extend({ broken: () => ({}) });
    assert.throws(
      () => brokenChild.create('broken'),
      (err) => err instanceof BusError && err.code === 'bad_extension',
    );
  });
});

describe('FileCasStore & O_NOFOLLOW utilities (lib/cas-file.mjs)', () => {
  it('readPrivateFile enforces O_NOFOLLOW, regular-file, maxBytes, and owner-only permissions', () => {
    const dir = makeTmpDir();
    try {
      const target = path.join(dir, 'key.txt');
      fs.writeFileSync(target, 'hello-world', { mode: 0o600 });
      assert.equal(readPrivateFile(target, { requireOwnerOnly: true }), 'hello-world');
      assert.deepEqual(readPrivateFile(target, { encoding: null }), Buffer.from('hello-world'));

      // Symlink must be rejected by O_NOFOLLOW
      const link = path.join(dir, 'key-link.txt');
      fs.symlinkSync(target, link);
      assert.throws(
        () => readPrivateFile(link),
        (err) => err instanceof BusError && err.code === 'symlink_rejected',
      );

      // Directory rejected
      assert.throws(
        () => readPrivateFile(dir),
        (err) => err instanceof BusError && err.code === 'invalid_file',
      );

      // maxBytes enforced
      assert.throws(
        () => readPrivateFile(target, { maxBytes: 5 }),
        (err) => err instanceof BusError && err.code === 'file_too_large',
      );

      // Owner-only permissions enforced on POSIX
      if (process.platform !== 'win32') {
        fs.chmodSync(target, 0o644);
        assert.throws(
          () => readPrivateFile(target, { requireOwnerOnly: true }),
          (err) => err instanceof BusError && err.code === 'insecure_permissions',
        );
        // Without requireOwnerOnly it reads fine
        assert.equal(readPrivateFile(target, { requireOwnerOnly: false }), 'hello-world');
      }

      // ENOENT propagates cleanly
      assert.throws(
        () => readPrivateFile(path.join(dir, 'missing.txt')),
        (err) => err.code === 'ENOENT',
      );
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });

  it('writeExclusiveHardLink creates atomically once and cleans temp files', () => {
    const dir = makeTmpDir();
    try {
      const dest = path.join(dir, 'record.json');
      assert.equal(writeExclusiveHardLink(dest, '{"v":1}', { mode: 0o640 }), true);
      assert.equal(writeExclusiveHardLink(dest, '{"v":2}', { mode: 0o640 }), false);
      assert.equal(fs.readFileSync(dest, 'utf8'), '{"v":1}');
      assert.deepEqual(fs.readdirSync(dir), ['record.json']);
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });

  it('FileCasStore maintains 3-generation revisioned CAS and serializes concurrent mutations', async () => {
    const dir = makeTmpDir();
    try {
      const store = new FileCasStore({ dir, prefix: 'rec.', generations: 3, mode: 0o640 });
      assert.deepEqual(await store.read('counter'), { rev: 0, value: null });

      for (let i = 1; i <= 5; i++) {
        const res = await store.cas('counter', (cur) => ({ count: (cur?.count ?? 0) + 1 }));
        assert.equal(res.rev, i);
        assert.equal(res.changed, true);
        assert.deepEqual(res.value, { count: i });
      }

      // Only the newest 3 generations (revs 3, 4, 5) remain on disk
      const files = fs.readdirSync(path.join(dir, 'rec.counter')).sort();
      assert.deepEqual(files, ['0000000000000003.json', '0000000000000004.json', '0000000000000005.json']);

      // No-op mutator returning undefined skips write
      const skipped = await store.cas('counter', () => undefined);
      assert.deepEqual(skipped, { rev: 5, value: { count: 5 }, changed: false });

      // Stale compareAndSwap returns false
      assert.equal(await store.compareAndSwap('counter', 4, { count: 999 }), false);

      // Concurrent async mutators contend on hard links and retry without lost updates
      await Promise.all(
        Array.from({ length: 6 }, (_, idx) =>
          store.cas(
            'counter',
            async (cur) => {
              await sleep((idx % 3) * 5);
              return { count: (cur?.count ?? 0) + 1 };
            },
            { retries: 32 },
          ),
        ),
      );
      const finalRow = await store.read('counter');
      assert.deepEqual(finalRow, { rev: 11, value: { count: 11 } });

      // List and remove
      assert.deepEqual(await store.list(), ['counter']);
      await store.remove('counter');
      assert.deepEqual(await store.read('counter'), { rev: 0, value: null });
      assert.deepEqual(await store.list(), []);

      // Path traversal rejected
      await assert.rejects(
        () => store.read('../escape'),
        (err) => err instanceof BusError && err.code === 'cas_invalid_key',
      );
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });
});

describe('Crypto & Domain-Separated Ed25519 (lib/crypto.mjs)', () => {
  it('computes standard SHA-256 hex and base64 digests', () => {
    assert.equal(
      sha256Hex('abc'),
      'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad',
    );
    assert.equal(sha256Base64('abc'), 'ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=');
  });

  it('produces deterministic canonicalBytes and rejects non-JSON in strict mode', () => {
    const a = canonicalBytes({ z: 1, a: { d: true, c: [3, 2, 1] } });
    const b = canonicalBytes({ a: { c: [3, 2, 1], d: true }, z: 1 });
    assert.deepEqual(a, b);
    assert.equal(a.toString('utf8'), '{"a":{"c":[3,2,1],"d":true},"z":1}');

    assert.throws(
      () => canonicalBytes({ bad: undefined }),
      (err) => err instanceof BusError && err.code === 'invalid_canonical',
    );
    assert.throws(
      () => canonicalBytes({ bad: Number.NaN }),
      (err) => err instanceof BusError && err.code === 'invalid_canonical',
    );
    assert.throws(
      () => canonicalBytes({ bad: Number.POSITIVE_INFINITY }),
      (err) => err instanceof BusError && err.code === 'invalid_canonical',
    );

    const loose = canonicalBytes({ keep: 1, drop: undefined }, { strict: false });
    assert.equal(loose.toString('utf8'), '{"keep":1}');
  });

  it('generates Ed25519 keypairs and enforces domain separation and strictBase64', () => {
    const kp1 = generateEd25519Keypair();
    const kp2 = generateEd25519Keypair();
    assert.equal(kp1.publicHex.length, 64);
    assert.ok(kp1.publicPem.startsWith('-----BEGIN PUBLIC KEY-----'));
    assert.ok(kp1.publicDerBase64.length > 0);

    const payload = { b: 'two', a: 1 };
    const sigB64 = signDomain('agent-bus-test-v1', payload, kp1.privateKey);
    const sigHex = signDomain('agent-bus-test-v1', payload, kp1.privatePem, { encoding: 'hex' });
    const sigBuf = signDomain('agent-bus-test-v1', payload, kp1.privateKey, { encoding: 'buffer' });

    // Key-order independent verification across all public key formats
    const reordered = { a: 1, b: 'two' };
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigB64, kp1.publicKey, { strictBase64: true }), true);
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigB64, kp1.publicPem, { strictBase64: true }), true);
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigB64, kp1.publicHex, { strictBase64: true }), true);
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigB64, kp1.publicDerBase64, { strictBase64: true }), true);
    assert.equal(
      verifyDomain('agent-bus-test-v1', reordered, sigB64, Buffer.from(kp1.publicHex, 'hex'), { strictBase64: true }),
      true,
    );
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigHex, kp1.publicHex, { encoding: 'hex' }), true);
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigBuf, kp1.publicKey, { encoding: 'buffer' }), true);

    // Domain separation: wrong domain tag MUST fail
    assert.equal(verifyDomain('agent-bus-other-v1', reordered, sigB64, kp1.publicKey), false);
    // Wrong key MUST fail
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, sigB64, kp2.publicKey), false);
    // Tampered payload MUST fail
    assert.equal(verifyDomain('agent-bus-test-v1', { a: 2, b: 'two' }, sigB64, kp1.publicKey), false);

    // strictBase64 rejects non-canonical whitespace/padding variants
    const padded = `${sigB64}\n`;
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, padded, kp1.publicKey, { strictBase64: false }), true);
    assert.equal(verifyDomain('agent-bus-test-v1', reordered, padded, kp1.publicKey, { strictBase64: true }), false);

    // Raw binary payload signing with domain separation
    const raw = Buffer.from([1, 2, 3, 4]);
    const rawSig = signDomain('bin-v1', raw, kp1.privateKey);
    assert.equal(verifyDomain('bin-v1', raw, rawSig, kp1.publicKey), true);
    assert.equal(verifyDomain('bin-v2', raw, rawSig, kp1.publicKey), false);
  });
});

describe('LeaseCoordinator (lib/lease.mjs)', () => {
  it('acquires, heartbeats renewal, enforces mutual exclusion, and releases in finally', async (t) => {
    t.mock.timers.enable({ apis: ['setInterval', 'Date'], now: 1000 });
    const backend = createMemoryLeaseBackend();
    const coordinator = new LeaseCoordinator(backend, { ttlMs: 90, renewRatio: 1 / 3 });
    const output = await coordinator.withLease('job-1', 'worker-a', async ({ token, signal, renewNow }) => {
      assert.ok(token);
      assert.equal(signal.aborted, false);
      // Competing worker cannot steal active lease
      await assert.rejects(
        () => coordinator.withLease('job-1', 'worker-b', async () => 'stolen'),
        (err) => err instanceof BusError && err.code === 'lease_busy',
      );
      t.mock.timers.tick(10);
      assert.equal(await renewNow(), true);
      assert.equal(backend.inspect('job-1').expiresAt, 1100);
      // Advance through the original expiry, flushing the queued renewal at each heartbeat.
      for (const step of [20, 30, 30, 30]) {
        t.mock.timers.tick(step);
        await setImmediate();
        assert.equal(backend.inspect('job-1').expiresAt, Date.now() + 90);
      }
      assert.equal(signal.aborted, false);
      return 'done';
    });

    assert.equal(output, 'done');
    assert.equal(backend.inspect('job-1'), null);

    // Also releases cleanly when work throws
    await assert.rejects(
      () =>
        coordinator.withLease('job-1', 'worker-a', async () => {
          throw new Error('work failed');
        }),
      /work failed/,
    );
    assert.equal(backend.inspect('job-1'), null);
  });

  it('aborts signal immediately and fires onLost when renewal fails', async () => {
    const backend = createMemoryLeaseBackend();
    const lostEvents = [];
    const coordinator = new LeaseCoordinator(backend, {
      ttlMs: 60,
      renewRatio: 1 / 3,
      onLost: (info) => lostEvents.push(info),
    });

    let abortedOnLoss = false;
    let abortReasonCode = null;

    await assert.rejects(
      () =>
        coordinator.withLease('job-2', 'worker-a', async ({ signal }) => {
          // Force-evict the lease so the next heartbeat renewal fails
          backend.evict('job-2');
          await new Promise((resolve) => {
            if (signal.aborted) {
              abortedOnLoss = true;
              abortReasonCode = signal.reason?.code;
              resolve();
              return;
            }
            signal.addEventListener(
              'abort',
              () => {
                abortedOnLoss = true;
                abortReasonCode = signal.reason?.code;
                resolve();
              },
              { once: true },
            );
          });
          // Even if the callback ignores the error and returns normally, withLease must throw lease_lost
          return 'should-be-fenced';
        }),
      (err) => err instanceof BusError && err.code === 'lease_lost',
    );

    assert.equal(abortedOnLoss, true);
    assert.equal(abortReasonCode, 'lease_lost');
    assert.equal(lostEvents.length, 1);
    assert.equal(lostEvents[0].key, 'job-2');
    assert.equal(lostEvents[0].owner, 'worker-a');
    assert.equal(lostEvents[0].error.code, 'lease_lost');
  });

  it('allows takeover after expiry with a new fencing token and honors external AbortSignal', async () => {
    let now = 1000;
    const backend = createMemoryLeaseBackend({ clock: () => now });
    const t1 = await backend.acquire('slot', 'owner-1', 500);
    assert.equal(await backend.acquire('slot', 'owner-2', 500), null);
    now += 600;
    const t2 = await backend.acquire('slot', 'owner-2', 500);
    assert.ok(t2 && t2 !== t1);
    assert.equal(await backend.renew('slot', 'owner-1', t1, 500), false);
    assert.equal(await backend.release('slot', 'owner-2', t2), true);

    const coordinator = new LeaseCoordinator(backend, { ttlMs: 5000 });
    const ac = new AbortController();
    let seenAbort = false;
    await coordinator.withLease(
      'slot',
      'owner-3',
      async ({ signal }) => {
        ac.abort(new BusError('aborted', 'caller cancelled'));
        seenAbort = signal.aborted;
      },
      { signal: ac.signal },
    );
    assert.equal(seenAbort, true);
    assert.equal(backend.inspect('slot'), null);
  });
});

describe('NatsKvClient & NatsConnectionPool (lib/kv-nats.mjs)', () => {
  it('detects JetStream KV conflicts accurately', () => {
    assert.equal(isKvConflict({ code: 10071 }), true);
    assert.equal(isKvConflict({ code: '10164' }), true);
    assert.equal(isKvConflict({ api_error: { err_code: 10071 } }), true);
    assert.equal(isKvConflict({ cause: { api_error: { err_code: 10164 } } }), true);
    assert.equal(isKvConflict(new Error('wrong last sequence: 4')), true);
    assert.equal(isKvConflict(new Error('Wrong Last Revision')), true);
    assert.equal(isKvConflict(new Error('permission violation')), false);
    assert.equal(isKvConflict(null), false);
  });

  it('normalizes NATS pool keys without leaking secrets and multiplexes/isolates connections', async () => {
    const envA = { BUS_U: 'alice', BUS_P: 'super-sensitive-pass-12345' };
    const envB = { BUS_U: 'bob', BUS_P: 'another-sensitive-pass-67890' };
    const cfg1 = {
      servers: ['nats://127.0.0.1:4222', 'nats://127.0.0.1:4223'],
      namespace: 'ns1',
      user_env: 'BUS_U',
      password_env: 'BUS_P',
    };
    const cfg1Reordered = {
      servers: ['nats://127.0.0.1:4223', 'nats://127.0.0.1:4222'],
      namespace: 'ns1',
      user_env: 'BUS_U',
      password_env: 'BUS_P',
    };
    const key1 = natsPoolKey(cfg1, { env: envA });
    const key1b = natsPoolKey(cfg1Reordered, { env: envA });
    const keyBob = natsPoolKey(cfg1, { env: envB });
    const keyNs2 = natsPoolKey({ ...cfg1, namespace: 'ns2' }, { env: envA });

    assert.equal(key1, key1b);
    assert.notEqual(key1, keyBob);
    assert.notEqual(key1, keyNs2);
    assert.ok(!key1.includes('alice'));
    assert.ok(!key1.includes('super-sensitive'));
    assert.match(key1, /^[0-9a-f]{64}$/);
    assert.ok(sharedNatsPool instanceof NatsConnectionPool);

    let opens = 0;
    let closes = 0;
    const pool = new NatsConnectionPool({
      open: async () => {
        const id = ++opens;
        await sleep(10);
        let isClosed = false;
        return {
          id,
          nc: { isClosed: () => isClosed },
          js: {},
          jsm: {},
          kv: async () => ({}),
          close: async () => {
            if (!isClosed) {
              isClosed = true;
              closes += 1;
            }
          },
        };
      },
    });

    // Two concurrent acquires share one underlying connection
    const [h1, h2] = await Promise.all([pool.acquire(cfg1, { env: envA }), pool.acquire(cfg1Reordered, { env: envA })]);
    assert.equal(opens, 1);
    assert.equal(h1.conn, h2.conn);
    assert.equal(pool.size, 1);
    assert.equal(pool.refCount(h1.key), 2);

    // Isolated acquire opens its own connection outside the pool
    const iso = await pool.acquire(cfg1, { env: envA, isolated: true });
    assert.equal(opens, 2);
    assert.equal(iso.isolated, true);
    assert.equal(iso.key, null);
    assert.notEqual(iso.conn, h1.conn);
    assert.equal(pool.size, 1);
    await iso.release();
    assert.equal(closes, 1);

    // Releasing first shared handle keeps connection open; releasing second closes it
    await h1.release();
    assert.equal(closes, 1);
    assert.equal(pool.refCount(h1.key), 1);
    await pool.release(h2.key);
    assert.equal(closes, 2);
    assert.equal(pool.size, 0);

    // closeAll closes active pooled connections
    await pool.acquire(cfg1, { env: envA });
    await pool.acquire(cfg1, { env: envB });
    assert.equal(pool.size, 2);
    await pool.closeAll();
    assert.equal(pool.size, 0);
    assert.equal(closes, 4);
  });

  it('clears a failed shared open so the next acquire can recover', async () => {
    const config = { servers: ['nats://127.0.0.1:4222'], namespace: 'pool-test' };
    const opening = Promise.withResolvers();
    const unavailable = new Error('fixture broker unavailable');
    let opens = 0;
    let closes = 0;
    const recovered = { nc: { isClosed: () => false }, async close() { closes += 1; } };
    const pool = new NatsConnectionPool({
      async open() {
        opens += 1;
        if (opens === 1) return opening.promise;
        return recovered;
      },
    });
    const waiting = Promise.allSettled([pool.acquire(config), pool.acquire(config)]);
    assert.equal(pool.refCount(pool.keyFor(config)), 2);
    opening.reject(unavailable);
    assert.deepEqual(await waiting, [
      { status: 'rejected', reason: unavailable }, { status: 'rejected', reason: unavailable },
    ]);
    assert.equal(opens, 1);
    assert.equal(pool.size, 0);

    const current = await pool.acquire(config);
    assert.equal(current.conn, recovered);
    assert.equal(opens, 2);
    await current.close();
    assert.equal(closes, 1);
    assert.equal(pool.size, 0);
  });

  for (const operation of ['closeAll', 'release']) it(`closes a late NATS connection once when ${operation} races with opening`, async () => {
    const config = { servers: ['nats://127.0.0.1:4222'], namespace: 'pool-test' };
    const opening = Promise.withResolvers();
    let closeCalls = 0;
    const pool = new NatsConnectionPool({ open: () => opening.promise });
    const key = pool.keyFor(config);
    const owner = pool.acquire(config);
    const waiting = pool.acquire(config);
    const outcomes = Promise.allSettled([owner, waiting]);
    const shutdown = operation === 'closeAll'
      ? pool.closeAll()
      : Promise.all([pool.release(key), pool.release(key)]);
    assert.equal(pool.size, 0);
    opening.resolve({ nc: {}, async close() { closeCalls += 1; } });
    await shutdown;
    for (const outcome of await outcomes) {
      assert.equal(outcome.status, 'rejected');
      assert.equal(outcome.reason.code, 'pool_closed');
    }
    assert.equal(closeCalls, 1);
  });

  it('keeps late releases from an obsolete connection away from its replacement', async () => {
    const config = { servers: ['nats://127.0.0.1:4222'], namespace: 'pool-test' };
    let firstClosed = false;
    let firstCloseCalls = 0;
    let secondCloseCalls = 0;
    const first = { nc: { isClosed: () => firstClosed }, async close() { firstCloseCalls += 1; } };
    const second = { nc: { isClosed: () => false }, async close() { secondCloseCalls += 1; } };
    const pool = new NatsConnectionPool({ open: async () => firstClosed ? second : first });
    const old = await pool.acquire(config);
    assert.equal(old.conn, first);
    firstClosed = true;
    const current = await pool.acquire(config);
    assert.equal(current.conn, second);
    assert.equal(current.key, old.key);
    assert.equal(pool.refCount(current.key), 1);
    await old.release();
    assert.equal(firstCloseCalls, 0);
    assert.equal(secondCloseCalls, 0);
    assert.equal(pool.refCount(current.key), 1);
    await current.close();
    await current.release();
    await pool.release(current.key);
    assert.equal(secondCloseCalls, 1);
    assert.equal(pool.size, 0);
  });

  it('paginates listKvKeys and performs CAS & watch against fakeJetStream', async () => {
    const fake = fakeJetStream({ pageSize: 2 });
    const conn = await fake.open();
    const kv = await conn.kv('TEST_BUCKET', { create: true });
    const client = new NatsKvClient({ nc: conn.nc, kv, bucket: 'TEST_BUCKET' });

    for (let i = 1; i <= 5; i++) {
      await client.createJson(`items.k${i}`, { i });
    }
    await client.createJson('other.x', { ok: true });

    const all = await listKvKeys(conn.nc, 'TEST_BUCKET');
    assert.equal(all.length, 6);
    const itemsDot = await client.listKeys('items.');
    const itemsNoDot = await client.listKeys('items');
    assert.deepEqual(itemsDot, ['items.k1', 'items.k2', 'items.k3', 'items.k4', 'items.k5']);
    assert.deepEqual(itemsNoDot, itemsDot);

    const watched = [];
    const sub = await client.watch('items.', (e) => watched.push(e.key));
    const updated = await client.cas('items.k1', (cur) => ({ i: cur.i + 10 }));
    assert.deepEqual(updated.value, { i: 11 });
    await sleep(10);
    sub.close();
    assert.ok(watched.includes('items.k1'));
  });

  it('filters and deduplicates paginated stream metadata and surfaces listing errors', async () => {
    const pages = [
      { total: 6, state: { subjects: {
        '$KV.REVIEW.room.one': 1, '$KV.OTHER.room.one': 1, '$KV.REVIEW.roommate.two': 1,
      } } },
      { total: 6, state: { subjects: { '$KV.REVIEW.room.one': 1, '$KV.REVIEW.room.two': 1 } } },
      { total: 6, state: {} },
    ];
    const offsets = [];
    const connection = {
      async request(subject, data, options) {
        assert.equal(subject, '$JS.API.STREAM.INFO.KV_REVIEW');
        assert.deepEqual(options, { timeout: 250 });
        const request = JSON.parse(data.toString());
        assert.equal(request.subjects_filter, '$KV.REVIEW.room.>');
        offsets.push(request.offset);
        const page = pages.shift();
        assert.ok(page, 'unexpected extra listing page');
        return { json: () => page };
      },
    };
    assert.deepEqual(await listKvKeys(connection, 'REVIEW', 'room', { timeoutMs: 250 }), ['room.one', 'room.two']);
    assert.deepEqual(offsets, [0, 3, 5]);
    await assert.rejects(listKvKeys(null, 'REVIEW'), { code: 'bad_config' });
    await assert.rejects(listKvKeys(connection, 'REVIEW.OTHER'), { code: 'bad_config' });
    await assert.rejects(listKvKeys(connection, 'REVIEW', 42), { code: 'bad_config' });
    const refusal = { async request() { return { json: () => ({ error: { description: 'Read denied' } }) }; } };
    await assert.rejects(listKvKeys(refusal, 'REVIEW'), { code: 'kv_list', message: 'Read denied' });
    const noDetail = { async request() { return { json: () => ({ error: {} }) }; } };
    await assert.rejects(listKvKeys(noDetail, 'REVIEW'), { code: 'kv_list', message: 'Could not list keys in bucket "REVIEW"' });
  });

  it('retries ambiguous KV writes only when the observed revision changes', async () => {
    let row = { revision: 5, value: Buffer.from('{"count":5}'), operation: 'PUT' };
    const unavailable = new Error('write response lost');
    const attempted = [];
    const kv = {
      async get() { return row; },
      async update(key, bytes, revision) {
        attempted.push({ key, revision, count: JSON.parse(bytes.toString()).count });
        if (attempted.length === 1) {
          row = { revision: 6, value: Buffer.from('{"count":9}'), operation: 'PUT' };
          throw unavailable;
        }
        row = { revision: 7, value: bytes, operation: 'PUT' };
        return row.revision;
      },
    };
    const client = new NatsKvClient({ kv, bucket: 'TEST_BUCKET' });
    assert.deepEqual(await client.cas('counter', current => ({ count: current.count + 1 })), {
      changed: true, rev: 7, value: { count: 10 },
    });
    assert.deepEqual(attempted, [
      { key: 'counter', revision: 5, count: 6 },
      { key: 'counter', revision: 6, count: 10 },
    ]);
    assert.deepEqual(await client.cas('counter', () => undefined), {
      changed: false, rev: 7, value: { count: 10 },
    });
    assert.equal(attempted.length, 2);

    kv.update = async () => { throw unavailable; };
    await assert.rejects(client.cas('counter', () => ({ count: 20 })), error => error === unavailable);
    kv.update = async () => { throw new Error('wrong last sequence'); };
    await assert.rejects(client.cas('counter', () => ({ count: 20 }), { retries: 2 }), { code: 'kv_conflict' });
    await assert.rejects(client.cas('counter', null), { code: 'bad_config' });
    await assert.rejects(client.cas('counter', () => undefined, { retries: 0 }), { code: 'bad_config' });
  });

  it('bounds JSON payloads, respects tombstones, and falls back to purge-only buckets', async () => {
    const row = { revision: 3, value: Buffer.from('{"body":"too big"}'), operation: 'PUT' };
    const purged = [];
    const kv = {
      async get() { return row; },
      async purge(key) { purged.push(key); },
      async put() { assert.fail('oversize write reached bucket'); },
    };
    const client = new NatsKvClient({ bucket: 'TEST_BUCKET', kv, maxBytes: 12 });
    await assert.rejects(client.getJson('row'), { code: 'kv_too_large' });
    await assert.rejects(client.putJson('row', 'éééééé'), { code: 'kv_too_large' });
    for (const operation of ['DEL', 'PURGE']) {
      row.operation = operation;
      assert.deepEqual(await client.getJson('row'), { rev: 0, value: null });
    }
    await client.delete('row');
    await client.delete('old', { purge: true });
    assert.deepEqual(purged, ['row', 'old']);

    const readonly = new NatsKvClient({ bucket: 'TEST_BUCKET', kv: { get: kv.get } });
    await assert.rejects(readonly.delete('row'), { code: 'bad_config' });
    await assert.rejects(readonly.listKeys(), { code: 'bad_config' });
    await assert.rejects(readonly.watch('row', () => {}), { code: 'bad_config' });
  });

  it('keeps KV watch events ordered and reports callback faults without losing later changes', { timeout: 2000 }, async () => {
    const finish = Promise.withResolvers();
    const stopped = Promise.withResolvers();
    const consumerError = new Error('consumer could not apply first value');
    const faults = [];
    const events = [];
    let stopCalls = 0;
    const client = new NatsKvClient({
      bucket: 'TEST_BUCKET',
      kv: {
        async get() { return null; },
        async watch(options) {
          assert.deepEqual(options, { key: 'rooms.>', include: 'updates', ignoreDeletes: false });
          return {
            stop() { stopCalls += 1; stopped.resolve(); },
            async *[Symbol.asyncIterator]() {
              yield { key: 'rooms.one', value: Buffer.from('{"active":true}'), revision: 3, operation: 'PUT' };
              yield { key: 'rooms.one', value: Buffer.from('invalid JSON'), revision: 4, operation: 'PUT', isUpdate: true };
              yield { key: 'rooms.one', value: Buffer.from('{"active":true}'), revision: 5, operation: 'PURGE', isUpdate: true };
              await stopped.promise;
            },
          };
        },
      },
    });
    const subscription = await client.watch('rooms.', async event => {
      events.push(event);
      if (event.rev === 3) throw consumerError;
      if (event.rev === 5) finish.resolve();
    }, {
      include: 'updates',
      ignoreDeletes: false,
      onError(error) { faults.push(error); throw new Error('error observer also failed'); },
    });
    await finish.promise;
    await subscription.close();
    await subscription.close();
    assert.equal(stopCalls, 1);
    assert.deepEqual(faults, [consumerError]);
    assert.deepEqual(events.map(({ rev, operation, value, isUpdate }) => ({ rev, operation, value, isUpdate })), [
      { rev: 3, operation: 'PUT', value: { active: true }, isUpdate: false },
      { rev: 4, operation: 'PUT', value: null, isUpdate: true },
      { rev: 5, operation: 'PURGE', value: null, isUpdate: true },
    ]);
  });

  it('flushes subject-only subscriptions and maps their events without inventing a revision', async () => {
    const faults = [];
    const events = [];
    let callback;
    let flushes = 0;
    let unsubscribes = 0;
    const client = new NatsKvClient({
      bucket: 'TEST_BUCKET',
      kv: {
        async get() { return null; },
        async watch() { assert.fail('subject-only watcher used the KV consumer'); },
      },
      nc: {
        subscribe(subject, options) {
          assert.equal(subject, '$KV.TEST_BUCKET.rooms.>');
          callback = options.callback;
          return { unsubscribe() { unsubscribes += 1; } };
        },
        async flush() { flushes += 1; },
      },
    });
    const watcher = await client.watch('rooms', event => { events.push(event); }, {
      subjectOnly: true, onError: error => { faults.push(error); },
    });
    assert.equal(flushes, 1);
    const error = new Error('subscription unavailable');
    callback(error);
    callback(null, { subject: '$KV.TEST_BUCKET.rooms.one', data: Buffer.from('{"active":true}') });
    callback(null, { subject: '$KV.TEST_BUCKET.rooms.two', data: Buffer.from('invalid JSON') });
    watcher.close();
    assert.equal(unsubscribes, 1);
    assert.deepEqual(faults, [error]);
    assert.deepEqual(events, [
      { key: 'rooms.one', rev: null, operation: 'PUT', value: { active: true }, isUpdate: true },
      { key: 'rooms.two', rev: null, operation: 'PUT', value: null, isUpdate: true },
    ]);
  });

  it('integrates NatsConnectionPool and NatsKvClient against real nats-server JetStream', async (t) => {
    if (!natsBinary) {
      t.skip('AGENT_BUS_NATS_SERVER is not set');
      return;
    }
    const server = await startJetStreamServer();
    const pool = new NatsConnectionPool();
    try {
      const cfg = { servers: server.servers, namespace: 'primtest' };
      const [h1, h2] = await Promise.all([pool.acquire(cfg), pool.acquire(cfg)]);
      assert.equal(h1.nc, h2.nc);
      assert.equal(pool.size, 1);

      const isolated = await pool.acquire(cfg, { isolated: true });
      assert.notEqual(isolated.nc, h1.nc);
      await isolated.close();

      const bucket = 'AGENT_BUS_PRIM_TEST';
      const kv = await h1.kv(bucket, { create: true, history: 1 });
      const client = new NatsKvClient({ nc: h1.nc, js: h1.js, kv, bucket });

      // Missing key
      assert.deepEqual(await client.getJson('alpha.one'), { rev: 0, value: null });

      // createJson + conflict detection
      const rev1 = await client.createJson('alpha.one', { v: 1 });
      assert.ok(rev1 >= 1);
      await assert.rejects(() => client.createJson('alpha.one', { v: 2 }), (err) => isKvConflict(err));

      // updateJson + stale rev conflict
      const rev2 = await client.updateJson('alpha.one', { v: 2 }, rev1);
      assert.ok(rev2 > rev1);
      await assert.rejects(() => client.updateJson('alpha.one', { v: 3 }, rev1), (err) => isKvConflict(err));

      // putJson unconditional
      await client.putJson('alpha.two', { v: 20 });
      await client.putJson('beta.one', { v: 30 });

      // Real-time watch
      const events = [];
      const watcher = await client.watch('watch.', (evt) => events.push(evt));
      try {
        await client.putJson('watch.a', { step: 1 });
        // History depth one can discard the PUT before a slow watcher observes it.
        for (let i = 0; i < 160 && events.length < 1; i++) await sleep(25);
        assert.ok(events.some((e) => e.key === 'watch.a' && e.operation === 'PUT' && e.value?.step === 1));
        await client.delete('watch.a');
        for (let i = 0; i < 160 && events.length < 2; i++) await sleep(25);
        assert.ok(events.some((e) => e.key === 'watch.a' && e.operation === 'DEL'));
      } finally {
        await watcher.close();
      }

      // listKeys via $JS.API.STREAM.INFO.KV_<bucket>
      const alphaKeys = (await client.listKeys('alpha.')).sort();
      assert.deepEqual(alphaKeys, ['alpha.one', 'alpha.two']);
      const alphaNoDot = (await client.listKeys('alpha')).sort();
      assert.deepEqual(alphaNoDot, ['alpha.one', 'alpha.two']);

      // Concurrent CAS increments over real JetStream
      await Promise.all(
        Array.from({ length: 5 }, () =>
          client.cas('cas.counter', async (cur) => ({ n: (cur?.n ?? 0) + 1 }), { retries: 16 }),
        ),
      );
      const finalCounter = await client.getJson('cas.counter');
      assert.deepEqual(finalCounter.value, { n: 5 });

      // Delete and recreate via CAS
      await client.delete('cas.counter');
      assert.deepEqual(await client.getJson('cas.counter'), { rev: 0, value: null });
      const recreated = await client.cas('cas.counter', (cur) => ({ n: (cur?.n ?? 0) + 100 }));
      assert.deepEqual(recreated.value, { n: 100 });

      await h1.release();
      await h2.release();
      assert.equal(pool.size, 0);
    } finally {
      await pool.closeAll();
      await server.stop();
    }
  });
});
