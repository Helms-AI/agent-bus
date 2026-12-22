import fs from 'node:fs';
import crypto from 'node:crypto';
import path from 'node:path';
import { fileURLToPath } from 'node:url';
import { HARNESS_ADAPTERS, collectHarnessEnvVars } from '../lib/identity-host.mjs';

const root = fileURLToPath(new URL('../', import.meta.url));

function walk(dir) {
  return fs.readdirSync(path.join(root, dir), { withFileTypes: true }).flatMap((entry) => {
    const rel = `${dir}/${entry.name}`;
    return entry.isDirectory() ? walk(rel) : [rel];
  });
}

function readManifestVersion(rel) {
  const data = JSON.parse(fs.readFileSync(path.join(root, rel), 'utf8'));
  if (typeof data.version !== 'string' || !data.version) {
    throw new Error(`${rel} is missing a valid version field`);
  }
  return data.version;
}

const manifests = ['package.json', '.claude-plugin/plugin.json', '.codex-plugin/plugin.json'];
const versions = Object.fromEntries(manifests.map((rel) => [rel, readManifestVersion(rel)]));
const uniqueVersions = new Set(Object.values(versions));
if (uniqueVersions.size !== 1) {
  const details = Object.entries(versions).map(([rel, v]) => `${rel}=${v}`).join(', ');
  throw new Error(`Manifest version mismatch: ${details}`);
}
const version = versions['package.json'];

const hash = crypto.createHash('sha256');
const runtimeFiles = [
  'package.json',
  'scripts/agent-bus',
  ...walk('lib').filter((file) => file.endsWith('.mjs')),
].sort();
for (const file of runtimeFiles) {
  hash.update(`${file}\0`).update(fs.readFileSync(path.join(root, file))).update('\0');
}

const launch = fs.readFileSync(path.join(root, 'scripts/mcp-launch.cjs'), 'utf8');
const harnessSessionVars = collectHarnessEnvVars(HARNESS_ADAPTERS, { includeSession: true, includePluginRoots: false });
const harnessPluginRootVars = collectHarnessEnvVars(HARNESS_ADAPTERS, { includeSession: false, includePluginRoots: true });
const envVars = [...new Set([
  'AGENT_BUS_HOST',
  'AGENT_BUS_SESSION_ID',
  'AGENT_BUS_ADDRESS',
  'AGENT_BUS_SESSION_TITLE',
  'AGENT_BUS_REPOSITORY',
  'AGENT_BUS_CONNECTION_ID',
  ...harnessSessionVars,
  'XDG_CONFIG_HOME',
  'XDG_STATE_HOME',
  'XDG_DATA_HOME',
  'AGENT_BUS_AGENT',
  'AGENT_BUS_CONFIG',
  'AGENT_BUS_PROFILE',
  'AGENT_BUS_COMMUNICATION_STYLE',
  'AGENT_BUS_CONTEXT_DETAIL',
  'AGENT_BUS_ROOT',
  'AGENT_BUS_PROJECT_SCOPE',
  'AGENT_BUS_NO_PROJECT_CONFIG',
  'AGENT_BUS_VERSION',
  'AGENT_BUS_PLUGIN_ROOT',
  'HARNESS_SPI_HOME',
  ...harnessPluginRootVars,
  'PLUGIN_ROOT',
  'SLACK_BOT_TOKEN',
  'SLACK_APP_TOKEN',
  'AGENT_BUS_NATS_USER',
  'AGENT_BUS_NATS_PASSWORD',
  'AGENT_BUS_NATS_TOKEN',
  'AGENT_BUS_NATS_CREDS',
])];

const config = {
  mcpServers: {
    'agent-bus': {
      type: 'stdio',
      command: 'node',
      args: ['-e', launch, version, hash.digest('hex')],
      env_vars: envVars,
    },
  },
};

const body = JSON.stringify(config, null, 2) + '\n';
const file = path.join(root, '.mcp.json');
if (process.argv.includes('--check')) {
  if (fs.readFileSync(file, 'utf8') !== body) {
    throw new Error('Regenerate the Agent Bus MCP manifest (node scripts/build-mcp-manifest.mjs)');
  }
} else {
  fs.writeFileSync(file, body);
}
