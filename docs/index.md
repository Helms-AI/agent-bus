---
okf_version: "0.2"
---

# Agent Bus Documentation

## Guides

- [Getting Started](getting-started/index.md) — Overview of the v2.8.2 single-binary Go transport, ISO 24495-1:2023 Plain English enforcement, 5 deployment topologies, multi-harness plugin, and documentation map

## Backbone & Operations

- [NATS JetStream Backbone & Operations](backbone/index.md) — Embedded and external TLS JetStream brokers, OS service lifecycle, secret blocking, signed updates, ACL grants, and Backbone Extensions

## Protocol, Wire Format & Identity

- [Session Identity, Wire v2 & Signed Protocol](protocol/index.md) — Human operator vs AI agent identity, viewing presence, typed Protobuf v2 wire framing, signed protocol bundles, route/codec switching, and storage ACLs

## Architecture & Extensibility

- [Architecture & Extending](architecture/index.md) — Go v2.3 runtime package layout, thin multi-harness plugin, three-tier pluggability, out-of-process JSON-RPC sidecars, signed webhooks, interceptors, and the Portable Web UI

## Reference

- [CLI, MCP & Slash Commands Reference](reference/index.md) — Complete CLI subcommands, exit codes, 105 in-process MCP tools in the development build, subscribable resources, URI templates, slash commands, and environment variables
