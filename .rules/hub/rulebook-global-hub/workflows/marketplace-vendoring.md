---
description: "How plugins vendor into ryanhelms/marketplace via shared GitHub workflows"
mode: on-demand
---

# Marketplace Vendoring Workflow

- Call `ryanhelms/marketplace/.github/workflows/release-plugin.yml@main` (or `vendor.yml@main`) on `push` to `main`.
- Pass `app-private-key: ${{ secrets.APP_PRIVATE_KEY }}` (from the `marketplace-vendoring` GitHub App).
- Never commit `dist/` in the source repo if CI builds it; `vendor.mjs` builds, tests, strict-validates, strips `version` from the vendored `.claude-plugin/plugin.json`, writes `.vendored-from`, and opens a PR in `ryanhelms/marketplace`.
- Wait for `guard` checks on the vendor PR before merging; merging triggers `release.yml` on `ryanhelms/marketplace`.
