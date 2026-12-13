---
description: "Self-contained local Cloudflare Workers Static Assets deployment and pre-deploy config validation"
mode: glob
paths:
  - "**/wrangler.jsonc"
  - "**/deploy.config.json"
  - ".github/workflows/**"
---

# Local Cloudflare Workers Static Assets Deployment

- Keep the deployment and dependency workflows, Dependabot configuration and setup scripts in the site repository. Preserve custom Worker routes, bindings and post-deployment steps.
- Before the first release, use `configure-deploy` to replace placeholders and set `configured: true`. Check the repository, Worker, routes and version against `deploy.config.json`, `wrangler.jsonc`, `plugin.site.json` and the package and plugin manifests. Never hardcode account IDs or tokens.

## Helms plugin sites on GitHub

- On GitHub Free, share `CLOUDFLARE_API_TOKEN` and `CLOUDFLARE_ACCOUNT_ID` with selected public repositories in the organization. Use repository Actions secrets for private or personal sites. Keep `setup-github-deploy.mjs` and `validate-deploy-config.mjs --check-secrets` read-only. Confirm the secret names available to this repository without retrieving values. Resolve missing access and same-name repository overrides with the owner before deploying.
- Grant the consuming repository Read access in each GitHub package’s Actions settings. Use `github.token` with `packages: read` during installation. Dependabot uses the same package grants for GitHub Packages. Keep synchronization and marketplace GitHub App keys separate from Cloudflare credentials.
- Validate configuration, rulebook projections and documentation, then type-check, test and build without deployment credentials. The starter only builds. For configured sites, publish the verified artifact from a separate job on `main`. Limit Cloudflare credentials to the Wrangler step.
- Tag each release with the plugin version and short commit SHA. Verify the workflow result, live `version.json`, HTTPS page and assets against the approved revision.
