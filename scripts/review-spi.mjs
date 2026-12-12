// Offline review of the transport's SPI commitments. The catalog is data only.
// Never follow its URLs, run a provider, or read user or workspace bindings.
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { isDeepStrictEqual, parseArgs } from 'node:util';
import { fileURLToPath } from 'node:url';
import * as spi from '../plugins/agent-bus/scripts/spi-port.mjs';

const root = fileURLToPath(new URL('../', import.meta.url));
const messaging = 'agent-messaging@1';
const dlp = 'dlp-sanitizer@0.1';
const voice = 'voice-profile@0.1';
const discovery = 'harness-discovery@1';

// These are Agent Bus's reviewed integrations, not a second SPI registry.
// Adding/removing a contract requires a deliberate change here too.
const consumers = new Map([
  [discovery, { range: spi.CONTRACT_HARNESS_DISCOVERY_RANGE, required: ['detect', 'resolve-homes'], fallback: 'builtin-harness-discovery' }],
  [voice, { range: spi.CONTRACT_VOICE_PROFILE_RANGE, required: ['get-profile', 'render-directives'], optional: ['audit-text'], fallback: 'builtin-iso-24495-plain-english' }],
  [dlp, { range: '^0.1.0', required: ['scan-payload'], fallback: 'builtin-secret-scanner' }],
]);
const providers = new Map([
  [messaging, ['conversations', 'cursor', 'dispositions', 'watch-events', 'mentions']],
  ['context-provider@1', ['collect', 'budget-aware']],
  ['policy-guard@1', ['evaluate-command', 'evaluate-network', 'evaluate-file-write']],
  [dlp, ['scan-payload', 'redact-payload']],
]);
const reviewed = new Set([...providers.keys(), ...consumers.keys()]);

const examples = [
  'voice-profile@0.1 render-directives supports AGENT_BUS_COMMUNICATION_STYLE=brief for an operator or review for peers.',
  'context-provider@1 collect accepts maxTokens. Use AGENT_BUS_CONTEXT_DETAIL=counts to omit names and message IDs.',
  'agent-messaging@1 ask and reply keep one conversation together. Use a cursor to read changes and defer messages that need attention.',
  'dlp-sanitizer@0.1 scan-payload can add team checks while the built-in scanner stays active.',
];
const recommendations = new Map([
  ['secret-provider@0.1', 'Evaluate credential lookup in the harness. Keep credentials out of messages.'],
  ['rulebook-engine@0.1', 'Consider read-only explanations of the operator’s communication rules in the harness.'],
  ['harness-catalog@1', 'Evaluate harness definitions for onboarding additional clients.'],
  ['agent-invocation@0.1', 'Keep agent execution in the external harness.'],
  ['plugin-lifecycle@0.1', 'Keep deployment checks in the release workflow.'],
]);

/** @typedef {{ root?: string, catalog?: string, index?: string }} ReviewOptions */
/** @typedef {{ ok: boolean, contracts: string[], operations: string[], examples: string[], suggestions: string[], errors: string[] }} ReviewReport */

function readFile(base, relative) {
  // The catalog may be an untrusted checkout. Only bounded regular files inside
  // the supplied directory are eligible, even if an intermediate path is a link.
  const file = fs.realpathSync(path.join(base, relative));
  if (!file.startsWith(fs.realpathSync(base) + path.sep)) throw new Error(`${relative} leaves the review directory`);
  const stat = fs.statSync(file);
  if (!stat.isFile() || stat.size > 4 * 1024 * 1024) throw new Error(`${relative} must be a regular file under 4 MiB`);
  return fs.readFileSync(file);
}

function readJson(base, relative) {
  const bytes = readFile(base, relative);
  try {
    return JSON.parse(bytes.toString('utf8'));
  } catch {
    throw new Error(`Invalid JSON in ${relative}`);
  }
}

function sha256(bytes) {
  return createHash('sha256').update(bytes).digest('hex');
}

