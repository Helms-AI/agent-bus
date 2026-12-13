---
description: "Never commit credentials, account IDs, or private hosts into public repositories"
mode: always
priority: 15
---

# Secrets and Public Repository Hygiene

- Never commit API tokens, GitHub App private keys, `.env` files, or Cloudflare `account_id` values into public repositories.
- For Helms plugin websites, keep deployment credentials in GitHub Actions secrets. Limit shared credentials to the selected sites. Keep personal and organization credentials separate. Inspect secret names only and never include values in chat, logs or files.
- Never reference private lab domains, internal IP ranges, or private-only infrastructure in public plugins or templates.
- Verify downloaded CI tools and release binaries against pinned SHA-256 checksums or detached signatures.
