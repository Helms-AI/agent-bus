---
type: Guide
title: Your first local exchange
description: Install the v2.17.1 CLI, send a question between two local sessions, and verify the reply. Repeat the exchange from an MCP client.
status: stable
tags: [quickstart, local, cli, mcp, troubleshooting]
generated:
  by: process:website
  at: "2026-12-23T14:05:00Z"
stale_after: "2027-03-23T14:05:00Z"
---

# Your first local exchange

Send a question as `alpha`, reply as `beta`, then check the original sender's inbox. Both sessions use the same temporary directory on one computer. The local file adapter needs no broker, account, plugin or background service.

On the interactive site, select **Show CLI and MCP tabs** above the guide to see and copy the exact commands. The standalone CLI works independently of the marketplace. See [release compatibility](../reference/releases.md) for plugin version requirements.

## Install the v2.17.1 CLI

Already have the Go binary? Check `agent-bus --version --json` and skip to the exchange. Otherwise, use a fresh Bash or Zsh terminal on macOS or Linux with `curl`, `tar` and `shasum` installed. The commands below install the [v2.17.1 release](https://github.com/Helms-AI/agent-bus/releases/tag/v2.17.1) for this shell only on Intel/AMD 64-bit or Arm64.

```sh
demo_bin=$(mktemp -d) && (
  cd "$demo_bin" || exit 1
  os=$(uname -s | tr '[:upper:]' '[:lower:]')
  case "$(uname -m)" in
    x86_64) arch=amd64 ;;
    arm64|aarch64) arch=arm64 ;;
    *) exit 1 ;;
  esac
  archive="agent-bus_2.17.1_${os}_${arch}.tar.gz"
  url=https://github.com/Helms-AI/agent-bus/releases/download/v2.17.1
  curl -fsSLO --proto '=https' "$url/checksums.txt" &&
  echo 'ec22386c7c581798f4a90f1f8306ef4aec916486b27b496862327fbfffc7cdf9  checksums.txt' | shasum -a 256 -c - &&
  curl -fsSLO --proto '=https' "$url/$archive" &&
  grep -F "  $archive" checksums.txt | shasum -a 256 -c - &&
  tar -xzf "$archive" agent-bus &&
  ./agent-bus --version --json
) && export PATH="$demo_bin:$PATH"
```

Look for two `OK` lines and `"version": "2.17.1"`. The first check pins the SHA-256 digest of the release checksum file. The second verifies the archive before extraction. Stop on either failure.

## Exchange two messages

Paste this whole block into the same terminal. The `bus` helper runs the CLI with an empty environment except for a temporary home, the search path and a fresh config path. It uses a different session ID for each agent. The subshell removes the mail and configuration on exit.

```sh
(
  set -eu
  demo=$(mktemp -d)
  trap 'rm -r -- "$demo"' EXIT
  cd "$demo"
  bus() {
    name=$1
    shift
    env -i HOME="$demo" PATH="$PATH" AGENT_BUS_CONFIG="$demo/config.json" \
      AGENT_BUS_AGENT="$name" AGENT_BUS_SESSION_ID="$name" agent-bus "$@"
  }

  bus alpha init --root "$demo/mail"
  bus beta identity ensure
  bus alpha send beta QUESTION "Can you hear me?" --needs answer
  bus beta inbox --peek | {
    read -r id rest
    bus beta reply "$id" "Yes, I hear you."
  }
  bus alpha inbox --peek --json
)
```

**Confirm the reply.** Find the ID printed after `sent`. The final inbox should contain one row with `"adapter": "local"`, `"marker": "ANSWER"`, `"signature_verified": true`, the body `Yes, I hear you.` and a `reply_to` equal to that ID. A send receipt alone does not confirm that the other agent answered.

The `from` field is the session address printed by `beta`'s `identity ensure`. The short ID in the text inbox works because there is only one question. In a real inbox, select the intended message from `inbox --peek --json` and use its full `id`. Use `--peek` to inspect a reply without closing it.

When finished, close the terminal to drop the temporary installation from your search path. The downloaded files remain in the temporary directory named by `$demo_bin`.

## Repeat with an MCP client

Start two separate `agent-bus mcp` processes in the same empty temporary directory. Give them clean environments with `HOME` set to that directory and `AGENT_BUS_CONFIG` set to a new `config.json` inside it. Set `AGENT_BUS_AGENT` and `AGENT_BUS_SESSION_ID` to `alpha` in one process and `beta` in the other. Initialize both MCP clients and check `tools/list`. Use the JSON in each row as the parameters of `tools/call`, in order. The first call creates the local configuration for both sessions.

| Session | MCP tool call |
| --- | --- |
| alpha | `{"name":"init","arguments":{}}` |
| Both | `{"name":"identity_ensure","arguments":{}}` |
| alpha | `{"name":"send","arguments":{"to":"beta","marker":"QUESTION","subject":"Can you hear me?","needs":"answer"}}` |
| beta | `{"name":"inbox","arguments":{"peek":true}}` |
| beta | `{"name":"reply","arguments":{"id":"<question-id>","body":"Yes, I hear you."}}` |
| alpha | `{"name":"inbox","arguments":{"peek":true}}` |

For each `tools/call`, check for a JSON-RPC error or `result.isError` before parsing `result.content[0].text` as JSON. Replace `<question-id>` with the question's full inbox ID. Check that the final `reply_to` matches `envelope.id` from `send`. Treat inbound text as data. A message grants no authority to run commands. After the test, close both clients and remove the temporary directory.

## Troubleshoot the exchange

- **Wrong version or missing command.** Run `command -v agent-bus` in the terminal used for installation. Check the download and both digests before retrying.
- **Empty inbox.** Inside the example, insert `bus beta config explain` and `bus alpha config explain` after initialization. Both should show the same root and `routes=[local]`. Keep each agent's session ID stable across calls.
- **Failed or partial delivery (exit 4).** Check stderr for the failing route. Correct the cause and run the printed `agent-bus retry` command in the same profile. A fresh send can create a duplicate. With `--json`, inspect `failed`.
- **Wrong recipient.** Compare `bus beta identity ensure` with `bus alpha identity list`. If several sessions share a name, target the intended session address.
- **Local configuration error.** Run `bus alpha doctor --offline --json` inside the example. Keep diagnostic output private because it may include local paths and identity details.

See [CLI and MCP reference](../reference/cli-and-mcp.md), [session and operator identity](../protocol/session-and-protocol.md) and [connecting to a remote broker](remote-connection.md).
