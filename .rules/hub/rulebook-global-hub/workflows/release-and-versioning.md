---
description: "How to bump plugin and website versions in lockstep and release cleanly"
mode: on-demand
---

# Release and Lockstep Versioning

When preparing a release for a plugin repository:

1. Bump the SemVer version identically across every manifest present in the repo:
   - `.claude-plugin/plugin.json`
   - `.codex-plugin/plugin.json` (if present)
   - `.antigravity-plugin/plugin.json` (if present)
   - `package.json` (if present)
   - `site/package.json` and `site/plugin.site.json` (if a companion website exists)
2. Ensure `site/vite.config.ts` resolves the displayed website version directly from `../.claude-plugin/plugin.json` (or `VITE_PLUGIN_VERSION`) and emits `dist/version.json`.
3. Run tests, `claude plugin validate --strict .`, `node .rules/sync.mjs --check`, and `npm --prefix site run build` before merging to `main`.
4. Merge to `main`: CI automatically vendors the new version to `ryanhelms/marketplace` (when version differs from `.vendored-from`) and deploys the version-tagged static website to Cloudflare.
