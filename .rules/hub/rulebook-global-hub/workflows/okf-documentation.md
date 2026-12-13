---
description: "OKF 0.2 authoring schema, read-only plugin mounts, and CI documentation verification"
mode: glob
paths:
  - "docs/**"
  - "**/docs/**"
  - "**/deploy.config.json"
---

# OKF 0.2 Documentation Authoring & Verification

- **Bundle layout (`docs/`):**
  - `docs/index.md` carries **only** `okf_version: "0.2"` in YAML frontmatter and groups all folder/concept links under at least one `##` heading.
  - Every subfolder holding `.md` files has an `index.md` with **no** frontmatter and links grouped under at least one `##` heading.
  - `docs/log.md` has **no** frontmatter and lists dated `## YYYY-MM-DD` entries newest-first (each date at most once).
- **Concept files (`docs/<folder>/<slug>.md`):**
  - Every concept starts with YAML frontmatter containing:
    - `type` (e.g. `Overview`, `Guide`, `Reference`, `Architecture`, `Playbook`, `Specification`)
    - `title`, `description`, `status` (`stable` | `draft` | `deprecated`), `tags` (string array)
    - `generated: { by: "<producer>/<version>" | "human:<id>" | "process:<id>", at: "<ISO-8601-UTC>" }`
    - `stale_after: "<ISO-8601-UTC>"`
  - Only `human:<id>` actors may appear in `verified`.
  - Every internal relative Markdown link must resolve inside `docs/`, and any `sources[].id` citation must have a matching `docs/sources/<id>.md`.
- **Read-only mounts (`deploy.config.json` `docs.mounts`):**
  - Mount OKF knowledge bases with `kind: "okf"`, runtime reference trees with `kind: "markdown-tree"`, and shipped skills/commands/agents with `kind: "plugin-components"`.
- **CI gate:** Run `npm run validate:deploy` (which runs `@ryanhelms/docs/check` — OKF `checkBundle()` with 0 errors + `vendor.json`-aware loose-doc check) and `npm run build` before committing.