// Generate descriptors using only the shipped registration code and a fresh
// temporary registry. No descriptor command or catalog code is ever invoked.
/** @param {'native' | 'standalone'} mode */
function descriptors(mode) {
  const home = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-review-'));
  try {
    const registration = spi.registerAgentBusSpiProviders({
      pluginRoot: path.join(root, 'plugins/agent-bus'),
      // This inert path exercises the registration branch used after binary verification.
      trustedBinary: mode === 'native' ? path.join(home, 'agent-bus') : null,
      env: { HOME: home, HARNESS_SPI_HOME: home },
    });
    return registration.files.map(file => readJson(home, path.relative(home, file)));
  } finally {
    fs.rmSync(home, { recursive: true, force: true });
  }
}

function reviewCatalog(directory, pins, manifest, report, indexPath) {
  const base = 'v0.1/contracts';
  const index = indexPath === undefined
    ? readJson(directory, `${base}/index.json`)
    : readJson(path.dirname(indexPath), path.basename(indexPath));
  if (index?.spiVersion !== spi.SPI_VERSION || !Array.isArray(index.items)) {
    throw new Error('Expected a Harness SPI catalog with v0.1/contracts/index.json');
  }
  const ids = new Set();
  for (const item of index.items) {
    if (!spi.isValidContractId(item?.id) || typeof item.version !== 'string' || !spi.parseSemver(item.version) ||
        item.version.trim() !== item.version || ids.has(item.id)) {
      throw new Error('Invalid or duplicate contract in the Harness SPI catalog index');
    }
    const id = item.id;
    ids.add(id);
    if (!reviewed.has(id)) {
      report.suggestions.push(`${id} — ${recommendations.get(id) ?? 'New contract. Review its transport relevance and permissions before adoption.'}`);
      continue;
    }
    const pin = pins[id];
    if (pin.resolvedVersion !== item.version) {
      report.suggestions.push(`${id} — Catalog lists ${item.version}. Review changes before replacing the ${pin.resolvedVersion} pin.`);
    } else if (pin.contractSha256 !== item.sha256) {
      report.errors.push(`${id} index digest differs from harness-spi.lock.json for the same revision`);
    }
    const fromManifest = manifest.provides.find(entry => entry.contract === id);
    const consumer = manifest.consumes.find(entry => entry.contract === id);
    const used = new Set([...(fromManifest?.features ?? []), ...(consumer?.requiredFeatures ?? []), ...(consumer?.optionalFeatures ?? [])]);
    // Older published indexes omit feature lists. Full local catalogs must include them.
    const optional = indexPath !== undefined && item.features === undefined ? [] : item.features?.optional;
    if (!Array.isArray(optional)) throw new Error(`Missing optional features for ${id}`);
    for (const feature of optional) {
      if (typeof feature !== 'string' || !/^[a-z][a-z0-9-]{0,63}$/.test(feature)) throw new Error(`Invalid optional feature for ${id}`);
    }
    const candidates = optional.filter(feature => !used.has(feature));
    if (candidates.length) report.suggestions.push(`${id} — Consider ${candidates.join(', ')}.`);
    // A published index is advisory. It need not yet contain a change
    // under review in the companion contract repository.
    if (indexPath !== undefined) continue;
    // Only locally reviewed contract IDs and pinned versions enter paths.
    for (const [name, hash] of [['contract', pin.contractSha256], ['tck', pin.tckSha256]]) {
      const file = `${base}/${id}/${pin.resolvedVersion}/${name}.json`;
      const bytes = readFile(directory, file);
      if (sha256(bytes) !== hash) {
        report.errors.push(`${file} digest mismatch. Verify the immutable revision before updating the lockfile.`);
      } else if (name === 'contract') {
        const contract = JSON.parse(bytes.toString('utf8'));
        if (contract.id !== id || contract.version !== pin.resolvedVersion) report.errors.push(`${file} has the wrong identity or version`);
        if (item.version === pin.resolvedVersion && !isDeepStrictEqual(item.features, contract.features)) {
          report.errors.push(`${id} catalog index features disagree with the immutable contract`);
        }
        const features = new Set([...contract.features.required, ...contract.features.optional]);
        for (const feature of used) {
          if (!features.has(feature)) report.errors.push(`${id} does not define ${feature} in its pinned revision`);
        }
      }
    }
  }
  for (const id of reviewed) if (!ids.has(id)) report.errors.push(`${id} missing from the supplied catalog index`);
}

