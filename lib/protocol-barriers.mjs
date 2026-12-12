import { natsFenceTarget, protocolBarrier } from './adapters/nats.mjs';
import { BusError } from './errors.mjs';

/** @import { BarrierConfig, BarrierEnv, BarrierIdentity, FenceTarget, ProtocolBarrierStage } from './adapters/nats.mjs' */
/**
 * @typedef {(stage: ProtocolBarrierStage) => Promise<unknown>} InstallBarrier
 * @typedef {{name?: string, paths?: {namespace: string}, capabilities?: () => {protocol_fence?: boolean}, protocolBarrierTarget?: () => FenceTarget, installProtocolBarrier?: InstallBarrier}} BarrierProvider
 * @typedef {{target: FenceTarget | undefined, install: InstallBarrier}} BarrierBinding
 * @typedef {{managed: boolean, fences: FenceTarget[], install: InstallBarrier}} ProtocolBarriers
 * @typedef {object} BarrierOptions
 * @property {BarrierConfig} config
 * @property {BarrierEnv} env
 * @property {BarrierIdentity | null} [identity]
 * @property {InstallBarrier} [beforeActivate]
 * @property {Map<string, BarrierProvider> | BarrierProvider[] | null} [barriers]
 */

/** @param {FenceTarget} target @returns {string} */
function destination(target) {
  return JSON.stringify([target.namespace, target.cluster]);
}

/**
 * Compose the same barrier capability for live context adapters and standalone
 * publishers. Standalone clients open a connection only when a stage is fenced.
 * @param {BarrierOptions} options
 * @returns {ProtocolBarriers}
 */
export function protocolBarriers({ config, env, identity, beforeActivate, barriers }) {
  const local = Object.entries(config.adapters ?? {})
    .filter(([name, cfg]) => cfg && (cfg.type ?? name) === 'nats')
    .map(([name, cfg]) => ({ target: natsFenceTarget(name, cfg), settings: structuredClone(cfg) }));
  const fences = local.map(({ target }) => target).sort((a, b) => a.name.localeCompare(b.name));
  const byName = new Map(fences.map((target) => [target.name, target]));
  const entries = barriers instanceof Map ? barriers : Array.isArray(barriers) ? barriers.entries() : [];
  /** @type {BarrierBinding[]} */
  const bindings = [];
  for (const [key, provider] of entries) {
    if (provider?.capabilities?.()?.protocol_fence !== true || typeof provider.installProtocolBarrier !== 'function') continue;
    const name = typeof key === 'string' ? key : provider.name;
    const target = provider.protocolBarrierTarget?.() ?? (name ? byName.get(name) : undefined);
    const namespace = provider.paths?.namespace;
    if (target && namespace !== undefined && namespace !== target.namespace) {
      throw new BusError('protocol_staged', 'Barrier provider namespace differs from its configured target');
    }
    bindings.push({
      target,
      install: provider.installProtocolBarrier.bind(provider),
    });
  }
  if (!bindings.length && !beforeActivate) {
    const unique = new Map(local.map((entry) => [destination(entry.target), entry]));
    for (const { target, settings } of unique.values()) {
      const client = { agent: config.agent, adapters: { [target.name]: settings } };
      bindings.push({
        target,
        install: (stage) => protocolBarrier(client, stage, { env, identity }),
      });
    }
  }

  /** @param {ProtocolBarrierStage} stage */
  async function install(stage) {
    if (beforeActivate) return beforeActivate(stage);
    // A resumed stage can come from a publisher with different adapter names.
    // Check every signed namespace and server-list digest before the first RPC.
    const required = new Map((stage.next.fences ?? []).map((f) => [destination(f), f.namespace]));
    const available = new Set(bindings.flatMap(({ target }) => target ? [destination(target)] : []));
    const missing = [...required].filter(([key]) => !available.has(key)).map(([, namespace]) => namespace);
    if (missing.length) {
      throw new BusError('protocol_staged', 'Missing signed broker targets for namespace(s): ' + missing.join(', '));
    }
    if (!bindings.length) {
      throw new BusError('protocol_staged', 'No authority fence is configured for this signed stage');
    }
    for (const binding of bindings) {
      if (required.size && binding.target && !required.has(destination(binding.target))) continue;
      await binding.install(stage);
    }
  }
  return { managed: Boolean(beforeActivate || bindings.length), fences, install };
}
