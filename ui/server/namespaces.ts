import { namespaceMentions, type NamespaceMention } from './namespace-mentions.js';
import { HybridBusSource, type BusSource } from './bus-source.js';
import type { UiConfig, UiServerConfig } from './config.js';
import { BusBridgeFacade } from './facade.js';
import type { OperatorAttribution, UiSnapshot } from './types.js';

export type { NamespaceMention } from './namespace-mentions.js';

export interface NamespaceSummary {
  readonly id: string;
  readonly namespace: string | null;
  readonly busMode: string;
  readonly connected: boolean;
  readonly identity: string | null;
  readonly mentions: readonly NamespaceMention[];
}

export interface NamespaceDirectory {
  readonly defaultId: string;
  readonly namespaces: readonly NamespaceSummary[];
}

type SourceFactory = (config: UiConfig) => BusSource;

// Use the bridge's request-specific view, never the unprojected session.
// Browser-local read markers are applied by the client to this metadata.
function summary(id: string, snapshot: UiSnapshot): NamespaceSummary {
  const { identity, busMode, namespace } = snapshot.status;
  const mentions = namespaceMentions(snapshot);
  return { id, namespace: namespace ?? null, busMode, connected: snapshot.connected, identity, mentions };
}

/** Fixed at startup. No request can create a source or change the selected
 * profile of an active MCP connection, CLI command, wiretap or SSE stream. */
export class NamespaceBridges {
  private readonly bridges = new Map<string, BusBridgeFacade>();
  private readonly defaultId: string;

  constructor(config: UiServerConfig, create: SourceFactory = connection => new HybridBusSource(connection)) {
    this.defaultId = config.profile ?? 'default';
    for (const connection of config.connections) {
      this.bridges.set(connection.profile ?? 'default', new BusBridgeFacade(connection, create(connection)));
    }
  }

  async start(): Promise<void> {
    await Promise.all([...this.bridges.values()].map(bridge => bridge.start()));
  }

  async stop(): Promise<void> {
    await Promise.all([...this.bridges.values()].map(bridge => bridge.stop()));
  }

  get(id: string = this.defaultId): BusBridgeFacade | undefined {
    return this.bridges.get(id);
  }

  directory(operator: OperatorAttribution | null): NamespaceDirectory {
    const namespaces = Array.from(this.bridges, ([id, bridge]) => summary(id, bridge.getSnapshot(operator)));
    return { defaultId: this.defaultId, namespaces };
  }
}
