import { cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, describe, expect, it } from 'vitest';
import { invitationFor, joinCommand, validBroker } from '../src/domain/invitation';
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
