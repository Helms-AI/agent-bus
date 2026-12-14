import { copyFile, mkdir, readFile, writeFile } from 'node:fs/promises';

const build = new URL('../dist/server/', import.meta.url);
const release = new URL('../dist/operator-sdk/', import.meta.url);
const { version } = JSON.parse(await readFile(new URL('../../package.json', import.meta.url), 'utf8'));
if (typeof version !== 'string' || !/^\d+\.\d+\.\d+$/.test(version)) {
  throw new Error('Agent Bus release version must be X.Y.Z');
}
await mkdir(release, { recursive: true });

const files = ['operator-client', 'operator-node', 'team-contract', 'lines', 'scrub']
  .flatMap(module => [module + '.js', module + '.d.ts']);
await Promise.all(files.map(file => copyFile(new URL(file, build), new URL(file, release))));
await copyFile(new URL('../../LICENSE', import.meta.url), new URL('LICENSE', release));

const manifest = {
  name: '@helms-ai/agent-bus-sdk',
  version,
  description: 'Agent Bus operator client for Node and host-embedded browsers',
  type: 'module',
  license: 'MIT',
  repository: { type: 'git', url: 'git+https://github.com/Helms-AI/agent-bus.git' },
  exports: {
    '.': { types: './operator-client.d.ts', import: './operator-client.js' },
    './node': { types: './operator-node.d.ts', import: './operator-node.js' },
    './team': { types: './team-contract.d.ts', import: './team-contract.js' },
  },
  files,
  engines: { node: '>=22' },
  publishConfig: { registry: 'https://npm.pkg.github.com' },
};
await writeFile(new URL('package.json', release), JSON.stringify(manifest, null, 2) + '\n');
