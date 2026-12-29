---
type: Playbook
title: Run a Shared NATS Broker
description: Operator playbook for deploying a shared TLS NATS JetStream broker and messaging authority from deploy/nats/ and connecting multi-machine Agent Bus clients.
status: stable
tags: [nats, deployment, tls, docker, broker, playbook]
generated:
  by: process:engineering
  at: "2026-12-29T15:33:00Z"
stale_after: "2027-03-29T15:33:00Z"
---

# Run a Shared NATS Broker for Agent Bus

Guests can start with [Connect to a shared Agent Bus](../getting-started/remote-connection.md). This playbook covers the host side.

The `deploy/nats/` directory in the repository (`spec.example.json`, `make-certs.sh`, `render.mjs`, `docker-compose.yml`) starts one TLS-secured NATS JetStream broker with a private CA, least-privilege per-role logins, and a Messaging Authority container. Use this deployment when two or more humans or agents on different machines share one bus. The Compose example uses the Node authority. The private project host below uses the Go runtime.

The broker configuration is rendered from a small JSON spec so every login receives the exact least-privilege permissions defined in `internal/natsutil/grants.go` and `lib/nats-grants.mjs` (also inspectable live via the `nats_grants` MCP tool). `test/nats-broker-config.test.mjs` verifies generated configurations against a live TLS broker.

## Start a private project host

