---
description: "Keep deployment credentials in GitHub Actions"
mode: always
priority: 15
overrides: "hub/rulebook-global-hub/global/security-no-secrets.md"
---

# Secrets and Public Repository Hygiene

- Never commit API tokens, GitHub App private keys, `.env` files, or Cloudflare `account_id` values into public repositories.
- Use GitHub Actions secrets for deployment. On GitHub Free, grant public sites access through selected organization repositories. Use repository secrets for private or personal sites. Keep each owner's credentials separate. Check for same-name repository overrides before rotating a shared secret.
- Use GitHub's workflow token with package read access. Keep GitHub App keys for synchronization and marketplace publishing separate from deployment. Inspect secret names only. Never put secret values in chat, logs, documents or files.
- Never reference private lab domains, internal IP ranges, or private-only infrastructure in public plugins or templates.
- Verify downloaded CI tools and release binaries against pinned SHA-256 checksums or detached signatures.
