#!/usr/bin/env node
import { loadConfig } from './config.js';
import { attachProfileReloadSignal, NamespaceBridges } from './namespaces.js';
import { createUiHttpServer } from './http.js';

async function main(): Promise<void> {
  const config = loadConfig();
  const bridges = new NamespaceBridges(config);
  const server = createUiHttpServer(config, bridges);

  await new Promise<void>((resolve, reject) => {
    server.once('error', reject);
    server.listen(config.port, config.host, () => {
      console.log(`Agent Bus Web UI listening on http://${config.host}:${config.port} (mode=${config.mode})`);
      resolve();
    });
  });

  const detachReload = attachProfileReloadSignal(bridges, config.profilesFile);

  const shutdown = async (): Promise<void> => {
    detachReload();
    const closed = new Promise<void>(resolve => server.close(() => resolve()));
    await bridges.stop();
    await closed;
    process.exit(0);
  };

  process.once('SIGTERM', () => {
    void shutdown();
  });
  process.once('SIGINT', () => {
    void shutdown();
  });

  await bridges.start();
}

main().catch((err: unknown) => {
  console.error(err instanceof Error ? err.message : String(err));
  process.exit(1);
});
