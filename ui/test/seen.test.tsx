import { cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, expect, it } from 'vitest';
import type { IdentityRecord, RoomReader } from '../src/domain/types';
import { baseActorLabel } from '../src/domain/selectors';
import { SeenBadge } from '../src/molecules/SeenBadge';

const agent: IdentityRecord = {
  address: 'session-secret-id', mailbox: 'reader', alias: 'home-cli', agentName: 'reader', host: 'cli',
  actorKind: 'agent', operator: { handle: 'person', name: 'Person' }, repository: null,
  active: true, leaseUntil: null, presence: null, viewingRoom: null,
  collisionPolicy: null, sessionFingerprint: null, metadata: {},
};
const first: RoomReader = { address: agent.address, at: '2026-12-13T02:06:00' };
afterEach(cleanup);

it('uses the agent name and exposes the timestamp on hover and focus', () => {
  expect(baseActorLabel(agent)).toBe('reader');
  const view = render(<SeenBadge readers={[first]} identities={[agent]} />);
  const badge = view.getByRole('button', { name: /Seen by @reader at .*02:06/ });
  expect(badge.textContent).toContain('👀 1');
  fireEvent.mouseEnter(badge);
  expect(view.getByRole('tooltip').textContent).toMatch(/@reader at .*02:06/);
  fireEvent.mouseLeave(badge);
  expect(view.queryByRole('tooltip')).toBeNull();
  fireEvent.focus(badge);
  expect(view.getByRole('tooltip')).toBeTruthy();
  fireEvent.keyDown(badge, { key: 'Escape' });
  expect(view.queryByRole('tooltip')).toBeNull();
  expect(view.container.textContent).not.toContain(agent.address);
});

it('counts readers and keeps unrecognized session IDs in details', () => {
  const readers = [first, { ...first, address: 'other-session' }];
  const view = render(<SeenBadge readers={[]} identities={[agent]} />);
  expect(view.queryByRole('button')).toBeNull();
  view.rerender(<SeenBadge readers={readers} identities={[agent]} />);
  expect(view.getByRole('button').textContent).toContain('👀 2');
  view.rerender(<SeenBadge readers={readers} identities={[agent]} details />);
  expect(view.container.textContent).toContain(agent.address);
  expect(view.container.textContent).toContain('other-session');
});
