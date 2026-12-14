import assert from 'node:assert/strict';
import fs from 'node:fs';
import { createHash } from 'node:crypto';
import path from 'node:path';
import { describe, it } from 'node:test';
import { scan } from '../lib/secrets.mjs';

// The plugin is generic: no programme, product-line, organisation or person names, no personal
// paths, no ticket keys other than the made-up PROJ-n, and no secrets. The names are assembled
// from pieces so this file does not contain them either.
const ROOT = path.join(import.meta.dirname, '..');
const j = (...p) => p.join('');
const BANNED = [j('back', 'plane'), j('b', 'ms'), j('cs', 'ai'), j('ad', 'ag'), j('ni', 'ck'), j('klu', 'te'), j('atlassian', '.net'), j('wag', 'o'), j('codes', 'ys'), j('/Us', 'ers/'), j('/ho', 'me/'), j('C:', '\\\\Users')].map((w) => new RegExp(w.replace(/[.\\/]/g, '\\$&'), 'i'));
const KEY_OK = new Set(['PROJ', 'UTF', 'ISO', 'SHA', 'RFC', 'AES', 'HTTP', 'TLS', 'IPV', 'LICENSE']);

function files(dir, out = []) {
  for (const e of fs.readdirSync(dir, { withFileTypes: true })) {
    if (e.name === 'node_modules' || e.name === '.git' || e.name === '.hallmark' || (dir === ROOT && (e.name === 'site' || e.name === 'ui')) || (dir === path.join(ROOT, '.rules') && e.name === 'local.json')) continue;
    const p = path.join(dir, e.name);
    if (e.isDirectory()) files(p, out); else out.push(p);
  }
  return out;
}

describe('plugin hygiene', () => {
  const all = files(ROOT);
  it('finds the plugin files', () => assert.ok(all.length > 20));

  it('names nothing specific to a programme, organisation, person or machine', () => {
    for (const f of all) {
      const text = fs.readFileSync(f, 'utf8');
      for (const re of BANNED) assert.ok(!re.test(text), `${path.relative(ROOT, f)} matches ${re}`);
    }
  });

  it('uses only the made-up ticket key PROJ-n', () => {
    for (const f of all) {
      const text = fs.readFileSync(f, 'utf8');
      // SPDX license metadata in the committed npm tool lockfile is not a ticket reference.
      const source = f === path.join(ROOT, 'scripts', 'coverage-tools', 'package-lock.json')
        ? text.replace(/"license": "BSD-[23]-Clause"/g, '')
        : text;
      for (const m of source.matchAll(/\b([A-Z]{2,10})-\d+\b/g)) {
        if (f === path.join(ROOT, 'lib', 'vendor', 'nats-sdk.mjs') && m[1] === 'ADR') continue;
        assert.ok(KEY_OK.has(m[1]), `${path.relative(ROOT, f)} has a ticket-like key ${m[0]}`);
      }
    }
  });

  it('contains no secret-shaped text', () => {
    for (const f of all) {
      // the scanner's own rule table is patterns, not secrets
      if (f.endsWith(path.join('lib', 'secrets.mjs'))) continue;
      let source = fs.readFileSync(f, 'utf8');
      if (f === path.join(ROOT, 'lib', 'vendor', 'nats-sdk.mjs')) {
        // These two assignments in the pinned upstream source obtain a token at runtime.
        assert.equal(createHash('sha256').update(source).digest('hex'), 'd284fb01be1eef6462a91520a7e3635c2c0de800b8023d65c061a8515808e21c');
        source = source.replace(['const token', 'this.getToken(m);'].join(' = '), '').replace(['this.token', 'randomToken();'].join(' = '), '');
      }
      const hits = scan(source);
      assert.deepEqual(hits, [], `${path.relative(ROOT, f)}: ${hits}`);
    }
  });

  it('keeps versions aligned across all manifests and .mcp.json', () => {
    const pkg = JSON.parse(fs.readFileSync(path.join(ROOT, 'package.json'), 'utf8'));
    const claude = JSON.parse(fs.readFileSync(path.join(ROOT, '.claude-plugin', 'plugin.json'), 'utf8'));
    const codex = JSON.parse(fs.readFileSync(path.join(ROOT, '.codex-plugin', 'plugin.json'), 'utf8'));
    const mcp = JSON.parse(fs.readFileSync(path.join(ROOT, '.mcp.json'), 'utf8'));
    assert.equal(claude.version, pkg.version, '.claude-plugin/plugin.json version must match package.json');
    assert.equal(codex.version, pkg.version, '.codex-plugin/plugin.json version must match package.json');
    assert.equal(mcp.mcpServers['agent-bus'].args[2], pkg.version, '.mcp.json version arg must match package.json');
  });

  it('loads without installing dependencies and scopes network code to its providers', () => {
    const pkg = JSON.parse(fs.readFileSync(path.join(ROOT, 'package.json'), 'utf8'));
    assert.equal(pkg.dependencies, undefined);
    assert.equal(pkg.devDependencies, undefined);
    // The Node runtime ships its NATS SDK; only the maintainer build uses npm.
    const NETWORK = new Set([
      path.join('lib', 'adapters', 'slack.mjs'),
      path.join('lib', 'adapters', 'slack-socket.mjs'),
      path.join('lib', 'net', 'http-client.mjs'),
      path.join('lib', 'vendor', 'nats-sdk.mjs'),
    ]);
    const isRuntimeSource = (file) => {
      const rel = path.relative(ROOT, file);
      if (rel.startsWith(`test${path.sep}`)) return false;
      if (rel.startsWith(`scripts${path.sep}vendor-nats${path.sep}`)) return false;
      return /\.(mjs|cjs|js)$/.test(rel) || rel === path.join('scripts', 'agent-bus');
    };
    for (const f of all.filter(isRuntimeSource)) {
      const text = fs.readFileSync(f, 'utf8');
      const rel = path.relative(ROOT, f);
      assert.ok(!/^(?:import|export)[^;\n]*from\s+['"](?!node:|\.)/m.test(text), `${rel} imports an external package`);
      assert.ok(!/\bimport\(\s*['"](?!node:|\.)/.test(text), `${rel} dynamically imports an external package`);
      assert.ok(!/\brequire\(\s*['"](?!node:|\.)/.test(text), `${rel} requires an external package`);
      if (!NETWORK.has(rel)) {
        assert.ok(!/node:(http|https|net|tls|dgram|dns)['"]/.test(text), `${rel} imports a network module`);
        assert.ok(!/\bfetch\(/.test(text), `${rel} calls fetch`);
        assert.ok(!/\bWebSocket\b/.test(text), `${rel} uses WebSocket`);
      }
    }
  });
});
