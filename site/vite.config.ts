import fs from 'node:fs';
import path from 'node:path';
import react from '@vitejs/plugin-react';
import { pluginDocs } from '@helms-ai/docs/vite';
import type { Plugin } from 'vite';
import { defineConfig } from 'vitest/config';
import { resolveVersionMeta } from './scripts/resolve-version.mjs';

const versionMeta = resolveVersionMeta(import.meta.dirname);

function pluginVersionArtifactPlugin(): Plugin {
  return {
    name: 'plugin-version-artifact',
    transformIndexHtml(html: string) {
      return html.replace(
        '</head>',
        `    <meta name="plugin-name" content="${versionMeta.name}" />\n    <meta name="plugin-version" content="${versionMeta.tag}" />\n    <meta name="plugin-commit" content="${versionMeta.commit}" />\n  </head>`,
      );
    },
    closeBundle() {
      const distDir = path.resolve(import.meta.dirname, 'dist');
      if (!fs.existsSync(distDir)) return;
      fs.writeFileSync(
        path.join(distDir, 'version.json'),
        `${JSON.stringify(versionMeta, null, 2)}\n`,
        'utf8',
      );
    },
  };
}

export default defineConfig(({ isSsrBuild }) => ({
  ssr: { noExternal: [/^@helms-ai\//] },
  plugins: [
    react(),
    pluginDocs({
      siteDir: import.meta.dirname,
      pluginName: versionMeta.name,
      version: versionMeta.tag,
      builtAt: versionMeta.builtAt,
      inlineConcepts: Boolean(isSsrBuild),
    }),
    !isSsrBuild && pluginVersionArtifactPlugin(),
  ],
  define: {
    __PLUGIN_META__: JSON.stringify(versionMeta),
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/test-setup.ts'],
    coverage: {
      provider: 'v8',
      include: ['src/**/*.{ts,tsx}', 'scripts/prerender.tsx'],
      reporter: ['text', 'json-summary', 'json'],
      thresholds: { lines: 96, statements: 96, functions: 96, branches: 96 },
    },
  },
}));
