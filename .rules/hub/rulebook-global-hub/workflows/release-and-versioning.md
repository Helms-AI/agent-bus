---
description: "How to bump plugin and website versions in lockstep and release cleanly"
mode: on-demand
---

# Release and Lockstep Versioning

When preparing a release for a plugin repository:

1. For Forge-managed plugins, follow `forge-release` throughout. Check deployment configuration and access, run `forge-audit` with strict validation, check docs and dependency drift, and use the Forge version bump to update the manifests together. Update affected documentation and `docs/log.md` with the change.
2. Keep the same SemVer version across every manifest present in the repo:
   - `.claude-plugin/plugin.json`
   - `.codex-plugin/plugin.json` (if present)
   - `.antigravity-plugin/plugin.json` (if present)
   - `package.json` (if present)
   - `site/package.json` and `site/plugin.site.json` (if a companion website exists)
3. Run repository tests, strict validation of the staged plugin and Rulebook projection checks where configured. For a companion site, type-check, test, validate deployment settings and build. Confirm `dist/version.json` matches the plugin version.
4. Merge the source PR into protected `main` only after required checks and reviews pass. Keep pre-commit hooks active and never bypass branch protections.
5. For plugins distributed through `Helms-AI/marketplace`, follow the separate marketplace vendoring PR through review, merge and release. For configured Cloudflare sites, verify the deployment run, HTTPS assets and live `version.json` against the merged revision.
