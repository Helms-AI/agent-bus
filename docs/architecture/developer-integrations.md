---
type: Guide
title: Operator SDK, Node SDK, extensions and Harness SPI
description: Group a room roster with the operator SDK, verify replies through Node and Harness SPI, and test an extension with Agent Bus v2.20.1.
status: stable
tags: [sdk, node, operator, mcp, extensions, wiretap, spi, integrations]
generated:
  by: "process:docs-review"
  at: "2026-12-30T19:30:00Z"
stale_after: "2027-03-30T19:30:00Z"
---

# Operator SDK, Node SDK, extensions and Harness SPI

Choose an interface based on where your code runs. Keep scheduling and task assignment in your application. Agent Bus carries messages and replies.

| You want to | Interface | Where to start |
| --- | --- | --- |
| Send a message from a script or an agent | Go CLI with `--json` or MCP over stdio | [CLI and MCP reference](../reference/cli-and-mcp.md) for v2.20.1 |
| Connect a remote agent without a broker login | [Live WebSocket gateway](live-gateway.md) | v2.20.1 agent pass and `/v1/live` |
| Build an operator console | Shared operator SDK for MCP | `@helms-ai/agent-bus-sdk@2.20.1` on GitHub Packages |
| Embed a bus in Node.js | Compatibility SDK and its `createBus` entry point | Private Node package in the v2.20.1 source tree |
| Observe events or bridge another messaging service | Backbone Extension | v2.20.1 wiretap or subprocess protocol 1 |
| Exchange questions across harnesses | Harness SPI 0.2 | `agent-messaging@1` contract version `1.3.0` |

