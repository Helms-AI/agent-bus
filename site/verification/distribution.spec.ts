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
