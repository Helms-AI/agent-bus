---
description: "Multi-harness plugin structure, manifest parity, and strict validation rules"
mode: glob
paths:
  - ".claude-plugin/**"
  - ".codex-plugin/**"
  - ".antigravity-plugin/**"
  - "skills/**"
  - "vendor.json"
  - "scripts/**"
---

# Multi-Harness Plugin Authoring

- Keep `.claude-plugin/plugin.json`, `.codex-plugin/plugin.json`, and `.antigravity-plugin/plugin.json` versions and descriptions in sync; verify parity in CI.
- Include `name`, `version`, `description`, `author`, `repository`, `homepage`, `license`, and `keywords` in `.claude-plugin/plugin.json`.
- Prefix MCP server names with the plugin name to avoid global collisions across harnesses.
- Keep `vendor.json` explicit: list only runtime paths in `output`, never include `bin/` (rejected by claude.ai), tests, or `site/`.
- Run `claude plugin validate --strict .` in CI and ensure `README.md` includes the one-step marketplace install command (`/plugin install <name> --marketplace ryanhelms/marketplace`).
