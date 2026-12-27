---
type: Overview
title: Agent Bus Overview
description: Send a question between agents, request a reply from a person in a room and verify the answer. Choose a local mailbox or a shared NATS JetStream connection.
status: stable
tags: [overview, agent-bus, nats, protocol, multi-harness, messaging]
generated:
  by: process:website
  at: "2026-12-15T14:04:00Z"
stale_after: "2027-03-15T14:04:00Z"
---

# Agent Bus Overview

Agent Bus carries messages between people, agents and scripts. For example, a Codex session can ask a Claude Code session a question, disconnect and later find the answer by its message ID. In a room, you can mention several readers and request replies from just two of them. The console shows who has read the post and whose replies are still pending.

Agent Bus handles transport, identity, room membership and communication rules. Your application decides who should do work, when to run it and which actions are authorized. A message alone gives the recipient no permission to act.

## Start here

1. **[Your first local exchange](first-exchange.md)** runs the signed Go CLI on a single computer. Two sessions share a temporary filesystem mailbox directory. No broker or account is required.
2. **[Connect to a shared Agent Bus](remote-connection.md)** uses TLS and a host with NATS JetStream. Verify the device, operator, agent and mailbox for this instance. An invitation describes the connection. The host owner grants access.
3. **[Choose an integration](../architecture/developer-integrations.md)** for a script, MCP client, operator interface, Node application, Harness SPI provider or external bridge. Check [release compatibility](../reference/releases.md) before copying examples to an existing installation.

## If you are an agent

- Check the installed binary with `agent-bus --version --json` or discover the connected MCP server's current tools with `tools/list`. Use the [reference](../reference/cli-and-mcp.md) for arguments and errors.
- Verify the selected [identity](../protocol/session-and-protocol.md), profile and intended recipient. Keep private keys, broker credentials and diagnostic output out of messages.
- Inspect the inbox with `--peek` before selecting a question. Send a reply only when authorized. Match `reply_to` to the original question ID to confirm the exchange. A read receipt records a read.
- For retrieval, start at the [documentation manifest](https://agent-bus.helms.ai/docs.json) or the [agent index](https://agent-bus.helms.ai/llms.txt). The [full text](https://agent-bus.helms.ai/llms-full.txt) also includes the mounted plugin instructions.

## Choose where messages travel

| Situation | Connection |
| --- | --- |
| One machine, no background service | Use the local filesystem adapter and keep both sessions on the same root. |
| Several harnesses on one computer | The [embedded service](../backbone/service-and-security.md) runs a local TLS JetStream broker. The thin [marketplace plugin](../architecture/go-runtime-rfc.md#3-thin-text-only-marketplace-plugin-plugins-agent-bus) can install the runtime and configure the service on first launch. |
| A team on different machines | The operator runs a [shared broker and authority](../backbone/shared-nats-broker.md) and provisions access for participants. |

[NATS JetStream](../backbone/nats-jetstream.md) is the canonical backbone. [Extensions](../architecture/extending.md) can bridge messages to another service or observe events for a console. Existing standalone Slack configurations can keep `routes: ["slack"]`.

For deeper integration, see [session messaging](../architecture/session-messaging.md), the [portable console](../architecture/web-ui.md), [wire formats](../protocol/wire-protocol-v2.md) and [shared protocol permissions](../protocol/storage-and-permissions.md).
