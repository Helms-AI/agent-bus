import assert from 'node:assert/strict';
import { test } from 'node:test';
import { assessCoverage, coverageMetrics } from '../scripts/check-coverage.mts';

/**
 * @param {{covered: number, total: number}} counts
 * @returns {{total: {[K in (typeof coverageMetrics)[number]]: typeof counts}}}
 */
function summary(counts) {
  return { total: { lines: counts, statements: counts, functions: counts, branches: counts } };
}

test('accepts every metric at or above the exact coverage threshold', () => {
  const report = assessCoverage(summary({ covered: 80001, total: 100000 }));
  assert.equal(report.passes, true);
  assert.deepEqual(report.metrics.map(metric => metric.name), coverageMetrics);

  const equality = summary({ covered: 80001, total: 100000 });
  equality.total.branches = { covered: 80000, total: 100000 };
  assert.equal(assessCoverage(equality).passes, true);

  const rounded = assessCoverage(summary({ covered: 79999, total: 100000 }));
  assert.equal(rounded.passes, false);
  assert(rounded.metrics.every(metric => metric.passes === false));
});

test('rejects absent, unmeasured and impossible coverage counts', () => {
  assert.throws(() => assessCoverage(null), /no aggregate totals/);
  assert.throws(() => assessCoverage({ total: { lines: { covered: 1, total: 1 } } }), /missing or invalid statements/i);
  for (const counts of [
    { covered: 0, total: 0 },
    { covered: 101, total: 100 },
    { covered: 95.5, total: 100 },
    { covered: -1, total: 100 },
  ]) {
    assert.throws(() => assessCoverage(summary(counts)), /missing or invalid lines/i);
  }
});