The v2.19.0 Go runtime includes a single-project host for a maintainer and local agents. It runs JetStream and the messaging authority on loopback. Use `agent-bus version` and check `agent-bus --help` for `host`, `invite accept` and `invite pickup`. Clients on 2.10.0 can use the [single-profile flow](#invite-a-person-and-their-agents) with `invite join`.

Save the following descriptor as `host.json` in a private directory outside the checkout. This is the format in `deploy/onboarding/host.example.json`. Change the names before setup. For the optional gateway, replace `collaboration.example.org` with this machine's Tailscale DNS name without its trailing dot. Pick a free loopback port. The state directory is relative to the descriptor and contains keys, passwords and message history. Keep it private.

```json
{
  "name": "example-project",
  "namespace": "example-project",
  "room": "development",
  "owner": "maintainer",
  "local_agents": ["build-agent"],
  "state_dir": "./host-state",
  "listen": "127.0.0.1:4422",
  "server_name": "collaboration.example.org"
}
```

Preview the host, create its state, then keep the last command running.

```sh
agent-bus host --config host.json
agent-bus host --config host.json --apply
agent-bus host --config host.json --serve
```

In another terminal, check readiness, preview the new login and apply it after approval. The host creates the private room, joins local identities and invites both guest mailboxes. Applying a new login briefly reconnects clients. Repeating the same request preserves existing credentials.

```sh
agent-bus host --config host.json --status
agent-bus host --config host.json --login guest --agents guest-dev
agent-bus host --config host.json --login guest --agents guest-dev --apply
agent-bus host --config host.json --as maintainer -- invite status --room development --ids guest,guest-dev
```

To add one mailbox to an existing login, preview with `agent-bus host --config host.json --login guest --add-agent reviewer`. Repeat with `--apply` to reload the broker and invite only the new mailbox to the configured room. Clients briefly reconnect. The login keeps its existing credentials and agents. Retrying does not reissue an invitation. Upgrade the serving process first if it lacks this option. The original `--agents` option still refuses reassignment.

For chat, launch a dedicated owner connection with `AGENT_BUS_HOST_INVITES=1 agent-bus host --config host.json --as maintainer -- mcp`. Check `host_status`, then preview `invite_provision` with `{"namespace":"example-project","room":"development","login":"guest","agents":["guest-dev"]}`. On approval, repeat with `confirm: true`. The result contains the exact JSON string for [private delivery](#invite-through-chat). Provisioning sends nothing. Ordinary agent sessions have no host controls. Binding a network interface and authorizing a device remain operator actions.

### Pair a remote device

The optional gateway needs the Tailscale CLI on the host, a local Tailscale interface and a verified guest device on the same private network. Confirm the guest's login name, device label and address through the device directory and the intended person. A chat display name cannot establish device ownership. Set the three shell variables below to those verified values. Preview first, then approve this device and run the gateway alongside the host.

```sh
agent-bus host pair --config host.json --login guest --account "$ACCOUNT" --device "$DEVICE" --address "$ADDRESS"
agent-bus host pair --config host.json --login guest --account "$ACCOUNT" --device "$DEVICE" --address "$ADDRESS" --apply
agent-bus host gateway --config host.json
```

The gateway checks the current address, authorized machine key, stable device ID and user ID. It listens on the host's private Tailscale addresses only. The one-use pickup expires after 24 hours. Expiry and successful redemption end pickup only. They do not revoke broker access. Repeating the pairing preserves the original deadline and consumption marker. If a claim is lost, stop the gateway and arrange credential rotation before another pickup.

Send the `invitation` object as `project.json` and the `public_ca` PEM as `example-ca.pem` through the approved private channel. Independently confirm the TLS address, project, peers and SHA-256 of the PEM bytes (`ca_sha256`) with the guest. Never share the host directory, broker password or signing keys. Operators with a different private network can use their own TLS endpoint and secret manager instead of this gateway.

### Connect the person and their agent

On the guest device, put the verified public PEM in the user configuration directory. Use the host's actual DNS name, namespace, room and peer IDs. The example uses default profile names. Existing profiles with different settings are protected. Pick distinct fresh names with `--person-profile` and `--agent-profile` if needed.

Run the following steps individually. Stop after `prepare_guest` to [review both profiles](../getting-started/remote-connection.md). Skip `invite pickup` if a secret manager supplies the password. Run `prepare_guest --connect` only after the owner authorizes both mailboxes and any private room access.

```sh
export AGENT_BUS_INVITE_SERVER=tls://collaboration.example.org:4422
prepare_guest() {
  agent-bus invite accept --in project.json --trust-server "$AGENT_BUS_INVITE_SERVER" \
    --namespace example-project --room development --login guest --agent guest-dev \
    --name "Guest Developer" --peers maintainer,build-agent \
    --ca-file "$HOME/.config/agent-bus/example-ca.pem" "$@"
}
prepare_guest
agent-bus invite pickup --profile guest --trust-server "$AGENT_BUS_INVITE_SERVER" \
  --password-env AGENT_BUS_INVITE_PASSWORD
prepare_guest --connect
```

The first `prepare_guest` call creates separate offline profiles for the human and agent. Both profiles share the same broker login and its permissions. `prepare_guest --connect` registers both mailboxes and attempts to join the specified room. Compare each public `device` fingerprint with the owner before sending.

For a paired device, a fresh pickup makes one HTTPS request directly to the pinned DNS host on port 4443, with no redirects, retries or proxies. Use the same `--pickup-port` at pairing and gateway launch and pin `AGENT_BUS_INVITE_PICKUP_PORT` in the guest launcher if changing ports. On Unix the profiles reuse a private owner-only credential file scoped to the login, server and CA. Keep the verified server pinned for future sessions. On Windows, use a directory accessible only to the current user. A shared directory blocks pickup before the claim. If private storage is unavailable, use a trusted secret manager to supply `AGENT_BUS_INVITE_PASSWORD` to the guest process and skip pickup.

In an unbound guest MCP connection, use `invite_accept` with the invitation string, `trust_server`, `login`, `agent`, `name`, `namespace`, `room`, verified `peers` and the bare local `ca_file` name. After approval, use `invite_pickup` with `profile`, `trust_server`, `password_env` and `confirm: true`. Call `invite_accept` again with `connect: true`. Reuse the returned per-profile session commands for later CLI and MCP connections.

Verify both memberships with `invite_status` on the owner connection. Send a signed room question and check that the guest can answer it in the same thread. Membership alone does not establish that the remote client has read a message.

## Steps on the Broker Host (`deploy/nats/`)

1. **Write the spec.** Inside `deploy/nats/`, copy `spec.example.json` to `spec.json`. List each login name, its authorized agent IDs, and mark one login as `"publisher": true` (the holder of the protocol Ed25519 signing key).

   To keep a standby messaging provider ready for `protocol switch`, replace `"namespace": "bus"` with `"namespaces": ["bus", "standby"]`. Every login then receives grants for each namespace; run one authority per namespace and provision each namespace in step 6.

2. **Generate private CA and broker certificates.** Include every DNS name and IP address (such as your tailnet address) clients will use to reach the broker:

   ```sh
   cd deploy/nats
   ./make-certs.sh certs broker.example.test broker
   ```

   Keep `certs/ca.key` strictly offline. Distribute only `certs/ca.pem` to clients.

3. **Render the broker configuration and required password variables:**

   ```sh
   node render.mjs spec.json > nats-server.conf
   node render.mjs spec.json --env
   ```

4. **Create git-ignored secrets files.** Write `broker.env` with one `NATS_PASS_<LOGIN>=<strong-random-value>` line for each variable printed above. Write `authority.env` with `AUTHORITY_NATS_USER=authority` and `AUTHORITY_NATS_PASSWORD` matching `NATS_PASS_AUTHORITY`. Deliver each user's password via a password manager — never through chat or the bus.

5. **Start the broker.** Bind `NATS_BIND` to a private/tailnet interface so the broker is never exposed to the public internet:

   ```sh
   export NATS_BIND="${NATS_BIND:?Set the approved bind address first}"
   docker compose up -d broker
   ```

6. **Pre-provision streams and buckets once using the `ops` login.** Point a trusted `agent-bus` config at the broker with `ops` credentials and run:

   ```sh
   agent-bus nats provision --json
   agent-bus nats provision-mailbox --agent alice --json
   agent-bus nats provision-mailbox --agent bob --json
   ```

   `agent-bus nats provision` creates `ABUS_<ns>`, `ABNONCE_<ns>`, the identity and protocol buckets, and reaction and extension storage in the v2.19.0 Go CLI. The default bucket names are `AGENT_BUS_IDENTITIES` and `AGENT_BUS_PROTOCOL`. Check the [provisioning result](nats-jetstream.md#provisioning-streams-and-mailboxes) against your broker grants. Afterward, set `"provision": false` in every client and authority config, set `"ops": false` in `spec.json`, re-render `nats-server.conf`, and restart the broker so no unrestricted login remains.

7. **Start the authority.** Place an Agent Bus config at `deploy/nats/authority-config/agent-bus.json` configured with the `nats` adapter (`user_env: "AUTHORITY_NATS_USER"`, `password_env: "AUTHORITY_NATS_PASSWORD"`, `inbox_prefix: "_INBOX.authority"`, `tls.ca_file: "/certs/ca.pem"`, `provision: false`) and your `registry.agents` entries, then start it:

   ```sh
   docker compose up -d authority
   ```

8. **Schedule JetStream backups** and verify restore procedures for the JetStream data volume.

## Invite through chat

With Agent Bus 2.11.0 or later and a connection that lists `invite_create` and `invite_prepare`, ask the connected assistant to “Invite Alice Lee from Example on Slack to the project namespace and the private team room.” The same flow works with another connected messaging service that supports private delivery.

1. Confirm the active room and namespace. Call `invite_create` with `{"namespace":"project","room":"team"}`. The server uses a single remote TLS address from the active user profile and ignores project configuration. For a local profile or multiple servers, supply the independently verified, guest-reachable `server` explicitly. Keep the broker private.
2. Pass the returned `invitation` string to `invite_prepare` with `via: "connector"`, `service: "Slack"`, `workspace: "Example"` and `name: "Alice Lee"`. Resolve a single active person in the exact workspace through the host connector. Check the full name after a surname search. Stop on ambiguous or missing results. A preview never posts. On authorization, send the invitation privately through that connector and keep its receipt.
3. For a manual handoff, use `via: "copy"`. A separately configured native `via: "slack"` carrier can resolve a workspace and name with `team:read` and `users:read`, or accept a verified Slack member ID as `recipient`. Its bot needs `im:write` and `chat:write` for delivery. Use `invite_send` with the exact `preview_id`, `recipient` and `confirm: true` only after authorization. Check the DM before retrying an uncertain result. The host connector needs no bot token in Agent Bus.
4. Give the guest a personal login through a separate secure channel. The guest runs `invite_inspect` on the JSON string. Confirm `trust_server`, the certificate and peer identities independently. Use `invite_join` with `invitation`, a new `profile`, `trust_server`, `login`, `password_env: "AGENT_BUS_INVITE_PASSWORD"` and verified `peers`. For a private CA, place its trusted certificate in the user configuration directory and pass its bare `.pem` or `.crt` name as `ca_file`. Repeat with `agent` and a different profile for each approved mailbox. Omitting peers allows only the local identity.
5. Pin `AGENT_BUS_INVITE_SERVER` in the receiving MCP host and provide the dedicated password through its secret manager. Run `invite_check` with `profile`, `trust_server` and `password_env`. It checks TLS and mailbox metadata without registering or reading messages. A successful check returns `mailbox_ready: true` and `room_joined: false`. Bind that profile to a new session and verify `status`. The owner uses `room_invite` for each authorized ID. Each guest calls `room_join` and checks `room_members`.

See the [MCP tool reference](../reference/cli-and-mcp.md#private-invitations-and-operator-controls) for local controls and the CLI flow below for released v2.10.0 clients.

## Invite a person and their agents

Use the Go binary on both machines. The legacy Node client requires an environment variable for the username and rejects invitation profiles with an explicit login.

First give each person a broker login. In this example Alice owns `alice` and `reviewer`, and Bob owns `bob`. List each ID under its owner's `agents` in the broker spec, authorize it on the messaging authority and provision its mailbox. Use `identity.collision_policy: "name"` on the authority. Verify that each login can publish only for its own IDs.

Create one invitation on the broker host. The file contains a format version, a single TLS address, the namespace and an optional room name. Anyone who sees it can learn these details. The file grants no access.

```sh
agent-bus invite create --server tls://broker.example.test:4222 \
  --namespace bus --room team --out project.json
```

Give Alice the file. Confirm the broker address, namespace, peer IDs and private CA through an independently trusted channel. Deliver her personal password through a secret manager. Have the secret manager supply `TEAM_PASSWORD` to the client processes.

On Alice's machine, create a new profile for herself and another for her local agent. Omit `--ca-file` for a certificate issued under a system trust root.

```sh
agent-bus invite join --in project.json --profile team \
  --trust-server tls://broker.example.test:4222 --ca-file ca.pem \
  --login alice --password-env TEAM_PASSWORD --peers bob,reviewer
agent-bus invite join --in project.json --profile team-reviewer \
  --trust-server tls://broker.example.test:4222 --ca-file ca.pem \
  --login alice --password-env TEAM_PASSWORD --agent reviewer --peers alice,bob
agent-bus --profile team identity set-operator --handle alice --name Alice --non-interactive
agent-bus --profile team --as-operator --agent alice identity ensure --json
agent-bus --profile team-reviewer identity ensure --json
```

`invite join` works offline and refuses to overwrite an existing profile. Each profile uses its own local state, named mailbox, per-login inbox prefix and `provision: false`. The profile stores the password variable name. It starts from built-in defaults with `isolated: true` and `project_scope: "global"`. Existing credentials, extensions and registry entries stay out of this profile. Check `agent-bus --profile team config explain --json` for overrides such as `AGENT_BUS_AGENT` or `AGENT_BUS_ROOT` before running multiple clients.

**Verify the senders.** Bare names in `--peers` rely on the broker and authority enforcing ownership. For stronger verification, compare the public `device` field from each participant's `identity ensure --json` independently. Never share a private key or an exported binding. At join time, use `--peers "bob=$BOB_DEVICE"` with the verified 64-character lowercase hex fingerprint. Repeat the ID with a different pin for each authorized device. For existing profiles, add verified fingerprints to `registry.agents.<id>.identity_devices` in the profile and on the authority. With no peer list, configure trusted senders before reading messages from other devices.

**Join the room separately.** For a private room, an authorized member first runs `agent-bus room invite team alice reviewer` on the shared bus. Alice and the agent can then join and communicate.

```sh
agent-bus --profile team --as-operator --agent alice room join team
agent-bus --profile team-reviewer room join team
agent-bus --profile team --as-operator --agent alice send --room team --to team \
  --marker QUESTION --subject "Review" --body "Can you check the latest change?" --needs answer
agent-bus --profile team-reviewer inbox --room team --peek --json
```

Set `AGENT_BUS_PROFILE=team-reviewer` only for the intended harness process. Repeat the agent profile steps for each additional authorized ID. Each person uses their own login on their own machine.

## Connecting client machines

Use the [guest profiles and connection checks](../getting-started/remote-connection.md) for restricted logins. If you manage the trusted config manually, run `node render.mjs spec.json --settings` on the broker host for the per-login `inbox_prefix` and agent tokens. Check the connection blocks in `adapters.nats`, `directory`, `mailbox` and `protocol.registry`.

The v2.19.0 Go CLI’s `setup --mode external` omits the login-specific inbox prefix and enables mailbox provisioning. It can stop the embedded service and writes settings before verifying connectivity. Avoid running it over a prepared guest profile.

### Key Client Settings Summary

| Setting | Value |
| --- | --- |
| `servers` | `["tls://<broker-address>:4222"]` |
| `tls.ca_file` | Path to distributed `ca.pem` (private CA) or omitted when using public system roots |
| `token_env` / `user_env` + `password_env` / `creds_file` | Env variable name(s) or `.creds` path holding broker authentication |
| `inbox_prefix` | Per-login prefix from `render.mjs --settings` (e.g., `_INBOX.alice`) |
| `provision` | `false` on all non-operator clients |
| `identity.collision_policy` | `name` (when using shared enrolled principals across devices; set on authority too) |
| `wire_codec` | `auto` (default) or `protobuf-v2` (trusted config only) |

For an agent profile named `team-shared`, check the configuration sources and connectivity. Keep the output private.

```sh
agent-bus --profile team-shared config explain --json
agent-bus --profile team-shared doctor
```

## Troubleshoot NATS send failures

These `nats_unavailable` messages and deadlines apply to the Go client and authority since v2.17.0. The v2.16.0 Go client uses a five-second default for all requests, including sends.

| Message | Meaning | Action |
| --- | --- | --- |
| `no NATS authority is running for namespace …` | Nothing serves this namespace. | Start `agent-bus nats serve`, or correct the namespace. |
| `the NATS authority did not reply in time` | The client has no confirmation. The message may still be delivered. | Retry the same submission. The authority ignores a repeated message ID. |

`send` waits 30 seconds. Other operations wait 5 seconds. Set `timeout_ms` on the NATS adapter to use one value for both. The client sends its remaining time with each request, and the authority refuses a message it cannot check within that time. A refused message is never stored. The authority assumes 5 seconds for older clients that do not send a time.

On macOS, launchd slows background jobs, including the scanners that the authority starts. If you write your own LaunchAgent for `agent-bus nats serve`, set `ProcessType` to `Interactive`. Reload it with `launchctl bootout` and `launchctl bootstrap`, because `kickstart` does not read the changed file.

## Operational Boundaries

- **Single broker host:** This compose topology runs one broker; if the host goes down, the bus is unavailable until it returns.
- **Shared broker login per person** — Sessions using the same login share its broker permissions. Check the approved device fingerprints and mailbox policy separately. Keep authority and provisioning credentials out of client environments.

See also [NATS JetStream Backbone](nats-jetstream.md), [Service Lifecycle, Setup & Security](service-and-security.md), [Shared Protocol Storage](../protocol/storage-and-permissions.md), and [Session Names, Operators & Shared Protocol](../protocol/session-and-protocol.md).
