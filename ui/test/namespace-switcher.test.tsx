import { cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { NamespaceMention, NamespaceSummary } from '../server/namespaces';
import { isNamespaceDirectory } from '../src/domain/namespaces';
import { NamespaceSwitcher, type NamespaceSwitcherProps } from '../src/organisms/NamespaceSwitcher';
import {
  TAB_PROFILE_KEY,
  clearPinnedTabProfile,
  pinTabProfile,
  readPinnedTabProfile,
  resolveTabProfile,
} from '../src/state/namespaceDirectory';

const request: NamespaceMention = {
  id: 'message', room: 'review', from: 'protocol-cli', ts: '2026-12-12T15:10:00Z', requested: true,
};
const update: NamespaceMention = {
  ...request, from: 'operator', ts: '2026-12-12T16:00:00Z', requested: false,
};
const primary: NamespaceSummary = {
  id: 'north', namespace: 'project', busMode: 'nats', connected: true, identity: 'human', mentions: [request],
};
const secondary: NamespaceSummary = {
  ...primary, id: 'south', connected: false, mentions: [update],
};

function buildProps(): NamespaceSwitcherProps {
  return {
    namespaces: [primary, secondary], activeId: primary.id, mode: 'operator',
    onSelect: vi.fn(), onJump: vi.fn(), onJoin: vi.fn(),
  };
}

afterEach(cleanup);

describe('namespace switcher', () => {
  it('shows the active profile, differentiates identical names, and selects by profile ID', () => {
    const props = buildProps();
    const view = render(<NamespaceSwitcher {...props} />);
    const trigger = view.getByRole('button', { name: /Switch namespace.*project.*north.*Elsewhere.*1 unread mention/ });
    fireEvent.click(trigger);
    const dialog = view.getByRole('dialog', { name: 'Namespace switcher' });
    const current = within(dialog).getByRole('button', { name: /project.*Profile north.*1 unread mention.*Connected/ });
    const other = within(dialog).getByRole('button', { name: /project.*Profile south.*1 unread mention.*Offline/ });
    expect(current.getAttribute('aria-current')).toBe('true');
    expect(document.activeElement).toBe(current);
    fireEvent.keyDown(current, { key: 'ArrowDown' });
    expect(document.activeElement).toBe(other);
    fireEvent.keyDown(other, { key: 'Home' });
    expect(document.activeElement).toBe(current);
    fireEvent.keyDown(current, { key: 'End' });
    expect(document.activeElement).toBe(other);
    fireEvent.click(other);
    expect(props.onSelect).toHaveBeenCalledWith('south');
    expect(view.queryByRole('dialog')).toBeNull();
    expect(document.activeElement).toBe(trigger);
  });

  it('orders unread mentions across profiles and jumps to the correct copy of a repeated ID', () => {
    const props = buildProps();
    const view = render(<NamespaceSwitcher {...props} />);
    fireEvent.click(view.getByRole('button', { name: /Switch namespace/ }));
    fireEvent.click(view.getByRole('button', { name: /All mentions/ }));
    const messages = within(view.getByRole('list', { name: 'Unread mentions and requests' })).getAllByRole('button');
    expect(messages).toHaveLength(2);
    expect(messages[0]?.textContent).toContain('operator in #review');
    expect(messages[0]?.textContent).toContain('project · Profile south');
    expect(messages[0]?.textContent).not.toContain('Reply requested');
    expect(messages[1]?.textContent).toContain('Reply requested');
    expect(messages[1]?.querySelector('time')?.dateTime).toBe(request.ts);
    fireEvent.click(messages[0]!);
    expect(props.onJump).toHaveBeenCalledWith('south', update);
    expect(props.onSelect).not.toHaveBeenCalled();
    expect(view.queryByRole('dialog')).toBeNull();
  });

  it('keeps separate badges for other profiles and does not replay a badge for the same poll', () => {
    const props = buildProps();
    const pending = { ...request, waiting: true };
    const remote = { ...secondary, mentions: [{ ...update, id: 'news' }, pending] };
    const view = render(<NamespaceSwitcher {...props} namespaces={[primary]} />);
    const trigger = view.getByRole('button', { name: /Switch namespace/ });
    expect(trigger.textContent).not.toContain('Elsewhere');
    view.rerender(<NamespaceSwitcher {...props} namespaces={[primary, remote]} />);
    const unread = within(trigger).getByTitle('1 unread mention');
    const waiting = within(trigger).getByTitle('1 request waiting for your reply');
    view.rerender(<NamespaceSwitcher {...props} namespaces={[primary, structuredClone(remote)]} />);
    expect(within(trigger).getByTitle('1 request waiting for your reply')).toBe(waiting);
    const another = { ...remote, id: 'central', mentions: [pending] };
    view.rerender(<NamespaceSwitcher {...props} namespaces={[primary, remote, another]} />);
    expect(within(trigger).getByTitle('2 requests waiting for your reply')).not.toBe(waiting);
    expect(within(trigger).getByTitle('1 unread mention')).toBe(unread);
    fireEvent.click(trigger);
    expect(view.getByRole('button', { name: /Profile south.*1 unread mention.*1 request waiting for your reply/ })).toBeTruthy();
    fireEvent.click(view.getByRole('button', { name: /All mentions 4/ }));
    expect(view.getAllByText('Waiting for your reply')).toHaveLength(2);
    fireEvent.click(view.getByRole('button', { name: /Profile central.*Waiting for your reply/ }));
    expect(props.onJump).toHaveBeenCalledWith('central', pending);
    view.rerender(<NamespaceSwitcher {...props} namespaces={[primary, remote]} activeId={remote.id} />);
    expect(within(trigger).queryByTitle(/waiting for your reply/)).toBeNull();
    view.rerender(<NamespaceSwitcher {...props} namespaces={[primary, remote]} mode="readonly" />);
    expect(trigger.textContent).not.toContain('Elsewhere');
  });

  it('accepts older metadata but rejects malformed or unsolicited waiting flags', () => {
    const directory = (item: unknown) => ({ defaultId: primary.id, namespaces: [{ ...primary, mentions: [item] }] });
    expect(isNamespaceDirectory(directory(request))).toBe(true);
    expect(isNamespaceDirectory(directory({ ...request, waiting: true }))).toBe(true);
    expect(isNamespaceDirectory(directory({ ...update, waiting: true }))).toBe(false);
    expect(isNamespaceDirectory(directory({ ...request, waiting: 1 }))).toBe(false);
  });

  it('keeps focus within the dialog, closes with Escape and routes joining to enrollment', () => {
    const props = buildProps();
    const view = render(<NamespaceSwitcher {...props} />);
    const trigger = view.getByRole('button', { name: /Switch namespace/ });
    fireEvent.click(trigger);
    const join = view.getByRole('button', { name: 'Join namespace' });
    join.focus();
    fireEvent.keyDown(join, { key: 'Tab' });
    const first = view.getByRole('button', { name: 'Namespaces' });
    expect(document.activeElement).toBe(first);
    fireEvent.keyDown(first, { key: 'Tab', shiftKey: true });
    expect(document.activeElement).toBe(join);
    fireEvent.keyDown(join, { key: 'Escape' });
    expect(document.activeElement).toBe(trigger);
    expect(trigger.getAttribute('aria-expanded')).toBe('false');
    fireEvent.click(trigger);
    fireEvent.click(view.getByRole('button', { name: 'Join namespace' }));
    expect(props.onJoin).toHaveBeenCalledOnce();
    expect(view.queryByRole('dialog')).toBeNull();
  });

  it('withholds personal controls and counts even if the mode changes with mentions open', () => {
    const props = buildProps();
    const view = render(<NamespaceSwitcher {...props} />);
    fireEvent.click(view.getByRole('button', { name: /Switch namespace/ }));
    fireEvent.click(view.getByRole('button', { name: /All mentions/ }));
    view.rerender(<NamespaceSwitcher {...props} mode="readonly" />);
    expect(view.queryByText(/All mentions/)).toBeNull();
    expect(view.queryByText(request.from)).toBeNull();
    expect(view.queryByText(/unread mention/)).toBeNull();
    expect(view.getByRole('button', { name: /Profile north/ })).toBeTruthy();
  });

  it.each([['local', 'Local'], ['slack', 'Slack'], ['unknown', 'north']])(
    'labels a %s connection without a namespace and handles an empty inbox',
    (busMode, expected) => {
      const source = { ...primary, namespace: null, busMode, mentions: [] };
      const view = render(<NamespaceSwitcher {...buildProps()} namespaces={[source]} />);
      const trigger = view.getByRole('button', { name: /Switch namespace/ });
      expect(trigger.textContent).toContain(expected);
      fireEvent.click(trigger);
      fireEvent.click(view.getByRole('button', { name: /All mentions/ }));
      expect(view.getByText(/No unread mentions/)).toBeTruthy();
    },
  );

  it('pins active profile per tab in sessionStorage', () => {
    window.sessionStorage.clear();
    const dir = { defaultId: 'north', namespaces: [primary, secondary] };

    // Falls back to server defaultId when sessionStorage has no pinned profile.
    expect(readPinnedTabProfile()).toBeNull();
    expect(resolveTabProfile(dir)).toBe('north');

    // Pinning stores under the per-tab sessionStorage key and wins over server defaultId.
    pinTabProfile('south');
    expect(window.sessionStorage.getItem(TAB_PROFILE_KEY)).toBe('south');
    expect(readPinnedTabProfile()).toBe('south');
    expect(resolveTabProfile(dir)).toBe('south');

    // Explicit route selection wins over sessionStorage pin.
    expect(resolveTabProfile(dir, 'north')).toBe('north');

    // Falls back to server defaultId if the pinned profile was removed on hot-reload.
    expect(resolveTabProfile({ defaultId: 'north', namespaces: [primary] })).toBe('north');

    // Invalid profile IDs are never persisted or accepted.
    pinTabProfile('../escape');
    expect(window.sessionStorage.getItem(TAB_PROFILE_KEY)).toBe('south');
    window.sessionStorage.setItem(TAB_PROFILE_KEY, 'Invalid Profile!');
    expect(readPinnedTabProfile()).toBeNull();
    expect(resolveTabProfile(dir)).toBe('north');

    clearPinnedTabProfile();
    expect(window.sessionStorage.getItem(TAB_PROFILE_KEY)).toBeNull();
  });
});
