#!/usr/bin/env node
import { readFileSync } from 'node:fs';
import { pathToFileURL } from 'node:url';

export const coverageMetrics = ['lines', 'statements', 'functions', 'branches'] as const;
export type CoverageMetric = typeof coverageMetrics[number];

export interface CoverageCounts {
  readonly covered: number;
  readonly total: number;
}

export interface CoverageMeasurement extends CoverageCounts {
  readonly name: CoverageMetric;
  readonly passes: boolean;
}

export interface CoverageAssessment {
  readonly metrics: readonly CoverageMeasurement[];
  readonly passes: boolean;
}

function hasCounts(value: unknown): value is CoverageCounts {
  return value !== null && typeof value === 'object' &&
    'covered' in value && typeof value.covered === 'number' &&
    Number.isSafeInteger(value.covered) && value.covered >= 0 &&
    'total' in value && typeof value.total === 'number' &&
    Number.isSafeInteger(value.total) && value.total > 0 && value.covered <= value.total;
}

export function assessCoverage(summary: unknown): CoverageAssessment {
  if (!summary || typeof summary !== 'object' || !('total' in summary) ||
      !summary.total || typeof summary.total !== 'object') {
    throw new Error('Coverage summary has no aggregate totals');
  }
  const totals = summary.total;
  const metrics = coverageMetrics.map((name): CoverageMeasurement => {
    const counts: unknown = Reflect.get(totals, name);
    if (!hasCounts(counts)) throw new Error(`Missing or invalid ${name} coverage counts`);
    const { covered, total } = counts;
    return { name, covered, total, passes: BigInt(covered) * 100n > BigInt(total) * 95n };
  });
  return { metrics, passes: metrics.every(metric => metric.passes) };
}

// Temporary exception for the coverage work in draft PR #108 on Dec 14, Eastern time.
export function advisoryWindow(draft: string | undefined, now: number): boolean {
  return draft === 'true' && now >= Date.parse('2026-12-14T00:00:00-05:00') &&
    now < Date.parse('2026-12-15T00:00:00-05:00');
}

interface CoverageGateOptions {
  readonly reports: readonly string[];
  readonly log: (message: string) => void;
}

function evaluateReports({ reports, log }: CoverageGateOptions): boolean {
  if (reports.length === 0) throw new Error('Pass one or more coverage-summary.json files');
  const advisory = advisoryWindow(process.env.COVERAGE_DRAFT_108, Date.now());
  if (advisory) log('::notice::Coverage thresholds are advisory for draft #108 through Dec 14 ET. Invalid reports still fail.');
  let passed = true;
  for (const file of reports) {
    try {
      const summary: unknown = JSON.parse(readFileSync(file, 'utf8'));
      const report = assessCoverage(summary);
      log(file);
      for (const metric of report.metrics) {
        const { covered, total } = metric;
        const percent = (100 * covered / total).toFixed(2);
        const threshold = metric.passes ? 'pass' : 'fail';
        log(`  ${metric.name}: ${covered}/${total} (${percent}%, ${threshold})`);
      }
      passed = passed && (advisory || report.passes);
    } catch (error) {
      log(`${file}: ${error instanceof Error ? error.message : String(error)}`);
      passed = false;
    }
  }
  return passed;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  try {
    if (!evaluateReports({ reports: process.argv.slice(2), log: console.log })) process.exitCode = 1;
  } catch (error) {
    console.error(error instanceof Error ? error.message : String(error));
    process.exitCode = 1;
  }
}
