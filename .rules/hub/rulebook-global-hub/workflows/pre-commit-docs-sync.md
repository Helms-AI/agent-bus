---
description: "Mandatory Git pre-commit checks enforcing docs-code parity, OKF 0.2 validity, version parity, and rulebook sync"
mode: always
priority: 26
---

# Pre-Commit Docs-Sync & Hygiene Checks

- Every plugin site repository ships a tracked `.githooks/pre-commit` hook (activated via `git config core.hooksPath .githooks` / `npm run hooks:install`) running `scripts/check-docs-precommit.mjs` (chained cleanly with any existing repo pre-commit checks).
- The pre-commit hook enforces four fast staged-aware gates before any commit lands:
  1. **Rulebook projection drift**: runs `.rules/sync.mjs --check` whenever `.rules/` or generated rule projections are staged.
  2. **OKF 0.2 & loose-doc hygiene**: runs the site’s `validate-deploy-config.mjs` (using `@helms-ai/docs/check` for Helms plugin sites) whenever `docs/`, `*.md`, `deploy.config.json`, or `plugin.site.json` are staged.
  3. **Staged code-to-docs parity**: when staged files modify public plugin surfaces (`src/`, `lib/`, `cmd/`, `internal/`, `mcp/`, `skills/`, `commands/`, `agents/`, `.claude-plugin/plugin.json`, `package.json`, `go.mod`, `vendor.json`) without any staged update under `docs/` or `plugin.site.json`, the hook blocks with a checklist of docs/metadata to review.
  4. **Version parity**: when `.claude-plugin/plugin.json` is staged, verifies `site/plugin.site.json` `version` matches it.
- **Never bypass pre-commit checks with `git commit --no-verify`.** Update the affected docs/metadata and re-stage; for pure internal refactors or test-only changes that genuinely have zero documentation impact, acknowledge explicitly via `DOCS_SYNC_OK=1 git commit ...`.
