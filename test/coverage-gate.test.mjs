import assert from 'node:assert/strict';
import { test } from 'node:test';
import { advisoryWindow, assessCoverage, coverageMetrics } from '../scripts/check-coverage.mts';

/**
 * @param {{covered: number, total: number}} counts
 * @returns {{total: {[K in (typeof coverageMetrics)[number]]: typeof counts}}}
 */
function summary(counts) {
  return { total: { lines: counts, statements: counts, functions: counts, branches: counts } };
}

test('accepts every metric only above the exact coverage threshold', () => {
  const report = assessCoverage(summary({ covered: 95001, total: 100000 }));
  assert.equal(report.passes, true);
  assert.deepEqual(report.metrics.map(metric => metric.name), coverageMetrics);

  const equality = summary({ covered: 95001, total: 100000 });
  equality.total.branches = { covered: 95000, total: 100000 };
  assert.equal(assessCoverage(equality).passes, false);

  const rounded = assessCoverage(summary({ covered: 94999, total: 100000 }));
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

test('only the draft exception on December 14 in New York allows advisory coverage', () => {
  const start = Date.parse('2026-12-14T05:00:00Z');
  const end = Date.parse('2026-12-15T05:00:00Z');
  assert.equal(advisoryWindow('true', start - 1), false);
  assert.equal(advisoryWindow('true', start), true);
  assert.equal(advisoryWindow('true', end - 1), true);
  assert.equal(advisoryWindow('true', end), false);
  assert.equal(advisoryWindow('false', start), false);
  assert.equal(advisoryWindow(undefined, start), false);
  assert.equal(advisoryWindow('true', NaN), false);
});
