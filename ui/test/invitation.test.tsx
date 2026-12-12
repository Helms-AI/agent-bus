import { JoinNamespace } from '../src/organisms/JoinNamespace';
import { cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, describe, expect, it } from 'vitest';
import { parseInvitation, invitationFor, joinCommand, validBroker } from '../src/domain/invitation';
import { RemoteInvite } from '../src/organisms/RemoteInvite';

afterEach(cleanup);

describe('Remote invites', () => {
  const server = 'tls://broker.example.test:4222';
  const invite = { version: 'agent-bus/invite/v1', server, namespace: 'bus', room: 'team' } as const;
  const person = { profile: 'review', login: 'alice', agent: 'reviewer', peers: 'bob,alice' };
  it('shares routing fields only and generates the private profile command separately', () => {
    const view = render(<RemoteInvite endpoint={server} namespace="bus" initialRoom="team" />);
    const file = view.getByRole('link', { name: 'Download project.json' });
    const before = file.getAttribute('href') ?? '';
    expect(decodeURIComponent(before.split(',')[1] ?? '')).toBe(JSON.stringify(invite, null, 2));
    fireEvent.input(view.getByLabelText('Personal broker login'), { target: { value: person.login } });
    fireEvent.input(view.getByLabelText('New local profile'), { target: { value: person.profile } });
    fireEvent.input(view.getByLabelText('Verified peers'), { target: { value: person.peers } });
    expect(view.getByText('AGENT_BUS_INVITE_PASSWORD')).toBeTruthy();
    expect(view.getByText(/--password-env AGENT_BUS_INVITE_PASSWORD/)).toBeTruthy();
    expect(view.getByText('agent-bus --profile review --as-operator room join team')).toBeTruthy();
    fireEvent.input(view.getByLabelText('Agent ID (optional)'), { target: { value: person.agent } });
    expect(file.getAttribute('href')).toBe(before);
    expect(view.getByText(joinCommand(invite, person)!)).toBeTruthy();
    expect(view.getByText('agent-bus --profile review room join team')).toBeTruthy();
    fireEvent.input(view.getByLabelText('TLS broker'), { target: { value: 'nats://broker:4222' } });
    expect(view.queryByRole('link')).toBeNull();
    expect(view.queryByText(/invite join/)).toBeNull();
  });

  it('rejects userinfo, options, invalid ports and command fragments', () => {
    expect(validBroker('tls://[::1]:4222')).toBe(true);
    for (const bad of ['tls://user@broker:4222', server + '/path', server + '?extra', server + ',other',
      'tls://broker:0', 'tls://broker:65536', 'tls://foo..bar:123', server + ';echo']) {
      expect(invitationFor({ ...invite, server: bad })).toBeNull();
      expect(joinCommand({ ...invite, server: bad }, person)).toBeNull();
    }
    expect(invitationFor({ ...invite, room: 'team && exit' })).toBeNull();
    expect(invitationFor({ ...invite, namespace: 'a/../b' })).toBeNull();
    expect(joinCommand(invite, { ...person, peers: 'bob=' + 'a'.repeat(64) })).toContain('--peers bob=');
    for (const patch of [{ peers: 'bob=invalid' }, { peers: 'a,b;exit' }, { peers: 'a,a' }, { peers: '' }, { profile: '../team' }, { login: 'authority' }, { login: 'a;exit' }, { agent: 'a\nexit' }]) {
      expect(joinCommand(invite, { ...person, ...patch })).toBeNull();
    }
  });
});

describe('Joining an authorized namespace', () => {
  const file = '{"version":"agent-bus/invite/v1","server":"tls://broker.example.test:4222","namespace":"development","room":"ops"}';
  it('rejects duplicate keys, unknown fields, credentials, wrong types and oversized input', () => {
    expect(parseInvitation(file)?.namespace).toBe('development');
    for (const text of [
      file.replace('{', '{"room":"private",'), file.replace('{', '{"roo\\u006d":"private",'),
      file.replace('{', '{"auth":true,'), file.replace('broker.', 'person@broker.'),
      file.replace('"ops"', 'false'), file.replace('"ops"', '""'), file + ' '.repeat(4096),
    ]) expect(parseInvitation(text)).toBeNull();
  });

  it('shows commands only after independent confirmation and never for a configured profile', () => {
    const view = render(<JoinNamespace profiles={['east']} />);
    const input = view.getByLabelText('Invitation JSON');
    fireEvent.input(input, { target: { value: file } });
    expect(view.getByText('development')).toBeTruthy();
    expect(view.queryByLabelText('New profile')).toBeNull();
    fireEvent.click(view.getByRole('checkbox'));
    fireEvent.input(view.getByLabelText('Personal broker login'), { target: { value: 'alex' } });
    fireEvent.input(view.getByLabelText('Verified peer IDs'), { target: { value: 'agent' } });
    const name = view.getByLabelText('New profile');
    fireEvent.input(name, { target: { value: 'east' } });
    expect(view.queryByText(/invite join/)).toBeNull();
    fireEvent.input(name, { target: { value: 'west' } });
    expect(view.getByText(/--password-env AGENT_BUS_INVITE_PASSWORD_WEST/)).toBeTruthy();
    expect(view.getByText('agent-bus --profile west --as-operator room join ops')).toBeTruthy();
    fireEvent.input(input, { target: { value: file.replace('development', 'production') } });
    expect(view.queryByText(/invite join/)).toBeNull();
  });
});
