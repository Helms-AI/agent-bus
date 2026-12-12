#!/usr/bin/env node
import { loadConfig } from './config.js';
import { HybridBusSource } from './bus-source.js';
import { BusBridgeFacade } from './facade.js';
import { createUiHttpServer } from './http.js';

async function main(): Promise<void> {
  const config = loadConfig();
  const source = new HybridBusSource(config);
  const facade = new BusBridgeFacade(config, source);
  const server = createUiHttpServer(config, facade);

  await new Promise<void>((resolve, reject) => {
    server.once('error', reject);
    server.listen(config.port, config.host, () => {
      console.log(`Agent Bus Web UI listening on http://${config.host}:${config.port} (mode=${config.mode})`);
      resolve();
    });
  });

  const shutdown = async (): Promise<void> => {
    const closed = new Promise<void>(resolve => server.close(() => resolve()));
    await facade.stop();
    await closed;
    process.exit(0);
  };

  process.once('SIGTERM', () => {
    void shutdown();
  });
  process.once('SIGINT', () => {
    void shutdown();
  });

  await facade.start();
}

main().catch((err: unknown) => {
  console.error(err instanceof Error ? err.message : String(err));
  process.exit(1);
});
