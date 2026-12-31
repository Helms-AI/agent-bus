import { execFileSync } from 'node:child_process';
import { readFileSync, readdirSync } from 'node:fs';
import { resolve } from 'node:path';
import ts from 'typescript';
import { describe, expect, it } from 'vitest';
import { OPERATOR_CONTRACT_VERSION, TEAM_ACTIVITY_URI, TEAM_TOOLS } from '../../ui/server/team-contract';
import { evaluateStagedDocsParity } from '../scripts/check-docs-precommit.mjs';
import site from '../plugin.site.json';
import pkg from '../package.json';
import deploy from '../deploy.config.json';
import root from '../../package.json';
import forge from '../../.forge/manifest.json';
import tools from '../../plugins/agent-bus/.mcp.json';
import plugin from '../../plugins/agent-bus/plugin.json';
import claude from '../../plugins/agent-bus/.claude-plugin/plugin.json';
import codex from '../../plugins/agent-bus/.codex-plugin/plugin.json';
import antigravity from '../../plugins/agent-bus/.antigravity-plugin/plugin.json';
import spi from '../../capabilities.json';
import pluginSPI from '../../plugins/agent-bus/capabilities.json';

function missingUpdates(paths: string[]): string[] {
  const { publicCodeFiles } = evaluateStagedDocsParity(paths);
  if (!publicCodeFiles.length) return [];
  const missing = ['docs/log.md', 'site/plugin.site.json'].filter((file) => !paths.includes(file));
  if (!paths.some((file) => /^docs\/.+\/(?!index\.md$).+\.md$/.test(file))) {
    missing.push('a matching OKF concept under docs/');
  }
  return missing;
}

describe('documentation review for public changes', () => {
  it('requires a guide, log entry and site metadata together', () => {
    for (const file of ['internal/cli/parse.go', 'proto/transport.proto', 'types/sdk.d.ts',
      'scripts/harness-detection-sync.mjs', 'plugins/agent-bus/scripts/bootstrap.mjs', 'capabilities.json', 'operations.spec.json',
      'ui/server/config.ts', 'ui/server/team-contract.ts',
      'deploy/onboarding/host.example.json', 'testdata/spi/agent-messaging.json', 'ui/sdk/stage.mjs']) {
      expect(missingUpdates([file, 'docs/log.md', 'docs/reference/index.md']), file).toHaveLength(2);
      expect(missingUpdates([file, 'docs/log.md', 'docs/reference/releases.md', 'site/plugin.site.json'])).toEqual([]);
    }
    expect(missingUpdates(['scripts/harness-detection-sync.test.mjs', 'internal/cli/cli_test.go', 'ui/test/page.spec.tsx', 'site/src/App.tsx'])).toEqual([]);
  });

  const base = process.env.DOCS_BASE_SHA;
  if (base) {
    it('checks the complete pull request against its base', () => {
      // Actions checks out the merge result. Include both sides of moves across directories.
      expect(base).toMatch(/^[0-9a-f]{40}$/);
      const paths = execFileSync('git', ['diff', '--name-only', '--no-renames', '-z', base, 'HEAD'], {
        cwd: '..', encoding: 'utf8',
      }).split('\0').filter(Boolean);
      const missing = missingUpdates(paths);
      expect(missing, 'Update the website and docs in this PR: ' + missing.join(', ')).toEqual([]);
    });
  }
});

