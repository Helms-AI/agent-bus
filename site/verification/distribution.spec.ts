import { execFileSync } from 'node:child_process';
import { readFileSync } from 'node:fs';
import { describe, expect, it } from 'vitest';
import site from '../plugin.site.json';
import deploy from '../deploy.config.json';

const migration = readFileSync('../docs/reference/releases.md', 'utf8');

describe('published distribution', () => {
  it('keeps the recent stable releases when a new version takes the top row', () => {
    const versions = site.releases.map(({ version }) => 'v' + version);
    expect(new Set(versions).size).toBe(versions.length);
    const tags = process.env.DOCS_RELEASES?.split(' ') ?? [];
    const references = Array.from(migration.matchAll(/\/releases\/tag\/(v\d+\.\d+\.\d+)/g), ([, tag]) => tag);
    expect(references.length).toBeGreaterThan(0);
    for (const tag of [...tags, ...references]) expect(versions).toContain(tag);
  });

  it('uses the configured marketplace name in the install and upgrade paths', () => {
    const install = 'claude plugin install ' + site.name + '@' + deploy.marketplaceAlias;
    expect(site.marketplaceAlias).toBe(deploy.marketplaceAlias);
    expect(site.harnesses.find((item) => item.id === 'claude')?.command).toContain(install);
    expect(site.quickstart.some(({ command }) => command.includes(install))).toBe(true);
    expect(readFileSync('../README.md', 'utf8')).toContain(install);
    expect(migration).toContain(install);
  });
});

it('distinguishes harness sync in the v2.17.0 sources from a CLI install', () => {
  const script = 'scripts/harness-detection-sync.mjs';
  // Read the public target registry without running sync or touching a harness.
  const targets = execFileSync(process.execPath, ['--input-type=module', '-e', `
    import { defaultTargets } from '../${script}';
    console.log(Object.keys(defaultTargets('agent-bus', 'fixture')).sort().join(' '));
  `], { encoding: 'utf8' }).trim().split(' ');
  const section = migration.split('## Harness detection since v2.17.0')[1]?.split('\n## ')[0] ?? '';
  expect(section).toContain(script);
  expect(section).toContain('absent from the v2.16.0 tag');
  const supported = section.split('\n').find((line) => line.startsWith('Supported IDs')) ?? '';
  const ids = Array.from(supported.matchAll(/`([a-z0-9-]+)`/g), (match) => match[1]);
  expect(ids.sort()).toEqual(targets);
  expect(site.capabilities.find(({ kind }) => kind === 'mcp')?.summary).toContain('Harness detection');
});

it('separates send deadlines and scanner failures since v2.17.0 from v2.16.0', () => {
  const broker = readFileSync('../docs/backbone/shared-nats-broker.md', 'utf8');
  const security = readFileSync('../docs/backbone/service-and-security.md', 'utf8');
  expect(broker.split('## Troubleshoot NATS send failures')[1]?.split('\n## ')[0])
    .toMatch(/v2\.17\.0.*v2\.16\.0[\s\S]*may still be delivered/);
  expect(security.split('### When a scanner does not answer')[1]?.split('\n##')[0])
    .toMatch(/v2\.17\.0.*v2\.16\.0[\s\S]*dlp_unavailable/);
});

it('covers mailbox selection and profile precedence in the upgrade guide', () => {
  const changes = migration.split('## Changes to check when upgrading')[1]?.split('\n### ')[0];
  for (const item of ['v2.17.0', '--address', 'v2.17.1', 'AGENT_BUS_AGENT', 'doctor', 'room_roster']) {
    expect(changes).toContain(item);
  }
});
