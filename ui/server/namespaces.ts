import { namespaceMentions, type NamespaceMention } from './namespace-mentions.js';
import { HybridBusSource, type BusSource } from './bus-source.js';
import { loadProfilesFromFile, type UiConfig, type UiServerConfig } from './config.js';
import { BusBridgeFacade } from './facade.js';
import { scrubText } from './scrub.js';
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

export interface ReloadResult {
  readonly ok: boolean;
  readonly added: readonly string[];
  readonly removed: readonly string[];
  readonly error?: string;
}

type SourceFactory = (config: UiConfig) => BusSource;

// Use the bridge's request-specific view, never the unprojected session.
// Browser-local read markers are applied by the client to this metadata.
function summary(id: string, snapshot: UiSnapshot): NamespaceSummary {
  const { identity, busMode, namespace } = snapshot.status;
  const mentions = namespaceMentions(snapshot);
  return { id, namespace: namespace ?? null, busMode, connected: snapshot.connected, identity, mentions };
}

function sameConnectionConfig(a: UiConfig, b: UiConfig): boolean {
  return (
    a.profile === b.profile &&
    a.wiretapPath === b.wiretapPath &&
    (a.binding?.configPath ?? null) === (b.binding?.configPath ?? null) &&
    (a.binding?.root ?? null) === (b.binding?.root ?? null)
  );
}

/**
 * Manages the active set of namespace bridges. No HTTP request can create a
 * source or mutate the allowlist; only an explicit process-owner reload
 * (SIGHUP against AGENT_BUS_UI_PROFILES_FILE) can atomically validate and swap
 * the bridge map.
 */
export class NamespaceBridges {
  private bridges = new Map<string, BusBridgeFacade>();
  private configs = new Map<string, UiConfig>();
  private defaultId: string;
  private readonly baseConfig: UiServerConfig;
  private readonly create: SourceFactory;
  private started = false;
  private reloadChain: Promise<unknown> = Promise.resolve();

  constructor(config: UiServerConfig, create: SourceFactory = (connection) => new HybridBusSource(connection)) {
    this.baseConfig = config;
    this.create = create;
    this.defaultId = config.profile ?? 'default';
    for (const connection of config.connections) {
      const id = connection.profile ?? 'default';
      this.bridges.set(id, new BusBridgeFacade(connection, create(connection)));
      this.configs.set(id, connection);
    }
  }

  async start(): Promise<void> {
    this.started = true;
    await Promise.all([...this.bridges.values()].map((bridge) => bridge.start()));
  }

  async stop(): Promise<void> {
    this.started = false;
    await Promise.all([...this.bridges.values()].map((bridge) => bridge.stop()));
  }

  get(id: string = this.defaultId): BusBridgeFacade | undefined {
    return this.bridges.get(id);
  }

  directory(operator: OperatorAttribution | null): NamespaceDirectory {
    const namespaces = Array.from(this.bridges, ([id, bridge]) => summary(id, bridge.getSnapshot(operator)));
    return { defaultId: this.defaultId, namespaces };
  }

  /**
   * Validate a candidate profiles file, construct & start any newly added
   * bridges, atomically swap the active map, and gracefully drain removed
   * bridges. On any validation or startup error, the previous valid bridges
   * stay intact.
   */
  reloadFromFile(filePath: string): Promise<ReloadResult> {
    const run = this.reloadChain.then(() => this.performReloadFromFile(filePath));
    this.reloadChain = run.catch(() => undefined);
    return run;
  }

  private async performReloadFromFile(filePath: string): Promise<ReloadResult> {
    let candidate: UiServerConfig;
    try {
      candidate = loadProfilesFromFile(filePath, this.baseConfig);
    } catch (err: unknown) {
      return {
        ok: false,
        added: [],
        removed: [],
        error: scrubText(err instanceof Error ? err.message : String(err)),
      };
    }

    const nextBridges = new Map<string, BusBridgeFacade>();
    const nextConfigs = new Map<string, UiConfig>();
    const created: BusBridgeFacade[] = [];
    const reused = new Set<BusBridgeFacade>();

    try {
      for (const connection of candidate.connections) {
        const id = connection.profile ?? 'default';
        const prevBridge = this.bridges.get(id);
        const prevConfig = this.configs.get(id);
        if (prevBridge && prevConfig && sameConnectionConfig(prevConfig, connection)) {
          nextBridges.set(id, prevBridge);
          nextConfigs.set(id, prevConfig);
          reused.add(prevBridge);
        } else {
          const bridge = new BusBridgeFacade(connection, this.create(connection));
          nextBridges.set(id, bridge);
          nextConfigs.set(id, connection);
          created.push(bridge);
        }
      }

      if (this.started && created.length > 0) {
        await Promise.all(created.map((bridge) => bridge.start()));
      }
    } catch (err: unknown) {
      await Promise.allSettled(created.map((bridge) => bridge.stop()));
      return {
        ok: false,
        added: [],
        removed: [],
        error: scrubText(err instanceof Error ? err.message : String(err)),
      };
    }

    const added: string[] = [];
    for (const id of nextBridges.keys()) {
      if (!this.bridges.has(id)) added.push(id);
    }
    const removed: string[] = [];
    const stale: BusBridgeFacade[] = [];
    for (const [id, bridge] of this.bridges) {
      if (!nextBridges.has(id)) removed.push(id);
      if (!reused.has(bridge)) stale.push(bridge);
    }

    // Atomic reference swap.
    this.bridges = nextBridges;
    this.configs = nextConfigs;
    this.defaultId = candidate.profile ?? 'default';

    // Gracefully drain removed/replaced bridges after swap.
    if (stale.length > 0) {
      await Promise.allSettled(stale.map((bridge) => bridge.stop()));
    }

    return { ok: true, added, removed };
  }
}

/**
 * Registers a Unix SIGHUP listener that atomically reloads profiles from
 * profilesFile when configured. Returns a detach function for graceful shutdown.
 */
export function attachProfileReloadSignal(
  bridges: NamespaceBridges,
  profilesFile: string | null,
  onLog: (message: string) => void = (message) => console.warn(message),
): () => void {
  if (!profilesFile || process.platform === 'win32') {
    return () => undefined;
  }
  const onSighup = (): void => {
    void bridges.reloadFromFile(profilesFile).then((result) => {
      if (result.ok) {
        onLog(
          `Agent Bus Web UI reloaded profiles (+${result.added.length} / -${result.removed.length})`,
        );
      } else {
        onLog(
          `Agent Bus Web UI profile reload failed (keeping previous profiles): ${scrubText(result.error ?? 'unknown error')}`,
        );
      }
    });
  };
  process.on('SIGHUP', onSighup);
  return () => {
    process.off('SIGHUP', onSighup);
  };
}
