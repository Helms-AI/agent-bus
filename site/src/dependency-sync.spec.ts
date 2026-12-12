/// <reference types="node" />
// @vitest-environment node
import { spawnSync, type SpawnSyncReturns } from 'node:child_process';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { pathToFileURL } from 'node:url';
import { afterEach, beforeEach, describe, expect, it } from 'vitest';
import deploy from '../deploy.config.json';

const siteDir = path.resolve(import.meta.dirname, '..');
const script = path.join(siteDir, 'scripts/sync-ryanhelms-deps.mjs');
const siteParts = deploy.sitePath.split(/[\\/]/).filter(part => part && part !== '.');
const workflow = path.resolve(siteDir, ...siteParts.map(() => '..'), '.github/workflows/sync-ryanhelms-deps.yml');

// A packaged, unconfigured scaffold may be distributed without the repository workflows.
it.skipIf(!deploy.configured && !fs.existsSync(workflow))('keeps the sync workflow aligned with deploy.config.json', () => {
  const yaml = fs.readFileSync(workflow, 'utf8');
  const dirs = /^[ \t]*SYNC_DIRS:[ \t]*["']?([^"'\s#]+)["']?[ \t]*(?:#.*)?$/m.exec(yaml)?.[1];
  const mode = /^[ \t]*COMMIT_MODE:[ \t]*["']?([^"'\s#]+)["']?[ \t]*(?:#.*)?$/m.exec(yaml)?.[1];
  expect(deploy.orgDeps.scope).toBe('@helms-ai');
  const npmrc = fs.readFileSync(path.join(siteDir, '.npmrc'), 'utf8');
  expect(npmrc).toContain('@helms-ai:registry=https://npm.pkg.github.com');
  expect(npmrc).not.toMatch(/^\s*registry\s*=/m);
  expect(yaml).toContain('--scope "@helms-ai"');
  expect(dirs).toBe(deploy.orgDeps.dirs.join(','));
  expect(mode).toBe(deploy.orgDeps.commitMode);
});

const manifest = JSON.stringify({
  name: 'fixture', version: '1.0.0',
  dependencies: { '@helms-ai/tokens': '^1.0.0', '@helms-ai/local': 'workspace:*', '@ryanhelms/other': '^1.0.0', react: '^19.0.0' },
});

// Replace npm only in the child process. Never use the host registry, credentials, or workspace.
const registryStub = `
  import childProcess from 'node:child_process';
  import { syncBuiltinESMExports } from 'node:module';
  childProcess.execFileSync = (command, args) => {
    if (command !== 'npm' || args[0] !== 'view') throw new Error('Unexpected command');
    if (args[1] === '@helms-ai/tokens') return '1.2.3';
    if (args[1] === '@helms-ai/ui') return '1.2.3 invalid registry output';
    throw new Error('Simulated npm error with ' + process.env.NODE_AUTH_TOKEN);
  };
  syncBuiltinESMExports();
`;

describe('Shared package sync', () => {
  let root: string;
  let site: string;
  let output: string;
  beforeEach(() => {
    root = fs.mkdtempSync(path.join(os.tmpdir(), 'dependency-sync-'));
    site = path.join(root, 'site');
    output = path.join(root, 'actions-output');
    fs.mkdirSync(site);
    fs.writeFileSync(path.join(root, 'stub.mjs'), registryStub);
    fs.writeFileSync(path.join(site, 'package.json'), manifest);
    fs.writeFileSync(path.join(site, 'deploy.config.json'), JSON.stringify({
      sitePath: 'site', orgDeps: { dirs: ['site'] },
    }));
  });
  afterEach(() => fs.rmSync(root, { recursive: true, force: true }));

  function run(cwd: string, ...args: string[]): SpawnSyncReturns<string> {
    const stub = pathToFileURL(path.join(root, 'stub.mjs')).href;
    return spawnSync(process.execPath, ['--import', stub, script, '--github-output', output, ...args], {
      cwd, encoding: 'utf8', env: { NODE_AUTH_TOKEN: 'fixture-secret', TMPDIR: root, PATH: root },
    });
  }

  it('resolves configured paths from inside a nested site and previews only eligible updates', () => {
    const result = run(site, '--dry-run');
    expect(result.status, result.stderr).toBe(0);
    expect(JSON.parse(result.stdout)).toMatchObject({
      updated: true, dryRun: true,
      changes: [{ pkg: '@helms-ai/tokens', from: '^1.0.0', to: '^1.2.3' }],
    });
    expect(fs.readFileSync(output, 'utf8')).toContain('updated=true');
    expect(fs.readFileSync(path.join(site, 'package.json'), 'utf8')).toBe(manifest);
  });

  it.each(['@helms-ai/docs', '@helms-ai/ui'])('fails before writing any manifest if %s cannot resolve', (name) => {
    const second = JSON.stringify({ devDependencies: { [name]: '~1.0.0' } });
    fs.writeFileSync(path.join(root, 'package.json'), second);
    const result = run(root, '--dirs', 'site,.');
    expect(result.status).toBe(1);
    expect(result.stderr).toContain(`Could not resolve ${name}`);
    expect(result.stderr).not.toContain('fixture-secret');
    expect(result.stdout).toBe('');
    expect(fs.existsSync(output)).toBe(false);
    expect(fs.readFileSync(path.join(site, 'package.json'), 'utf8')).toBe(manifest);
    expect(fs.readFileSync(path.join(root, 'package.json'), 'utf8')).toBe(second);
    expect(fs.readdirSync(root).some(file => file.startsWith('sync-ryanhelms-deps-'))).toBe(false);
  });

  it('reports an invalid sync directory instead of claiming packages are current', () => {
    const result = run(root, '--dirs', 'missing', '--dry-run');
    expect(result.status).toBe(1);
    expect(result.stderr).toContain('Missing missing/package.json');
    expect(fs.existsSync(output)).toBe(false);
  });
});
