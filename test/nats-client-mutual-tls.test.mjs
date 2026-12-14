import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { openNats } from '../lib/nats-client.mjs';
import { connect } from '../lib/vendor/nats-sdk.mjs';
import { binary, freePort, startBrokerOnConfig } from './helpers/nats-server.mjs';

test('NATS requires a trusted client certificate in both standard and handshake-first TLS',
  { skip: !binary, timeout: 12_000 }, async () => {
    const root = mkdtempSync(join(tmpdir(), 'agent-bus-mutual-tls-'));
    try {
      const certs = join(root, 'certs');
      const generator = fileURLToPath(new URL('../deploy/nats/make-certs.sh', import.meta.url));
      execFileSync(generator, [certs, '127.0.0.1'], { stdio: 'pipe' });
      const caFile = join(certs, 'ca.pem');
      const certFile = join(certs, 'client.pem');
      const keyFile = join(certs, 'client.key');
      const request = join(certs, 'client.csr');
      const extensions = join(certs, 'client.ext');
      const authority = join(certs, 'ca.key');
      execFileSync('openssl', ['ecparam', '-name', 'prime256v1', '-genkey', '-noout', '-out', keyFile]);
      execFileSync('openssl', ['req', '-new', '-key', keyFile, '-subj', '/CN=fixture-client', '-out', request]);
      writeFileSync(extensions, 'basicConstraints=CA:FALSE\nextendedKeyUsage=clientAuth\n');
      execFileSync('openssl', [
        'x509', '-req', '-in', request, '-CA', caFile, '-CAkey', authority,
        '-CAcreateserial', '-days', '1', '-sha256', '-extfile', extensions, '-out', certFile,
      ], { stdio: 'pipe' });

      for (const handshakeFirst of [false, true]) {
        const port = await freePort();
        const file = join(root, `broker-${port}.conf`);
        writeFileSync(file, JSON.stringify({
          host: '127.0.0.1', port,
          tls: {
            cert_file: join(certs, 'server.pem'), key_file: join(certs, 'server.key'),
            ca_file: caFile, verify: true, handshake_first: handshakeFirst,
          },
        }), { mode: 0o600 });
        const broker = await startBrokerOnConfig(file);
        try {
          const servers = ['tls://127.0.0.1:' + port];
          await assert.rejects(connect({
            servers, timeout: 1_000, tls: { caFile, handshakeFirst },
          }), /certificate|connection closed|disconnect|ECONNRESET/i);
          const standard = handshakeFirst ? null : await openNats({
            servers, timeout_ms: 1_500, tls: { ca_file: caFile, cert_file: certFile, key_file: keyFile },
          });
          const client = standard?.nc ?? await connect({
            servers, timeout: 1_500, tls: { caFile, certFile, keyFile, handshakeFirst },
          });
          try {
            await client.flush();
            assert.equal(client.isClosed(), false);
            assert.equal(client.getServer(), new URL(servers[0]).host);
          } finally {
            await client.close();
          }
        } finally {
          await broker.stop();
        }
      }
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  });
