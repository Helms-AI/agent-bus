import { expect, it } from 'vitest';
import { MAX_MENTIONS } from '../server/attention';
import { joinCommand, parseInvitation, validBroker, type BrokerInvitation } from '../src/domain/invitation';
import { mentionTokens, personalMentions, previewMentions, type MentionMember } from '../src/domain/mentions';
import { destinationName, isNamespaceDirectory } from '../src/domain/namespaces';
import { operatorSnapshot } from './fixtures/operator-snapshot';

it('accepts a namespace-only invite and distinguishes it from malformed or incomplete routing data', () => {
  const invitation: BrokerInvitation = { version: 'agent-bus/invite/v1', server: 'tls://bus.example.org:4222', namespace: 'review' };
  expect(parseInvitation(JSON.stringify(invitation))).toEqual(invitation);
  for (const invalid of [null, [], { ...invitation, namespace: 1 }, { ...invitation, room: '' }]) {
    expect(parseInvitation(JSON.stringify(invalid))).toBeNull();
  }
  expect(validBroker('tls://[abc:::]:4222')).toBe(false);
  const person = { login: 'reviewer', profile: 'work', agent: '', peers: 'builder' };
  expect(joinCommand(invitation, { ...person, login: 'Reviewer' })).toBeNull();
  expect(joinCommand(invitation, { ...person, peers: 'builder,builder=' + 'a'.repeat(64) })).toBeNull();
});

it('rejects malformed directory rows and avoids naming a single destination for a multi-route message', () => {
  const { status } = operatorSnapshot();
  expect(destinationName({ ...status, connectionId: 'work', routes: ['local', 'nats'] })).toBe('Multiple routes · work');
  const row = { id: 'work', namespace: null, identity: 'reviewer', busMode: 'nats', connected: true, mentions: [null] };
  expect(isNamespaceDirectory(null)).toBe(false);
  expect(isNamespaceDirectory({ defaultId: 'work', namespaces: [false] })).toBe(false);
  expect(isNamespaceDirectory({ defaultId: 'work', namespaces: [row] })).toBe(false);
});

it('ignores quoted handles, code spans and incomplete path tokens while preserving the actual recipient', () => {
  const text = '‘@quoted’ ``@inside`` @path/file @builder';
  expect(mentionTokens(text)).toEqual([{ name: 'builder', start: text.indexOf('@builder'), end: text.length }]);
  expect(personalMentions(null, new Set())).toEqual([]);
});

it('counts unique recipients at the mention limit and refuses to preview a partially addressed list', () => {
  const members = Array.from({ length: MAX_MENTIONS + 1 }, (_, index): MentionMember => {
    const address = 'agent-' + index;
    return { address, names: [address], label: address, kind: 'agent', active: true };
  });
  const recipients = members.map((entry) => '@' + entry.address);
  const full = recipients.slice(0, MAX_MENTIONS).join(' ');
  expect(previewMentions(full + ' @agent-0', members).members).toHaveLength(MAX_MENTIONS);
  expect(previewMentions(recipients.join(' '), members)).toEqual({
    members: [], problem: 'Mention up to ' + MAX_MENTIONS + ' mailboxes.',
  });
});
