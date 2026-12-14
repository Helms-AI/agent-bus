import { cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { NavItem } from '../src/molecules/NavItem';
import { CommandPalette, type PaletteItem } from '../src/organisms/CommandPalette';
import { Sidebar, type SidebarProps } from '../src/organisms/Sidebar';
import { TopBar, type TopBarProps } from '../src/organisms/TopBar';

afterEach(cleanup);

it('keeps selected senders and direct peers visible past the sidebar limits', () => {
  const props: SidebarProps = {
    namespaceControl: <span>Local</span>, tab: 'rooms', scope: { kind: 'direct', peer: 'peer8' },
    hasIdentity: true, inboxUnread: 2, mentionCount: 1, onJumpMention: vi.fn(),
    openRequestsCount: 3, timeoutsCount: 1, rooms: [], archivedCount: 0, roomUnread: {},
    senders: Array.from({ length: 8 }, (_, i) => ({
      address: 'sender' + i, label: 'Sender ' + i, host: 'codex', letters: 'S', active: false, count: 2,
    })),
    activeSender: 'sender7', onFilterSender: vi.fn(), transport: '', activeAgents: 1,
    direct: Array.from({ length: 10 }, (_, i) => ({
      peer: 'peer' + i, label: 'Person ' + i, actorKind: 'operator', leaseActive: true, host: null, unread: 1,
    })),
    extensionAttention: 2, pendingEnroll: 3, mode: 'operator', me: null,
    onSelectScope: vi.fn(), onSelectTab: vi.fn(),
  };
  const ui = render(<Sidebar {...props} />);
  expect(ui.getByText('Connecting')).toBeTruthy();
  expect(ui.getByText('Show all (10)').closest('details')?.open).toBe(true);
  expect(ui.getByText('2 more senders').closest('details')?.open).toBe(true);
  expect(ui.getByTitle('peer8').getAttribute('aria-current')).toBe('page');
  fireEvent.click(ui.getByText('Sender 7'));
  expect(props.onFilterSender).toHaveBeenCalledWith('');
  fireEvent.click(ui.getByText('Mentions'));
  expect(props.onJumpMention).toHaveBeenCalledOnce();
  for (const label of ['Inbox', 'Open requests', 'Timeouts', 'Person 9', 'Enrollment']) {
    fireEvent.click(ui.getByText(label));
  }
  expect(props.onSelectScope).toHaveBeenCalledTimes(4);
  expect(props.onSelectScope).toHaveBeenNthCalledWith(1, { kind: 'inbox' });
  expect(props.onSelectScope).toHaveBeenNthCalledWith(2, { kind: 'requests' });
  expect(props.onSelectScope).toHaveBeenNthCalledWith(3, { kind: 'timeouts' });
  expect(props.onSelectScope).toHaveBeenNthCalledWith(4, { kind: 'direct', peer: 'peer9' });
  expect(props.onSelectTab).toHaveBeenCalledWith('enrollment');
  ui.rerender(<Sidebar {...props} mode="readonly" hasIdentity={false} />);
  expect(ui.queryByText('Mailbox')).toBeNull();
  expect(ui.getByTitle('peer8').textContent).not.toContain('unread');
});

it('allows browser navigation for modified clicks and preserves full labels on truncated links', () => {
  const onSelect = vi.fn();
  const title = 'A room with a long name';
  const ui = render(<NavItem href="#/rooms/long" label={title} truncate={10} onSelect={onSelect} />);
  const link = ui.getByTitle(title);
  expect(link.textContent).not.toBe(title);
  for (const event of [{ metaKey: true }, { shiftKey: true }, { ctrlKey: true }, { button: 1 }]) {
    expect(fireEvent.click(link, event)).toBe(true);
  }
  expect(onSelect).not.toHaveBeenCalled();
  expect(fireEvent.click(link)).toBe(false);
  expect(onSelect).toHaveBeenCalledOnce();
});

it('reports connection changes and maps the active theme and platform to the top bar controls', () => {
  const props: TopBarProps = {
    hasNamespaceActivity: true, connection: { status: 'connecting', attempt: 0, reason: null },
    mode: 'readonly', actingOperator: null, theme: 'system', resolvedTheme: 'light',
    sideOpen: true, detailsOpen: true, isMac: true, homeHref: '#/inbox', onHome: vi.fn(),
    onToggleSide: vi.fn(), onToggleDetails: vi.fn(), onOpenPalette: vi.fn(), onToggleTheme: vi.fn(),
  };
  const ui = render(<TopBar {...props} />);
  expect(ui.getByRole('status').textContent).toContain('Connecting');
  expect(ui.getByText('⌘ K')).toBeTruthy();
  fireEvent.click(ui.getByLabelText('Rooms and bus views, activity in other namespaces'));
  fireEvent.click(ui.getByLabelText('Theme: System (light). Switch to dark.'));
  expect(props.onToggleSide).toHaveBeenCalledOnce();
  expect(props.onToggleTheme).toHaveBeenCalledOnce();
  ui.rerender(<TopBar {...props} connection={{ status: 'reconnecting', attempt: 3, reason: null }} theme="light" />);
  expect(ui.getByLabelText('Theme: Light. Switch to dark.')).toBeTruthy();
  expect(ui.getByRole('status').textContent).toContain('Reconnecting, attempt 3');
  for (const reason of ['Offline', null]) {
    ui.rerender(<TopBar {...props} connection={{ status: 'disconnected', attempt: 3, reason }}
      theme="dark" resolvedTheme="dark" />);
    expect(ui.getByLabelText('Theme: Dark. Switch to light.')).toBeTruthy();
    expect(ui.getByRole('status').textContent).toBe(reason ? 'Disconnected: Offline' : 'Disconnected');
  }
});

it('pages search results, wraps to the last command and lets a pointer override keyboard selection', () => {
  const items: PaletteItem[] = Array.from({ length: 50 }, (_, i) => ({
    id: String(i), label: 'Room ' + i, group: 'Rooms', onSelect: vi.fn(),
  }));
  const onClose = vi.fn();
  const ui = render(<CommandPalette open items={items} onClose={onClose} />);
  const input = ui.getByRole('combobox');
  const list = ui.getByRole('listbox');
  expect(list.querySelectorAll('[role=option]')).toHaveLength(24);
  Object.defineProperties(list, { scrollHeight: { value: 1200 }, clientHeight: { value: 400 } });
  fireEvent.scroll(list);
  expect(list.querySelectorAll('[role=option]')).toHaveLength(24);
  fireEvent.scroll(list, { target: { scrollTop: 790 } });
  expect(list.querySelectorAll('[role=option]')).toHaveLength(48);
  fireEvent.keyDown(input, { key: 'ArrowUp' });
  expect(list.querySelectorAll('[role=option]')).toHaveLength(50);
  expect(input.getAttribute('aria-activedescendant')).toBe('pal-o-49');
  const option = ui.getByText('Room 27');
  fireEvent.mouseMove(option);
  fireEvent.mouseMove(option);
  expect(input.getAttribute('aria-activedescendant')).toBe('pal-o-27');
  fireEvent.click(option);
  expect(onClose).toHaveBeenCalledOnce();
  expect(items[27]?.onSelect).toHaveBeenCalledOnce();
});

it('keeps keyboard focus inside search until dismissed and restores the opener on cancel', () => {
  const onClose = vi.fn();
  const content = (open: boolean) => <><button>Launch</button>
    <CommandPalette open={open} items={[]} onClose={onClose} /></>;
  const ui = render(content(false));
  const opener = ui.getByText('Launch');
  opener.focus();
  ui.rerender(content(true));
  const input = ui.getByRole('combobox');
  expect(document.activeElement).toBe(input);
  fireEvent.keyDown(input, { key: 'Tab' });
  expect(document.activeElement).toBe(ui.getByText('Esc'));
  fireEvent.keyDown(ui.getByText('Esc'), { key: 'Tab', shiftKey: true });
  expect(document.activeElement).toBe(input);
  fireEvent.keyDown(input, { key: 'ArrowDown' });
  fireEvent.keyDown(input, { key: 'Enter' });
  fireEvent.click(ui.getByRole('dialog'));
  expect(onClose).not.toHaveBeenCalled();
  fireEvent.click(ui.getByRole('dialog').parentElement!);
  expect(onClose).toHaveBeenCalledOnce();
  ui.rerender(content(false));
  expect(document.activeElement).toBe(opener);
});