/**
 * @param {ReviewOptions} options
 * @returns {ReviewReport}
 */
export function reviewSpi({ root: base = root, catalog, index } = {}) {
  /** @type {ReviewReport} */
  const report = { ok: false, contracts: [], operations: [], examples, suggestions: [], errors: [] };
  function check(condition, message) {
    if (!condition) report.errors.push(message);
  }
  function sameSet(actual, expected, field) {
    const names = [...expected].sort();
    check(Array.isArray(actual) && isDeepStrictEqual([...actual].sort(), names), `${field} must match [${names.join(', ')}]`);
  }
  try {
    const manifest = readJson(base, 'capabilities.json');
    const lock = readJson(base, 'harness-spi.lock.json');
    const plugin = readJson(base, 'plugins/agent-bus/plugin.json');
    check(isDeepStrictEqual(manifest, readJson(base, 'plugins/agent-bus/capabilities.json')), 'Synchronize both copies of capabilities.json');
    check(manifest.plugin === 'agent-bus' && manifest.version === plugin.version, 'Match the agent-bus plugin name and version in capabilities.json');
    check(manifest.spiVersion === spi.SPI_VERSION && lock.spiVersion === spi.SPI_VERSION, 'Align SPI wire versions in both manifests and lockfile');
    sameSet(Object.keys(lock.contracts), reviewed, 'harness-spi.lock.json contracts');
    sameSet(manifest.provides.map(entry => entry.contract), providers.keys(), 'Provided contracts');
    sameSet(manifest.consumes.map(entry => entry.contract), consumers.keys(), 'Consumed contracts');
    sameSet(manifest.subscribes, [], 'Reviewed subscriptions');
    for (const id of reviewed) {
      const pin = lock.contracts[id];
      if (pin?.contract !== id || typeof pin.resolvedVersion !== 'string' || !/^\d+\.\d+\.\d+$/.test(pin.resolvedVersion)) {
        throw new Error(`Missing or invalid ${id} revision in harness-spi.lock.json`);
      }
      const prefix = `https://harness-spi.helms.ai/v0.1/contracts/${id}/${pin.resolvedVersion}/`;
      check(pin.resolvedUri === prefix + 'contract.json' && pin.tckUrl === prefix + 'tck.json', `${id} must pin immutable contract and TCK URLs`);
      check([pin.contractSha256, pin.tckSha256].every(hash => /^[0-9a-f]{64}$/.test(hash)), `${id} requires both SHA-256 digests`);
      report.contracts.push(`${id} ${pin.resolvedVersion}`);
    }
    const schemaPath = 'testdata/spi/agent-messaging.json';
    const schema = readJson(base, schemaPath);
    const pin = lock.contracts[messaging];
    check(schema.id === messaging && schema.version === pin.resolvedVersion && sha256(readFile(base, schemaPath)) === pin.contractSha256,
      `Refresh ${schemaPath} from the verified messaging revision in harness-spi.lock.json`);
    const standalone = descriptors('standalone');
    sameSet(standalone.map(entry => entry.contract), providers.keys(), 'Standalone providers');
    const wrapper = standalone.find(entry => entry.contract === messaging);
    if (wrapper) {
      sameSet(wrapper.features, [...schema.features.required, 'webhook-verify'], 'Standalone messaging features');
      check(wrapper.transport === 'exec' && wrapper.exec?.command === process.execPath
        && wrapper.transports === undefined && wrapper.opRouting === undefined,
      'Standalone messaging must use the wrapper without session IPC');
    }
    const registered = descriptors('native');
    sameSet(registered.map(entry => entry.contract), providers.keys(), 'Registered providers');
    for (const descriptor of registered) {
      const id = descriptor.contract;
      const declaration = manifest.provides.find(entry => entry.contract === id);
      if (!declaration) continue;
      check(descriptor.version === manifest.version, `${id} registration and plugin versions must agree`);
      check(declaration.contractVersion === lock.contracts[id].resolvedVersion, `${id} provider version differs from lockfile`);
      for (const field of ['id', 'contractVersion', 'priority', 'stage']) {
        check(declaration[field] === descriptor[field], `${id} ${field} differs from the registered descriptor`);
      }
      sameSet(declaration.features, descriptor.features, `${id} registered features`);
      sameSet(declaration.transports, [descriptor.transport, ...Object.keys(descriptor.transports ?? {})], `${id} transports`);
      for (const feature of providers.get(id)) check(declaration.features.includes(feature), `${id} missing reviewed feature ${feature}`);
      if (id !== messaging) continue;
      sameSet(declaration.features, [...schema.features.required, ...schema.features.optional], 'Reviewed messaging features');
      report.operations = Object.keys(schema.operations);
      sameSet(Object.keys(descriptor.opRouting ?? {}), report.operations, 'Messaging operation routes');
      for (const operation of report.operations) {
        check(isDeepStrictEqual(descriptor.opRouting?.[operation], ['ipc', 'exec']), `Route ${operation} through session IPC first, then exec`);
      }
      check(descriptor.transports?.ipc?.sessionBound === true, 'Require session-bound IPC for messaging');
    }
    for (const [id, policy] of consumers) {
      const declaration = manifest.consumes.find(entry => entry.contract === id);
      if (!declaration) continue;
      check(declaration.required === false && declaration.fallback === policy.fallback, `${id} must retain ${policy.fallback} when absent`);
      check(declaration.cardinality === (id === dlp ? 'pipeline' : 'singleton'), `${id} consumer cardinality changed`);
      check(declaration.contractRange === policy.range && spi.satisfiesSemverRange(lock.contracts[id].resolvedVersion, declaration.contractRange),
        `${id} consumer range must match ${policy.range} and include the pinned version`);
      sameSet(declaration.requiredFeatures, policy.required, `${id} required features`);
      sameSet(declaration.optionalFeatures ?? [], policy.optional ?? [], `${id} optional features`);
    }
    if (catalog !== undefined && index !== undefined) throw new Error('Choose --catalog or --index');
    if (catalog !== undefined || index !== undefined) reviewCatalog(catalog, lock.contracts, manifest, report, index);
  } catch (error) {
    report.errors.push(error instanceof Error ? error.message : 'Unable to inspect SPI metadata');
  }
  report.ok = report.errors.length === 0;
  return report;
}

if (process.argv[1] === fileURLToPath(import.meta.url)) {
  const { values } = parseArgs({ options: { catalog: { type: 'string' }, index: { type: 'string' }, json: { type: 'boolean' }, help: { type: 'boolean' } } });
  if (values.help) {
    console.log('node scripts/review-spi.mjs [--catalog ../harness-spi/dist/catalog | --index index.json] [--json]');
  } else {
    const report = reviewSpi(values);
    if (values.json) console.log(JSON.stringify(report, null, 2));
    else {
      console.log(`SPI review ${report.ok ? 'passed' : 'failed'} for ${report.contracts.length} contracts and ${report.operations.length} messaging operations.`);
      for (const message of report.errors) console.error(`Fix — ${message}`);
      for (const message of report.examples) console.log(`Use — ${message}`);
      for (const message of report.suggestions) console.log(`Review — ${message}`);
    }
    if (!report.ok) process.exitCode = 1;
  }
}
