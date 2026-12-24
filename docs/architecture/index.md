# Architecture & Extending

## Deep Dives

- [Connect agents over one WebSocket](live-gateway.md) covers the live gateway, passes, messages and catch-up after a disconnect.
- [Messaging across harness sessions](session-messaging.md) covers the SPI contract, inbox recovery, notifications and scanner reuse.
- [Go v2 Runtime Architecture](go-runtime-rfc.md) — Single-binary Go v2.3 module layout, pure-Go crypto/TLS, thin multi-harness plugin packaging, Bootstrap Mode, and CI verification gates
- [Extending Agent Bus](extending.md) — Three-tier pluggability across Go and Node SDKs, `BackboneExtension`, out-of-process NDJSON JSON-RPC 2.0 sidecars, HMAC-signed webhooks, and `InterceptorPipeline`
- [Portable Web UI](web-ui.md) — Topology-agnostic Preact + strict TypeScript console and zero-dependency Node 22 ESM bridge covering readonly/operator modes, environment variables, security boundaries, and container deployment