describe('public interface parity', () => {
  const reference = readFileSync('../docs/reference/cli-and-mcp.md', 'utf8');
  const integrations = readFileSync('../docs/architecture/developer-integrations.md', 'utf8');

  const sdk = readFileSync('../ui/sdk/stage.mjs', 'utf8');
  const packageName = sdk.match(/name: '([^']+)'/)?.[1];
  if (!packageName) throw new Error('Missing operator SDK package name');

  it('matches integration source links and harness prompts to the installer', () => {
    const guide = readFileSync('../docs/getting-started/first-exchange.md', 'utf8');
    const tag = guide.match(/\/releases\/download\/(v\d+\.\d+\.\d+)$/m)?.[1];
    if (!tag) throw new Error('Missing installer tag');
    const pins = Array.from(integrations.matchAll(/\/(?:tree|blob)\/(v\d+\.\d+\.\d+)\//g), match => match[1]);
    expect([...new Set(pins)]).toEqual([tag]);
    const prompts = readFileSync('command-examples.json', 'utf8');
    for (const label of ['operator SDK and CLI', 'source root', 'Go source', 'Go CLI and jq']) {
      expect(prompts).toContain(`${tag} ${label}`);
    }
  });

  it('links the runtime architecture to the current MCP catalog', () => {
    const architecture = readFileSync('../docs/architecture/go-runtime-rfc.md', 'utf8');
    const count = reference.match(/(\d+) live tools/)?.[1];
    if (!count) throw new Error('Missing live catalog count');
    expect(architecture).toContain(`[${count} tools](../reference/cli-and-mcp.md#complete-live-mcp-tool-catalog-${count}-tools)`);
  });

  const release = process.env.DOCS_RELEASE_TAG;
  if (release) {
    it('matches the installed MCP catalog to the signed release tag, excluding source-only tools', () => {
      expect(release).toMatch(/^v\d+\.\d+\.\d+$/);
      const raw = execFileSync('git', ['show', release + ':operations.spec.json'], { cwd: '..', encoding: 'utf8' });
      const manifest: unknown = JSON.parse(raw);
      if (!manifest || typeof manifest !== 'object' || !('operations' in manifest) || !Array.isArray(manifest.operations)) {
        throw new Error('Missing tagged operation list');
      }
      const names = manifest.operations.map((op: unknown): string => {
        if (!op || typeof op !== 'object' || !('mcp' in op) || !op.mcp || typeof op.mcp !== 'object' ||
            !('name' in op.mcp) || typeof op.mcp.name !== 'string') throw new Error('Invalid tagged MCP tool');
        return op.mcp.name;
      });
      const rows = reference.split('| Category |')[1]?.split('\n\n')[0] ?? '';
      const installed = rows.split('\n').filter(row => row.startsWith('| **') && !row.startsWith('| **Source only'))
        .flatMap(row => Array.from(row.replace(/\([^()]*\)/g, '').matchAll(/`([^`]+)`/g), match => match[1]));
      expect(installed.sort()).toEqual(names.sort());
      expect(reference).toContain(`${release} exposes ${names.length} tools`);
      expect(reference).toContain(`${names.length} released MCP tools`);
    });
  }

  it('keeps the Go build and thin plugin distinct from the published release ledger', () => {
    for (const source of [root, pkg, forge, plugin, claude, codex, antigravity, spi, __PLUGIN_META__]) {
      expect(source.version).toBe(site.version);
    }
    const runtime = readFileSync('../internal/version/version.go', 'utf8');
    expect(runtime.match(/^\s*Version\s*=\s*"([^"]+)"/m)?.[1]).toBe(site.version);
    expect(site.marketplace).toBe(deploy.marketplace);
    expect(site.repository).toBe(deploy.repository);
    const guide = readFileSync('../docs/getting-started/first-exchange.md', 'utf8');
    const releases = readFileSync('../docs/reference/releases.md', 'utf8');
    const published = guide.match(/\/releases\/download\/(v\d+\.\d+\.\d+)$/m)?.[1];
    if (!published) throw new Error('Pin a stable release in the install guide');
    if (process.env.DOCS_RELEASE_TAG) expect(published).toBe(process.env.DOCS_RELEASE_TAG);
    if (process.env.DOCS_RELEASE_CHECKSUM) {
      expect(guide).toContain(process.env.DOCS_RELEASE_CHECKSUM + '  checksums.txt');
    }
    for (const page of ['reference/cli-and-mcp', 'getting-started/remote-connection', 'architecture/developer-integrations', 'architecture/web-ui']) {
      const introduction = readFileSync(`../docs/${page}.md`, 'utf8').split('\n## ')[0];
      expect(introduction, page).toContain(published);
    }
    expect(guide).toContain(`${site.repository}/releases/download/${published}`);
    expect(guide).toContain(`archive="agent-bus_${published.slice(1)}_`);
    expect(releases).toContain(`${site.repository}/releases/tag/${published}`);
    expect(site.releases.map(({ version }) => version)).toContain(published.slice(1));
    expect(integrations).toContain(`--save-exact ${packageName}@${published.slice(1)}`);
    expect(integrations).toContain(`import { OperatorClient } from '${packageName}'`);
    expect(integrations).toContain(`import { openOperatorProcess } from '${packageName}/node'`);
    // The next build may precede publication. Match the launcher at the documented tag.
    if (published === __PLUGIN_META__.tag) {
      const launcher = readFileSync('../plugins/agent-bus/scripts/locate-binary.mjs', 'utf8');
      const minimum = launcher.match(/const MIN_BINARY_VERSION = "([^"]+)"/)?.[1];
      expect(releases).toContain(`at least **v${minimum}**`);
    }
  });

  it('type-checks the team example against the operator SDK', () => {
    const example = Array.from(integrations.matchAll(/```ts\n([\s\S]+?)\n```/g), (match) => match[1])
      .find((code) => code?.includes(`from '${packageName}/team'`));
    if (!example) throw new Error('Missing TypeScript team example');
    const teamExport = sdk.match(/['"]\.\/team['"]:\s*\{([^}]+)\}/)?.[1];
    expect(teamExport).toMatch(/types:\s*['"]\.\/team-contract\.d\.ts['"]/);
    expect(teamExport).toMatch(/import:\s*['"]\.\/team-contract\.js['"]/);
    expect(integrations).toContain('operator contract `' + OPERATOR_CONTRACT_VERSION + '`');
    expect(integrations).toContain(TEAM_ACTIVITY_URI);
    for (const tool of Object.values(TEAM_TOOLS)) expect(integrations).toContain('`' + tool + '`');

    // Compile in memory. Pull requests can change the SDK before the package is published.
    const file = resolve('team-example.ts');
    const options: ts.CompilerOptions = {
      noEmit: true, strict: true, noUncheckedIndexedAccess: true, noImplicitOverride: true,
      exactOptionalPropertyTypes: true, verbatimModuleSyntax: true,
      target: ts.ScriptTarget.ES2023, module: ts.ModuleKind.NodeNext, types: ['node'],
      paths: {
        [packageName]: [resolve('../ui/server/operator-client.ts')],
        [`${packageName}/team`]: [resolve('../ui/server/team-contract.ts')],
      },
    };
    const host = ts.createCompilerHost(options);
    const read = host.readFile;
    host.readFile = (path) => path === file ? example : read(path);
    const program = ts.createProgram([file], options, host);
    const errors = ts.getPreEmitDiagnostics(program);
    expect(errors.map((error) => ts.flattenDiagnosticMessageText(error.messageText, '\n'))).toEqual([]);
  }, 15000);

  it('keeps the homepage catalog in sync with the runtime-checked reference', () => {
    const totals = reference.match(/(\d+) released MCP tools, (\d+) subscribable resources, (\d+) URI templates/);
    if (!totals) throw new Error('Missing MCP catalog counts');
    const [, toolCount, resources, templates] = totals;
    const summary = site.capabilities.find(({ kind }) => kind === 'mcp')?.summary;
    const source = reference.match(/(\d+) live tools/);
    if (!source) throw new Error('Missing source catalog count');
    expect(summary).toContain(`for ${source[1]} tools`);
    expect(summary).toContain(`${toolCount} tools, ${resources} subscribable resources and ${templates} URI templates`);
  });

  it('matches enabled slash commands and the exact MCP environment allowlist', () => {
    const commands = readdirSync('../plugins/agent-bus/commands')
      .filter((name) => name.endsWith('.md')).map((name) => '/' + name.slice(0, -3)).sort();
    expect(site.capabilities.filter((item) => item.kind === 'command').map((item) => item.name).sort()).toEqual(commands);
    expect(Array.from(reference.matchAll(/^\| `(\/bus[\w-]*)` \|/gm), (item) => item[1]).sort()).toEqual(commands);
    const envTable = reference.split('## 5. Environment Variables')[1]?.split('\n### ')[0] ?? '';
    const names = Array.from(envTable.matchAll(/`([A-Z][A-Z0-9_]+)`/g), (item) => item[1]);
    expect(names.sort()).toEqual([...tools.mcpServers['agent-bus'].env_vars].sort());
  });

  it('describes the provider contracts and messaging version in the example', () => {
    expect(pluginSPI).toEqual(spi);
    for (const provider of spi.provides) expect(integrations).toContain(provider.contract);
    const messaging = spi.provides.find((item) => item.contract === 'agent-messaging@1');
    expect(integrations).toContain(`contractVersion:"${messaging?.contractVersion}"`);
    expect(integrations).toContain(`spi:"${spi.spiVersion}"`);
    for (const feature of messaging?.features ?? []) expect(integrations).toContain('`' + feature + '`');
  });
});
