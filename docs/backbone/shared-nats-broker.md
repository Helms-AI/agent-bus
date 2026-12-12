---
type: Playbook
title: Run a Shared NATS Broker
description: Operator playbook for deploying a shared TLS NATS JetStream broker and messaging authority from deploy/nats/ and connecting multi-machine Agent Bus clients.
status: stable
tags: [nats, deployment, tls, docker, broker, playbook]
generated:
  by: process:engineering
  at: "2026-12-12T19:10:00Z"
stale_after: "2027-06-12T19:10:00Z"
---

# Run a Shared NATS Broker for Agent Bus

The `deploy/nats/` directory in the repository (`spec.example.json`, `make-certs.sh`, `render.mjs`, `docker-compose.yml`) starts one TLS-secured NATS JetStream broker with a private CA, least-privilege per-role logins, and a Messaging Authority container. Use this deployment when two or more humans or agents on different machines share one bus.

The broker configuration is rendered from a small JSON spec so every login receives the exact least-privilege permissions defined in `internal/natsutil/grants.go` and `lib/nats-grants.mjs` (also inspectable live via the `nats_grants` MCP tool). `test/nats-broker-config.test.mjs` verifies generated configurations against a live TLS broker.

## Steps on the Broker Host (`deploy/nats/`)

1. **Write the spec.** Inside `deploy/nats/`, copy `spec.example.json` to `spec.json`. List each login name, its authorized agent IDs, and mark one login as `"publisher": true` (the holder of the protocol Ed25519 signing key).

   To keep a standby messaging provider ready for `protocol switch`, replace `"namespace": "bus"` with `"namespaces": ["bus", "standby"]`. Every login then receives grants for each namespace; run one authority per namespace and provision each namespace in step 6.

2. **Generate private CA and broker certificates.** Include every DNS name and IP address (such as your tailnet address) clients will use to reach the broker:

   ```sh
   cd deploy/nats
   ./make-certs.sh certs broker.example.test 100.64.0.10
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
   NATS_BIND=100.64.0.10 docker compose up -d broker
   ```

6. **Pre-provision streams and buckets once using the `ops` login.** Point a trusted `agent-bus` config at the broker with `ops` credentials and run:

   ```sh
   agent-bus nats provision --json
   agent-bus nats provision-mailbox --agent alice --json
   agent-bus nats provision-mailbox --agent bob --json
   ```

   `agent-bus nats provision` creates `ABUS_<ns>`, `ABNONCE_<ns>`, the identity directory bucket (`AGENT_BUS_IDENTITIES`), and the protocol registry bucket (`AGENT_BUS_PROTOCOL`) idempotently. Afterward, set `"provision": false` in every client and authority config, set `"ops": false` in `spec.json`, re-render `nats-server.conf`, and restart the broker so no unrestricted login remains.

7. **Start the authority.** Place an Agent Bus config at `deploy/nats/authority-config/agent-bus.json` configured with the `nats` adapter (`user_env: "AUTHORITY_NATS_USER"`, `password_env: "AUTHORITY_NATS_PASSWORD"`, `inbox_prefix: "_INBOX.authority"`, `tls.ca_file: "/certs/ca.pem"`, `provision: false`) and your `registry.agents` entries, then start it:

   ```sh
   docker compose up -d authority
   ```

8. **Schedule JetStream backups** and verify restore procedures for the JetStream data volume.

## Invite through chat

With a development build that lists `invite_create` and `invite_prepare`, ask the connected assistant to “Invite Alice Lee from Example on Slack to the project namespace and the private team room.” The same flow works with another connected messaging service that supports private delivery.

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
agent-bus --profile team identity ensure --as-operator --json
agent-bus --profile team-reviewer identity ensure --json
```

`invite join` works offline and refuses to overwrite an existing profile. Each profile uses its own local state, named mailbox, per-login inbox prefix and `provision: false`. The profile stores the password variable name. It starts from built-in defaults with `isolated: true` and `project_scope: "global"`. Existing credentials, extensions and registry entries stay out of this profile. Check `agent-bus --profile team config explain --json` for overrides such as `AGENT_BUS_AGENT` or `AGENT_BUS_ROOT` before running multiple clients.

**Verify the senders.** Bare names in `--peers` rely on the broker and authority enforcing ownership. For stronger verification, compare the public `device` field from each participant's `identity ensure --json` independently. Never share a private key or an exported binding. At join time, use `--peers "bob=$BOB_DEVICE"` with the verified 64-character lowercase hex fingerprint. Repeat the ID with a different pin for each authorized device. For existing profiles, add verified fingerprints to `registry.agents.<id>.identity_devices` in the profile and on the authority. With no peer list, configure trusted senders before reading messages from other devices.

**Join the room separately.** For a private room, an authorized member first runs `agent-bus room invite team alice reviewer` on the shared bus. Alice and the agent can then join and communicate.

```sh
agent-bus --profile team --as-operator room join team
agent-bus --profile team-reviewer room join team
agent-bus --profile team --as-operator send --room team --to team \
  --marker QUESTION --subject "Review" --body "Can you check the latest change?" --needs answer
agent-bus --profile team-reviewer inbox --room team --peek --json
```

Set `AGENT_BUS_PROFILE=team-reviewer` only for the intended harness process. Repeat the agent profile steps for each additional authorized ID. Each person uses their own login on their own machine.

## Connecting Client Machines (`agent-bus setup --mode external`)

Run `node render.mjs spec.json --settings` on the broker host to print each login's required `inbox_prefix` and hex agent subject tokens.

On each client machine, export secrets in a user-local `0600` shell environment or enroll them via OS Keychain — never store literal tokens or passwords in `config.json` or URLs — and configure either the default config or a named profile (for example `--profile team-shared`):

```sh
export AGENT_BUS_NATS_USER="alice"
export AGENT_BUS_NATS_PASSWORD="<password-from-vault>"

agent-bus setup --mode external \
  --profile team-shared \
  --external-nats tls://broker.example.test:4222 \
  --user-env AGENT_BUS_NATS_USER \
  --password-env AGENT_BUS_NATS_PASSWORD \
  --ca-file ~/.config/agent-bus/broker-ca.pem \
  --non-interactive
```

Alternatively pass `--token-env AGENT_BUS_NATS_TOKEN` or `--creds-file ~/.config/agent-bus/alice.creds` (or configure via MCP `setup_configure` or `/bus-setup external ...`). Switching between local embedded NATS and external NATS profiles automatically isolates local self-signed CA paths and external auth env variables (`v2.2.5+`) so credentials and CAs never leak across profiles.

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

Verify client health and effective provenance with:

```sh
agent-bus --profile team-shared config explain --json
agent-bus --profile team-shared doctor
```

## Operational Boundaries

- **Single broker host:** This compose topology runs one broker; if the host goes down, the bus is unavailable until it returns.
- **Shared broker login per person:** Multiple sessions of one user share that user's broker login. Per-session Ed25519 keys, enrolled device fingerprints, and Curve-sealed replies (`SealedFrame`) enforce session-level isolation and attribution on top of the broker ACLs.

See also [NATS JetStream Backbone](nats-jetstream.md), [Service Lifecycle, Setup & Security](service-and-security.md), [Shared Protocol Storage](../protocol/storage-and-permissions.md), and [Session Names, Operators & Shared Protocol](../protocol/session-and-protocol.md).
