---
description: "Publish plugins through reviewed pull requests in Helms-AI/marketplace"
mode: on-demand
---

# Marketplace Vendoring Workflow

- For Forge-managed plugins, follow `forge-release`. After the source PR merges to protected `main`, the local `.github/workflows/vendor.yml` calls `Helms-AI/marketplace/.github/workflows/vendor.yml@main`. Keep the marketplace GitHub App grant separate from deployment access.
- Keep CI-built `dist/` out of source control. If `.vendored-from` already records the version, expect no new PR. Otherwise verify the build, tests and strict validation, then check the generated marketplace PR against the source revision and version.
- Wait for `guard`, all other required checks and required reviews before merging the vendor PR. Never bypass branch protections. Verify the marketplace `release.yml` run and published plugin provenance. Keep `@ryanhelms` as the catalog alias.
