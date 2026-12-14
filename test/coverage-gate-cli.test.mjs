import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';

const script = fileURLToPath(new URL('../scripts/check-coverage.mts', import.meta.url));
const metrics = ['lines', 'statements', 'functions', 'branches'];

/** @param {import('node:test').TestContext} t */
function fixture(t) {
  const root = mkdtempSync(join(tmpdir(), 'agent-bus-coverage-cli-'));
  t.after(() => rmSync(root, { recursive: true, force: true }));
  return root;
}

/** @param {string} file @param {number} covered @param {string} [below] */
function report(file, covered, below) {
  const total = Object.fromEntries(metrics.map(name => [name, {
    total: 100, covered: name === below ? 79 : covered,
  }]));
  writeFileSync(file, JSON.stringify({ total }));
}

/** @param {string} directory @param {string[]} reports */
function check(directory, reports) {
  const result = spawnSync(process.execPath, [script, ...reports], {
    cwd: directory, encoding: 'utf8',
  });
  assert.ifError(result.error);
  return result;
}

test('coverage CLI requires every metric to meet the threshold in every supplied report', (t) => {
  const directory = fixture(t);
  const passing = join(directory, 'passing.json');
  const short = join(directory, 'short.json');
  report(passing, 80);
  report(short, 100, 'functions');

  const one = check(directory, [passing]);
  assert.equal(one.status, 0, one.stderr);
  for (const metric of metrics) assert.match(one.stdout, new RegExp(`${metric}: 80/100 .*pass`));

  const both = check(directory, [passing, short]);
  assert.equal(both.status, 1);
  assert.match(both.stdout, /passing\.json/);
  assert.match(both.stdout, /short\.json/);
  assert.match(both.stdout, /functions: 79\/100 \(79\.00%, fail\)/);
  assert.match(both.stdout, /branches: 100\/100 \(100\.00%, pass\)/);
});

test('coverage CLI diagnoses malformed and missing reports and still checks remaining files', (t) => {
  const malformed = join(fixture(t), 'malformed.json');
  const directory = dirname(malformed);
  const missing = join(directory, 'missing.json');
  const passing = join(directory, 'passing.json');
  writeFileSync(malformed, '{');
  report(passing, 100);
  const result = check(directory, [malformed, missing, passing]);
  assert.equal(result.status, 1);
  assert.match(result.stdout, /malformed\.json:.*JSON/);
  assert.match(result.stdout, /missing\.json:.*ENOENT/);
  assert.match(result.stdout, /passing\.json/);
  assert.match(result.stdout, /branches: 100\/100 .*pass/);
  const empty = check(directory, []);
  assert.equal(empty.status, 1);
  assert.match(empty.stderr, /Pass one or more coverage-summary\.json files/);
});
