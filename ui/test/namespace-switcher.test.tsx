import { cleanup, fireEvent, render, within } from '@testing-library/preact';
import { afterEach, describe, expect, it, vi } from 'vitest';
import type { NamespaceMention, NamespaceSummary } from '../server/namespaces';
import { NamespaceSwitcher, type NamespaceSwitcherProps } from '../src/organisms/NamespaceSwitcher';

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
    const trigger = view.getByRole('button', { name: /Switch namespace.*project · north.*2 unread mentions/ });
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
    const messages = within(view.getByRole('list', { name: 'Unread mentions' })).getAllByRole('button');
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
});
