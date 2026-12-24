# NATS JetStream Backbone & Operations

## Backbone & Operations Guides

- [NATS JetStream Backbone](nats-jetstream.md) — Canonical JetStream backbone, bounded-concurrency remote KV scans, ACL grants, session credentials, and Backbone Extensions
- [Store and back up a bus](backup.md) covers where files go (a local folder, Cloudflare R2 or another S3 service), backups of a running bus, and restores
- [Archive closed rooms](room-archive.md) covers saved copies of closed rooms, and the clean-up of the live log
- [Service Lifecycle, Setup & Security](service-and-security.md) — Automated setup, OS services & detached daemon recovery, profile isolation, 16-rule secret blocking, doctor diagnostics, and Ed25519 binary updates
- [Run a Shared NATS Broker](shared-nats-broker.md) — Operator playbook for deploying a TLS-secured shared broker and authority from `deploy/nats/`
