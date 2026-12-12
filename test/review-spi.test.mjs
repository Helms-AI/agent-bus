import assert from 'node:assert/strict';
import { spawnSync } from 'node:child_process';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { test } from 'node:test';
import { reviewSpi } from '../scripts/review-spi.mjs';

const manifest = 'capabilities.json';
const copy = 'plugins/agent-bus/capabilities.json';
const lock = 'harness-spi.lock.json';
const schema = 'testdata/spi/agent-messaging.json';
const index = 'v0.1/contracts/index.json';

function fixture(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'bus-review-test-'));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  for (const relative of [manifest, copy, lock, schema, 'plugins/agent-bus/plugin.json']) {
    fs.mkdirSync(path.dirname(path.join(dir, relative)), { recursive: true });
    fs.copyFileSync(new URL('../' + relative, import.meta.url), path.join(dir, relative));
  }
  return dir;
}

function read(dir, file) {
  return JSON.parse(fs.readFileSync(path.join(dir, file), 'utf8'));
}

function write(dir, file, data) {
  fs.mkdirSync(path.dirname(path.join(dir, file)), { recursive: true });
  const bytes = JSON.stringify(data);
  fs.writeFileSync(path.join(dir, file), bytes);
  return createHash('sha256').update(bytes).digest('hex');
}

// Simulate the built catalog using only JSON. Fixture pins are computed from
// its immutable files so neither a sibling checkout nor a server is required.
function catalogFixture(root) {
  const catalog = path.join(root, 'catalog');
  const { provides, consumes } = read(root, manifest);
  const pins = read(root, lock);
  const items = [];
  for (const pin of Object.values(pins.contracts)) {
    const { contract: id, resolvedVersion: version } = pin;
    const dir = `v0.1/contracts/${id}/${version}`;
    const provider = provides.find(entry => entry.contract === id);
    const consumer = consumes.find(entry => entry.contract === id);
    const features = { required: provider?.features ?? consumer.requiredFeatures, optional: consumer?.optionalFeatures ?? [] };
    const spec = id === 'agent-messaging@1' ? read(root, schema) : { id, version, features };
    pin.contractSha256 = write(catalog, dir + '/contract.json', spec);
    if (id === 'agent-messaging@1') write(root, schema, spec);
    pin.tckSha256 = write(catalog, dir + '/tck.json', { id, version });
    items.push({ id, version, features: spec.features, sha256: pin.contractSha256 });
  }
  write(root, lock, pins);
  write(catalog, index, { spiVersion: '0.2', items });
  return catalog;
}

test('offline review checks shipped descriptors, both manifests and all pinned messaging operations', () => {
  const report = reviewSpi();
  assert.deepEqual(report.errors, []);
  assert.equal(report.ok, true);
  assert.equal(report.contracts.length, 6);
  assert.deepEqual(report.operations.sort(), ['ack', 'ask', 'inbox', 'outstanding', 'peers', 'reply', 'rooms', 'send', 'status', 'webhook-verify']);
  assert.match(report.examples.join(' '), /maxTokens/);
});

test('provider, fallback and optional feature drift are reported together', t => {
  const root = fixture(t);
  const data = read(root, manifest);
  data.provides.find(p => p.contract === 'agent-messaging@1').features = ['send'];
  data.consumes.find(c => c.contract === 'voice-profile@0.1').optionalFeatures = [];
  data.consumes.find(c => c.contract === 'dlp-sanitizer@0.1').fallback = 'none';
  data.consumes.find(c => c.contract === 'harness-discovery@1').contractRange = '*';
  write(root, manifest, data);
  const report = reviewSpi({ root });
  assert.equal(report.ok, false);
  for (const expected of ['both copies', 'registered features', 'conversations', 'audit-text', 'builtin-secret-scanner', 'consumer range']) {
    assert.ok(report.errors.some(message => message.includes(expected)), report.errors.join('\n'));
  }
});

test('a changed messaging operation requires both a verified schema and an actual IPC route', t => {
  const root = fixture(t);
  const spec = read(root, schema);
  spec.operations.extra = { required: true };
  const hash = write(root, schema, spec);
  assert.match(reviewSpi({ root }).errors.join(' '), /verified messaging revision/);
  const pins = read(root, lock);
  pins.contracts['agent-messaging@1'].contractSha256 = hash;
  write(root, lock, pins);
  assert.match(reviewSpi({ root }).errors.join(' '), /Route extra through session IPC/);
});

test('new catalog contracts, features and versions are advisory and cannot load code', t => {
  const root = fixture(t);
  const catalog = catalogFixture(root);
  const data = read(catalog, index);
  const voice = data.items.find(item => item.id === 'voice-profile@0.1');
  voice.version = '0.1.1';
  voice.features.optional.push('new-style');
  data.items.push({ id: 'new-contract@1', version: '1.0.0', url: '../../outside.mjs', summary: 'untrusted suggestion' });
  write(catalog, index, data);
  const report = reviewSpi({ root, catalog });
  assert.deepEqual(report.errors, []);
  const suggestions = report.suggestions.join(' ');
  assert.match(suggestions, /new-style/);
  assert.match(suggestions, /new-contract@1/);
  assert.match(suggestions, /0\.1\.1/);
  assert.doesNotMatch(suggestions, /untrusted suggestion|outside\.mjs/);
  assert.equal(read(root, lock).contracts['voice-profile@0.1'].resolvedVersion, '0.1.0');
});

test('immutable contract and TCK drift fail the review even with a matching index digest', t => {
  const root = fixture(t);
  const catalog = catalogFixture(root);
  write(catalog, 'v0.1/contracts/agent-messaging@1/1.3.0/tck.json', {});
  write(catalog, 'v0.1/contracts/voice-profile@0.1/0.1.0/contract.json', {});
  const report = reviewSpi({ root, catalog });
  assert.equal(report.ok, false);
  assert.match(report.errors.join(' '), /tck\.json digest mismatch/);
  assert.match(report.errors.join(' '), /contract\.json digest mismatch/);
});

test('catalog CLI rejects a linked index outside its root without reading the target', t => {
  const root = fixture(t);
  const catalog = path.join(root, 'catalog');
  fs.mkdirSync(path.join(catalog, 'v0.1/contracts'), { recursive: true });
  fs.symlinkSync(path.join(root, manifest), path.join(catalog, index));
  const result = spawnSync(process.execPath, ['scripts/review-spi.mjs', '--catalog', catalog, '--json'], { encoding: 'utf8' });
  assert.equal(result.status, 1);
  assert.match(JSON.parse(result.stdout).errors.join(' '), /leaves the review directory/);
});

test('a published index can advertise new capabilities without running catalog code or fetching contracts', t => {
  const root = fixture(t);
  const catalog = catalogFixture(root);
  const published = read(catalog, index);
  const messaging = published.items.find(item => item.id === 'agent-messaging@1');
  messaging.version = '1.4.0';
  messaging.features.optional.push('future-feature');
  write(root, 'index.json', published);
  fs.rmSync(catalog, { recursive: true });
  const indexPath = path.join(root, 'index.json');
  const report = reviewSpi({ root, index: indexPath });
  assert.deepEqual(report.errors, []);
  assert.match(report.suggestions.join(' '), /future-feature/);
  assert.match(report.suggestions.join(' '), /1\.4\.0/);
  assert.equal(reviewSpi({ root, catalog, index: indexPath }).ok, false);
  for (const item of published.items) delete item.features;
  write(root, 'index.json', published);
  assert.deepEqual(reviewSpi({ root, index: indexPath }).errors, []);
});
