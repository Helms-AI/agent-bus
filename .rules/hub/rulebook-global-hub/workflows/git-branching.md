---
description: "Git branching strategy and Conventional Commits rules for automated releases"
mode: always
priority: 20
---

# Git Branching and Conventional Commits

- Keep `main` always green and releasable; pushing or merging to `main` triggers automated marketplace vendoring and Cloudflare website deployment.
- Develop changes on short-lived branches named `feat/<slug>`, `fix/<slug>`, `docs/<slug>`, `refactor/<slug>`, or `chore/<slug>`, and squash-merge pull requests into `main`.
- Follow Conventional Commits for commit subjects and squash PR titles:
  - `feat:` minor release · `fix:`, `perf:`, `revert:` patch release · `feat!:` or `BREAKING CHANGE:` major release.
  - `docs:`, `chore:`, `ci:`, `test:`, `refactor:` do not force a version bump on their own.
- Never force-push `main` or rewrite published release tags.
