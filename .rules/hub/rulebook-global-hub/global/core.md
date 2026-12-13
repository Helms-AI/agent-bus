---
description: "Core engineering invariants across plugin and website repositories"
mode: always
priority: 10
---

# Core Engineering Invariants

- Verify builds, tests, and validation commands before reporting completion.
- Keep commits small, focused, and deterministic; never commit build artifacts (`dist/`, `bin/`, `node_modules/`, `.wrangler/`).
- Prefer zero-dependency standard-library Node ESM for plugin launchers, build scripts, and CLI tooling.
- Keep user-facing documentation accurate when flags, manifests, or workflows change.
