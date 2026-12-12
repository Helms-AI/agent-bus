import { scrubText } from './scrub.js';
import type { ExtensionMetric } from './types.js';

const METRIC_KEY = /^[a-z][a-z0-9_]{0,31}$/;
const MAX_METRICS = 24;

function fields(value: unknown): value is Readonly<Record<string, unknown>> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

/** Read numeric gauges and one level of grouped measurements from an active worker. */
export function supervisorMetrics(raw: unknown, order?: unknown): readonly ExtensionMetric[] {
  if (!fields(raw)) return [];
  const metrics: ExtensionMetric[] = [];
  let remaining = 96;
  function collect(source: Readonly<Record<string, unknown>>, group?: string): void {
    for (const key in source) {
      if (--remaining < 0 || metrics.length >= MAX_METRICS) break;
      if (!Object.hasOwn(source, key) || !METRIC_KEY.test(key) || scrubText(key) !== key) continue;
      const value = source[key];
      if (typeof value === 'number' && Number.isFinite(value)) {
        metrics.push({ name: group ? `${group}.${key}` : key, value });
      } else if (!group && fields(value)) {
        collect(value, key);
      }
    }
  }
  collect(raw);
  // Accept references to validated fields only. Never display arbitrary labels from a subprocess.
  const priorities = new Map<string, number>();
  if (Array.isArray(order)) {
    for (const name of order.slice(0, MAX_METRICS)) {
      if (typeof name === 'string' && name.length <= 65 && !priorities.has(name)) priorities.set(name, priorities.size);
    }
  }
  const rank = (metric: ExtensionMetric): number => priorities.get(metric.name) ?? MAX_METRICS;
  return metrics.sort((a, b) => rank(a) - rank(b));
}
