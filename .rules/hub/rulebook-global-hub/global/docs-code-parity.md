---
description: "Keep OKF 0.2 documentation, code examples, and site/plugin.site.json synchronized with real architecture and code"
mode: always
priority: 22
---

# Code-to-Docs & Site Parity

- Every change to plugin architecture, CLI commands/flags, MCP tools, skills, commands, agents, configuration schemas, install instructions, or release versions **must** update the matching `docs/` OKF 0.2 concept(s), `docs/log.md`, and `site/plugin.site.json` in the **same commit**.
- Never invent or leave stale CLI flags, MCP tool names, environment variables, file paths, or version numbers in docs or `site/plugin.site.json`; verify every example against the current codebase before committing.
- Keep `site/plugin.site.json` (`version`, `headline`, `summary`, `harnesses`, `capabilities`, `quickstart`, `releases`) in lockstep with `.claude-plugin/plugin.json` and `CHANGELOG.md`.
- Maintain accurate relative `.md` cross-links inside `docs/` so the Knowledge Graph and Local Graph stay connected with zero broken references.
- Update `generated.at` / `stale_after` frontmatter on edited concepts and prepend a dated `## YYYY-MM-DD` entry to `docs/log.md`.
