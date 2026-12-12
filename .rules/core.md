---
description: "Core transport-only mission and hard non-goal scope boundaries keeping agent-bus free of task, planner, sandbox, or schema creep"
mode: always
priority: 10
---

# Agent Bus Scope & Trajectory Guardrails

`agent-bus` is strictly an **Inter-Agent Communication Transport, Room/Barrier Coordinator, and Backbone Extension Runtime** (single-binary Go + NATS JetStream + zero-dep Node local fallback). Reject non-transport scope creep:
- **Not a ticket tracker, roadmap planner, or workflow scheduler**: External roadmap and workflow engines attach via `SubprocessExtension` (`lib/extensions/`) or `agent-messaging@1`.
- **Not a Contract IDL compiler, general IoC registry, or TCK runner**: Integrate capabilities (`agent-messaging@1`, `policy-guard@1`, `dlp-sanitizer@0.1`, `context-provider@1`) via Harness SPI descriptors without duplicating registry or codegen tooling.
- **Not a container, VM, or OS execution sandbox**: Enforce fast transport payload/command gates while leaving disposable runtime isolation to dedicated sandbox tools.
- **Not an LLM task planner, model router, or RAG store**: Move envelopes, presence, barriers, and records without embedding reasoning loops or vector indexing.
- **Not a cross-harness rule compiler**: Delegate `AGENTS.md` and policy projection to canonical Rulebook tooling.
- **Trajectory litmus test**: Every feature must move, route, barrier-synchronize, audit, or bridge messages; build task planners, sandboxes, and schema compilers outside `agent-bus`.
