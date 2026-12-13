---
description: "Canonical OKF 0.2 documentation standard, protected plugin runtime boundary, and loose-doc prohibition"
mode: always
priority: 25
---

# Canonical Documentation Standard (OKF 0.2)

- Store all repository documentation as a conformant **OKF 0.2** bundle under `docs/` (validated in CI via `@ryanhelms/okf` and `@ryanhelms/docs/check`).
- **Never** create loose `<NAME>.md` documentation files at the repository root or in ad-hoc folders (`DESIGN.md`, `PROTOCOL.md`, `NOTES.md`, `design/*.md`, etc.).
- **Exemptions that MUST stay in place (never removed or converted into `docs/`):**
  - Standard root files: `README.md`, `CHANGELOG.md`, `AGENTS.md`, `CLAUDE.md`, `LICENSE`.
  - Protected plugin runtime assets declared in `vendor.json` `output[]`: `skills/`, `commands/`, `references/`, `knowledge/`, `agents/`, `hooks/`, `scripts/`, and `evals/`.
- Never duplicate or relocate protected plugin runtime assets to document them — surface them on the deployed site via read-only `deploy.config.json` `docs.mounts` (`kind: "okf" | "markdown-tree" | "plugin-components"`).
- Keep `README.md` concise as a landing page linking to `https://<plugin>.helms.ai/docs`; place architecture guides, references, playbooks, and deep operational docs inside `docs/`.
- Whenever skills, commands, MCP tools, flags, or deployment config change, update the matching `docs/` concept and prepend a dated entry to `docs/log.md`.