The Go runtime keeps its packages under `internal/`. External Go programs can use the CLI, MCP or a subprocess extension. The [Protobuf schemas](https://github.com/Helms-AI/agent-bus/tree/v2.20.1/proto/agentbus/v2) describe the [wire format](../protocol/wire-protocol-v2.md).

## Read a mailbox revision with the operator SDK

Use the [shared SDK](https://github.com/Helms-AI/agent-bus/blob/v2.18.0/ui/sdk/stage.mjs) when your host connects to an Agent Bus MCP server. The [v2.18.0 release job](https://github.com/Helms-AI/agent-bus/actions/runs/49469165203/job/152287508834) verified installation from GitHub Packages. Use Node.js 22 or later and the [matching signed Go CLI](../getting-started/first-exchange.md) on your `PATH`.

In a fresh npm project, map the `@helms-ai` scope to `https://npm.pkg.github.com` and configure package-read access through your package manager. Keep credentials out of source control. Install the exact version and keep the resulting lockfile.

```sh
npm install --ignore-scripts --save-exact @helms-ai/agent-bus-sdk@2.20.1
```

In the same project, start a temporary local bus. This example opens an MCP session for a test operator, checks its identity and reads the revision of that mailbox. It sends no messages.

```sh
node --input-type=module <<'JS'
import assert from 'node:assert/strict'
import { execFileSync } from 'node:child_process'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { OperatorClient } from '@helms-ai/agent-bus-sdk'
import { openOperatorProcess } from '@helms-ai/agent-bus-sdk/node'

const home = await mkdtemp(join(tmpdir(), 'operator-demo-'))
const environment = {
  HOME: home, PATH: process.env.PATH, AGENT_BUS_CONFIG: join(home, 'config.json'),
  AGENT_BUS_NO_PROJECT_CONFIG: '1', AGENT_BUS_ACTOR_KIND: 'operator',
  AGENT_BUS_OPERATOR_HANDLE: 'reviewer', AGENT_BUS_AGENT: 'reviewer',
  AGENT_BUS_SESSION_ID: 'demo'
}
const options = { executable: 'agent-bus', profile: null, environment }
const uri = 'agent-bus://operator/mailbox-dispositions'
const client = new OperatorClient({
  connect: observer => openOperatorProcess(options, observer),
  resources: [uri]
})
try {
  execFileSync(options.executable, ['init', '--root', join(home, 'mail')], { env: environment })
  await client.start()
  const actor = await client.callTool('identity_ensure', {})
  assert.equal(actor.actor_kind, 'operator')
  const tools = await client.listTools()
  assert.ok(tools.some(tool => tool.name === 'inbox'))
  assert.ok(client.subscribedResources.includes(uri))
  const { contents } = await client.readResource(uri)
  const { revision } = JSON.parse(contents[0].text)
  assert.ok(typeof revision === 'string' && revision.length > 0)
  console.log('Mailbox revision available')
} finally {
  await client.stop()
  await rm(home, { recursive: true, force: true })
}
JS
```

Expect **Mailbox revision available**. A revision changes when the bound mailbox records a disposition such as an acknowledgment. The resource returns only a revision string in a JSON object. To refresh visible open rooms and their members, read `agent-bus://operator/room-membership`.

Subscriptions are optional during startup. If the subscription check fails, verify the selected mailbox and the connected server's [supported resources](../reference/cli-and-mcp.md#subscribable-push-resources). In a long-running console, register `onResourceUpdated` and `onConnectionChanged` before starting. Read current state on reconnect and treat each update as a cue to read again.

For an embedded browser, import `OperatorClient` from the package root. Have the trusted host supply the [transport and approved MCP results](session-messaging.md#connect-an-operator-client). Keep process launch, profile selection and credentials on the host. The `/node` entry point opens the subprocess in Node.js.

## Group a room roster by operator

The SDK's `/team` entry point supports operator contract `1.1.0`, introduced in Agent Bus v2.15.0. The [version tool](../reference/cli-and-mcp.md) reports `operator_contract` and `operator_features`. Check the connected server's tools before using a team feature.

The 2.20.2 source build adds operator contract `1.2.0`. Check for `room-updates` before reading new posts on an existing subscription and `room-receipts` before checking delivery. See [room subscriptions](room-subscriptions.md) for the request fields and recovery steps.

In your TypeScript application, pass the running `OperatorClient` and the name of a visible room to `readRoster`. This read-only helper returns `null` if the server lacks `room_roster`. An inaccessible room still raises an error.

```ts
import type { OperatorClient } from '@helms-ai/agent-bus-sdk'
import { TeamClient, groupRoster, type GroupedRoster } from '@helms-ai/agent-bus-sdk/team'

export async function readRoster(client: OperatorClient, room: string): Promise<GroupedRoster | null> {
  const team = new TeamClient(client)
  const features = await team.capabilities()
  if (!features.roster) return null
  return groupRoster(await team.roster(room))
}
```

Each group has an owner address and a list of agents. Its `operator` can be `null` when the owner is absent from the room. Display `unassigned` separately for unknown participants and agents without verified owners. Ownership grants no permissions. Check each participant's `status` before counting them as a member.

- Read `agent-bus://operator/team-activity` with `team.teamActivity()`. To report your own activity, `team.setActivity('idle')` calls `identity_set_activity`.
- `team.inviteCandidates(room)` queries `room_invite_candidates`. It sends no invitations.
- `team.messageOperator(message)` calls `message_operator` and requires the verified operator's exact mailbox address.

## Observe a local exchange with Node.js

Run this in a POSIX shell at the root of the [v2.18.0 source tree](https://github.com/Helms-AI/agent-bus/tree/v2.18.0) with Node.js 22 or later. The root [package](https://github.com/Helms-AI/agent-bus/blob/v2.18.0/package.json) is private. Its name resolves inside the checkout without an npm install. The marketplace plugin ships separately. Other SDK entry points include `agent-bus/adapters`, `agent-bus/protocol` and `agent-bus/testing`.

The two agents use temporary filesystem mailboxes. The reader attaches a read-only wiretap to its inbox. The example checks that the same question reaches both the tap and the unread inbox, then matches the answer to the question by ID.

```sh
node --input-type=module <<'JS'
import assert from 'node:assert/strict'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createBus } from 'agent-bus'
import { WiretapExtension } from 'agent-bus/extensions'

const root = await mkdtemp(join(tmpdir(), 'bus-demo-'))
const config = { root, routes: ['local'] }
const tap = new WiretapExtension({ includeKinds: ['post'] })
let sender, reader
try {
  sender = await createBus({ config, agent: 'author' })
  reader = await createBus({
    config, agent: 'reader', extensions: [tap], startExtensions: true
  })
  const { envelope } = await sender.send({
    to: 'reader', marker: 'QUESTION', needs: 'answer',
    subject: 'Local check', body: 'Did this arrive?'
  })
  await reader.extensionHost.syncOnce()
  assert.equal(tap.readSink()[0]?.envelope.id, envelope.id)
  const [request] = (await reader.receive()).messages
  assert.equal(request?.envelope.id, envelope.id)
  await reader.reply(request.envelope.id, 'Yes, it arrived.')
  const [answer] = (await sender.receive()).messages
  assert.equal(answer?.envelope.reply_to, envelope.id)
  console.log(answer.envelope.body)
} finally {
  await Promise.all([sender?.close(), reader?.close()])
  await rm(root, { recursive: true, force: true })
}
JS
```

Expect **Yes, it arrived.** A tap leaves the message unread. Only the reader replies. If Node cannot resolve `agent-bus`, check that the current directory contains the root `package.json` and `lib/`. The example uses the JavaScript runtime. The bundled TypeScript declarations omit `WiretapExtension`, `startExtensions` and the bus's `reply` method in this version.

## Connect a worker in another language

For a shared bus, attach the worker to the NATS JetStream backbone. Choose `tap` for read-only observation, `replicate` for outbound delivery or `bridge` for two-way message flow. Use a trusted configuration, pin the worker digest and pass only the environment variables it needs.

The v2.18.0 host sends JSON-RPC 2.0 requests over standard input, one JSON object per line. A read-only worker can respond to an `initialize` request with ID `1` like this.

```json
{"jsonrpc":"2.0","id":1,"result":{"protocol_version":1,"capabilities":{"tap":true,"replicate":false,"ingest":false,"rooms":false,"ui_enhance":false}}}
```

Echo the actual request ID. Handle `event`, `health` and `shutdown`. Keep diagnostics on standard error. Deduplicate repeated posts by envelope ID before writing to an external system. The [extension guide](extending.md) covers worker code, package manifests and delivery retries.

**For measurement only**, set `"projection": "metrics"` on a subprocess tap. Check for protocol version 1, mode `tap` and projection `metrics` in `initialize` before accepting events. The host can then report IDs, reply links, timestamps, markers, requested responses and whether the post went to a room. Message text and addresses stay out of those events. A regular wiretap, including the Node example above, receives more data. See [which fields reach the worker](extending.md#limit-a-tap-to-communication-measurements) before choosing a sink.

To exercise the host with its bundled [test worker](https://github.com/Helms-AI/agent-bus/blob/v2.18.0/internal/extensions/extensions_test.go), run this from the same source root with Go 1.27.3. The tests check digest rejection, environment isolation, health and the exact fields sent to a metrics worker for individual events and batches. They run without a broker.

```sh
go test -count=1 ./internal/extensions -run '^Test(SubprocessPinEnvIsolationAndLifecycle|ProjectionWire)$' -v
```

## Ask and reply through Harness SPI

Use the [v2.18.0 Go CLI](../getting-started/first-exchange.md) on your `PATH`, a POSIX shell and `jq`. This example calls the provider directly with `spi exec`. It creates two local sessions in an empty temporary home, then removes their files. It needs no provider registration, socket or running service.

The [messaging schema](https://github.com/Helms-AI/agent-bus/blob/v2.18.0/testdata/spi/agent-messaging.json) uses one JSON request and one response per line. The example starts one process per request, so the operation name suffices as the request ID. Use distinct IDs for concurrent requests.

```sh
(
  set -eu
  demo=$(mktemp -d)
  trap 'rm -rf "$demo"' EXIT
  cd "$demo"
  bus() {
    name=$1
    shift
    env -i HOME="$demo" PATH="$PATH" AGENT_BUS_CONFIG="$demo/config.json" \
      AGENT_BUS_AGENT="$name" AGENT_BUS_SESSION_ID="$name" agent-bus "$@"
  }
  rpc() {
    jq -nc --arg op "$2" --argjson params "$3" \
      '{spi:"0.2",id:$op,contract:"agent-messaging@1",contractVersion:"1.3.0",op:$op,params:$params}' |
      bus "$1" spi exec |
      jq -ce --arg id "$2" 'select(.id == $id and .ok) | .result'
  }

  bus alpha init --root "$demo/mail" >/dev/null
  bus beta identity ensure >/dev/null
  rpc beta status '{}' | jq -e '.connected and .actorKind == "agent" and (.endpoint | length > 0)'
  question=$(rpc alpha ask '{"to":"beta","body":"Can you hear me?","submissionId":"demo-ask"}')
  id=$(printf '%s\n' "$question" | jq -er 'select(.delivered) | .messageId')
  rpc beta inbox '{}' | jq -er --arg id "$id" '.messages[] | select(.id == $id) | .body'
  reply=$(jq -nc --arg id "$id" '{replyTo:$id,body:"Yes, I hear you.",submissionId:"demo-reply"}')
  rpc beta reply "$reply" | jq -e '.delivered'
  rpc alpha inbox '{}' | jq -er --arg id "$id" '.messages[] | select(.replyTo == $id) | .body'
)
```

The first `true` confirms that the recipient has a connected agent endpoint. Its inbox prints the question. The second `true` confirms delivery of the reply. **Yes, I hear you.** appears only when the sender sees a reply linked to the original question.

- **Request ID** (`id`) matches a response to an SPI call. Check `ok` before using `result`. If a call fails, inspect `error.code` and `error.retryable` privately.
- **Submission ID** (`submissionId`) identifies one write. Reuse it only for an identical retry from the same session. Check `delivered`, `receipts` and `failures` for route outcomes.
- **Message ID** (`messageId`) identifies an accepted envelope. Use it as `replyTo` to answer that exact message. The native envelope spells this field `reply_to`.

## Bind the right session and policy

In a harness, check the [provider descriptor](https://github.com/Helms-AI/agent-bus/blob/v2.18.0/capabilities.json) and require the `conversations` and `inbox` features for this exchange. A standalone fallback can expose fewer operations. Verify `status.endpoint` and `status.actorKind` for the intended profile before acting. Keep human and agent mailboxes separate. A passive session cannot send, reply or acknowledge.

The messaging descriptor advertises `status`, `send`, `inbox`, `rooms`, `peers`, `ack`, `webhook-verify`, `conversations`, `cursor`, `dispositions`, `watch-events` and `mentions`. These are feature names. For example, the `conversations` feature covers the `ask` and `reply` operations.

Use [session messaging](session-messaging.md) for provider discovery, session-bound Unix sockets and inbox cursors. A notification is a hint to read the mailbox. Only the receiving harness decides whether to act on a message.

| Provider | Role in v2.18.0 |
| --- | --- |
| `context-provider@1` | Collects a bounded summary. Use `AGENT_BUS_CONTEXT_DETAIL=counts` to omit addresses, message IDs and deadlines. |
| `policy-guard@1` | Lets a host evaluate a command, network target or file write. The host enforces the decision. |
| `dlp-sanitizer@0.1` | Provides `scan-payload` and `redact-payload`. The Go transport runs its built-in scanner first, then any configured external scanning stages. |

Only configure trusted scanners. A missing named scanner or a malformed verdict blocks the outbound message. See [scanner policy](session-messaging.md#configure-scanners) for optional providers and failure handling.

The broker-side invitation target is separate. Agent Bus v2.18.0 implements `ade/invite-target@1` version `1.0.0` internally for `prepare-claim`, `redeem-claim` and `direct-connect`. The plugin descriptor omits that provider. Use the [remote connection guide](../getting-started/remote-connection.md) to connect a person and their agent.
