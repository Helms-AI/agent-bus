---
description: "React + Vite + TypeScript plugin website structure, @ryanhelms packages, local deploy config, pre-commit hooks, and version contract"
mode: glob
paths:
  - "site/**"
  - "sites/**"
  - "src/**"
  - "index.html"
  - "vite.config.*"
  - ".npmrc"
  - "package.json"
  - "**/deploy.config.json"
---

# React + Vite Plugin Website Standards

- Depend on `@ryanhelms/tokens`, `@ryanhelms/ui`, and `@ryanhelms/docs` from GitHub Packages (`https://npm.pkg.github.com`) by default; ship `.npmrc` with `@ryanhelms:registry=https://npm.pkg.github.com` and `//npm.pkg.github.com/:_authToken=${NODE_AUTH_TOKEN}`.
- Keep all `@ryanhelms/*` org dependencies synchronized automatically via the repo-local `.github/workflows/sync-ryanhelms-deps.yml` and local `scripts/sync-ryanhelms-deps.mjs` (triggered by `repository_dispatch: ryanhelms-package-published`, daily schedule, and Dependabot).
- Compose plugin sites with `<PluginSiteTemplate />` from `@ryanhelms/ui` and `<DocsBrowser />` + `pluginDocs()` from `@ryanhelms/docs`, exposing a persistent **Documentation** (`/docs`) header link and SPA fallback (`wrangler.jsonc` `not_found_handling: "single-page-application"`).
- Drive plugin copy, install commands, capabilities, and release notes from `plugin.site.json`, and keep all repo-specific deployment and `docs` mount parameters in `deploy.config.json`.
- Name site Vitest test files `*.spec.ts(x)` (never `*.test.ts(x)`) so `claude plugin test .` stays isolated from Vite/jsdom tests.
- Ship `scripts/check-rules.mjs`, `scripts/check-docs-precommit.mjs`, `.githooks/pre-commit`, and `"hooks:install"` so rulebook sync and pre-commit docs checks work identically in standalone and nested `site/` layouts.
- Resolve the displayed plugin version automatically at build time from `VITE_PLUGIN_VERSION` -> `../.claude-plugin/plugin.json` -> `plugin.site.json` -> `package.json`.
- Emit `dist/version.json`, `dist/docs.json`, `dist/docs-index.json`, `dist/docs-data/*.json`, `dist/llms.txt`, and `dist/llms-full.txt` on every build, and display the live version in the header, hero release facts, and footer status bar.
- Keep the site strictly static with zero runtime backend dependencies; verify with `npm run validate:deploy`, `npm run check:rules`, `npm run typecheck`, `npm test`, and `npm run build`.
