import fs from 'node:fs';
import path from 'node:path';
import react from '@vitejs/plugin-react';
import { pluginDocs } from '@helms-ai/docs/vite';
import { defineConfig } from 'vitest/config';
import { resolveVersionMeta } from './scripts/resolve-version.mjs';

const versionMeta = resolveVersionMeta(import.meta.dirname);

function pluginVersionArtifactPlugin() {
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

export default defineConfig({
  plugins: [
    react(),
    pluginDocs({
      siteDir: import.meta.dirname,
      pluginName: versionMeta.name,
      version: versionMeta.tag,
    }),
    pluginVersionArtifactPlugin(),
  ],
  define: {
    __PLUGIN_META__: JSON.stringify(versionMeta),
  },
  test: {
    environment: 'jsdom',
    globals: true,
    setupFiles: ['./src/test-setup.ts'],
  },
});
