import { agentToken, subjects } from './adapters/nats-subjects.mjs';
import { mailboxBuckets } from './mailbox.mjs';

// Broker permissions for each Agent Bus role, as the `publish` and `subscribe` allow-lists a NATS user takes.
// test/nats-broker-grants.test.mjs runs every role against a real broker, so a grant here is proven, not assumed.
// An empty allow-list means "no restriction" to the broker, so no role may end up with one.

const kvRead = (bucket) => [
  '$JS.API.STREAM.INFO.KV_' + bucket,
  '$JS.API.STREAM.MSG.GET.KV_' + bucket,
  '$JS.API.DIRECT.GET.KV_' + bucket + '.>',
];
const kvWrite = (bucket) => ['$KV.' + bucket + '.>'];
const streamRead = (stream) => ['$JS.API.STREAM.INFO.' + stream, '$JS.API.STREAM.MSG.GET.' + stream];
const inbox = (prefix) => prefix + '.>';

/** An ordinary agent's messaging login: it talks to the authority and hears only its own replies and wake-ups. */
export function messagingGrants({ namespace, agent }) {
  const s = subjects(namespace);
  const who = agentToken(agent);
  return {
    publish: { allow: [s.rpc + who, s.presence + '*'] },
    subscribe: { allow: [s.reply + who + '.*', s.wake + who, s.presence + '*'] },
  };
}

/**
 * The messaging authority. It reads its two streams, appends to them, answers every agent and wakes every agent.
 * Streams are created by the operator in advance, so it gets no create or delete rights.
 */
export function authorityGrants({ namespace, inboxPrefix = '_INBOX.authority' }) {
  const s = subjects(namespace);
  const nonce = 'ABNONCE_' + namespace;
  return {
    publish: {
      allow: [...streamRead(s.stream), ...streamRead(nonce), ...kvRead('ABREACT_' + namespace), ...kvWrite('ABREACT_' + namespace), s.events, namespace + '.nonces.*', s.reply + '>', s.wake + '>'],
    },
    subscribe: { allow: [s.rpc + '*', inbox(inboxPrefix)] },
  };
}

/** One agent's mailbox, plus the shared record queue for agents that file tickets. */
export function mailboxGrants({ bucket = 'AGENT_BUS_MAILBOX', agent, records = false, inboxPrefix }) {
  const names = mailboxBuckets({ bucket }, agent);
  const own = [names.mailbox, ...(records ? [names.records] : [])];
  return {
    publish: { allow: own.flatMap((b) => [...kvRead(b), ...kvWrite(b)]) },
    subscribe: { allow: [inbox(inboxPrefix ?? '_INBOX.' + agent)] },
  };
}

/** The identity directory is one bucket every session reads and records in. */
export function directoryGrants({ bucket = 'AGENT_BUS_IDENTITIES', inboxPrefix = '_INBOX.session', write = true }) {
  return {
    publish: { allow: [...kvRead(bucket), ...(write ? kvWrite(bucket) : [])] },
    subscribe: { allow: [inbox(inboxPrefix)] },
  };
}

/** A session's view of the protocol registry: read it, hear activations, write only its own receipts. */
export function protocolReaderGrants({ bucket, session, inboxPrefix = '_INBOX.session', receipts = true }) {
  return {
    publish: { allow: [...kvRead(bucket), ...(receipts ? ['$KV.' + bucket + '.receipts.' + session + '.*'] : [])] },
    subscribe: { allow: [inbox(inboxPrefix), '$KV.' + bucket + '.versions.*'] },
  };
}

/**
 * The publisher stages and publishes versions in the protocol KV bucket.
 * Protocol barriers are installed via the authenticated authority RPC (`protocol_barrier`),
 * so publishers never receive direct publish or stream access to the messaging event journal.
 */
export function protocolPublisherGrants({ bucket, inboxPrefix = '_INBOX.publisher' }) {
  return {
    publish: { allow: [...kvRead(bucket), ...kvWrite(bucket)] },
    subscribe: { allow: [inbox(inboxPrefix), '$KV.' + bucket + '.versions.*'] },
  };
}

/**
 * Least-privilege grants for a standalone Backbone Extension host reading the canonical JetStream event stream.
 * Allows reading stream metadata/messages plus subscribing to push wakeup notifications on `<ns>.events`.
 * When `bridge: true`, also grants authority RPC/reply subjects (scoped to `agents`/`agent` when given,
 * else namespace-scoped) and optional identity/protocol session subjects when buckets are supplied.
 */
export function extensionGrants({
  namespace,
  inboxPrefix = '_INBOX.extension',
  bridge = false,
  agent = null,
  agents = null,
  identityBucket = null,
  protocolBucket = null,
  session = '*',
}) {
  const s = subjects(namespace);
  const parts = [{
    publish: { allow: [...streamRead(s.stream)] },
    subscribe: { allow: [inbox(inboxPrefix), s.events, s.presence + '*'] },
  }];
  if (bridge) {
    const list = Array.isArray(agents) ? agents : agent ? [agent] : [];
    if (list.length) {
      for (const a of list) parts.push(messagingGrants({ namespace, agent: a }));
    } else {
      parts.push({
        publish: { allow: [s.rpc + '*'] },
        subscribe: { allow: [s.reply + '>'] },
      });
    }
    if (identityBucket) {
      parts.push(directoryGrants({ bucket: identityBucket, inboxPrefix }));
    }
    if (protocolBucket) {
      parts.push(protocolReaderGrants({ bucket: protocolBucket, session, inboxPrefix }));
    }
  }
  return mergeGrants(...parts);
}

/** Join the grants of several roles held by one login, without duplicates. Never returns an empty list. */
export function mergeGrants(...parts) {
  const out = { publish: { allow: [] }, subscribe: { allow: [] } };
  for (const part of parts) {
    for (const key of ['publish', 'subscribe']) {
      for (const subject of part[key]?.allow ?? []) {
        if (!out[key].allow.includes(subject)) out[key].allow.push(subject);
      }
    }
  }
  for (const key of ['publish', 'subscribe']) {
    if (!out[key].allow.length) throw new Error('a login with no grants would be unrestricted');
  }
  return out;
}
