import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import { ExtensionDetail, type ExtensionDetailProps } from '../src/organisms/ExtensionDetail';
import { Feed, type FeedProps } from '../src/organisms/Feed';
import { FleetAdoption, type FleetAdoptionProps } from '../src/organisms/FleetAdoption';
import { NamespaceSwitcher, type NamespaceSwitcherProps } from '../src/organisms/NamespaceSwitcher';

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it('uses a modal even with no profiles, preserves focus in a closed drawer and accepts native cancellation', () => {
  const props: NamespaceSwitcherProps = { namespaces: [], activeId: '', mode: 'operator',
    onSelect: vi.fn(), onJump: vi.fn(), onJoin: vi.fn() };
  const showModal = vi.fn(function (this: HTMLDialogElement) { this.open = true; });
  const close = vi.fn(function (this: HTMLDialogElement) { this.open = false; });
  const prototype = HTMLDialogElement.prototype;
  const modal = Object.getOwnPropertyDescriptor(prototype, 'showModal');
  const closer = Object.getOwnPropertyDescriptor(prototype, 'close');
  try {
    Object.defineProperties(prototype, { showModal: { configurable: true, value: showModal },
      close: { configurable: true, value: close } });
    const ui = render(<><button aria-controls="side">Drawer</button><NamespaceSwitcher {...props} /></>);
    const trigger = ui.getByTitle('Switch namespace · Namespaces');
    fireEvent.click(trigger);
    expect(showModal).toHaveBeenCalledOnce();
    expect(ui.getByText('No profiles available.')).toBeTruthy();
    const dialog = ui.getByRole('dialog');
    expect(fireEvent.keyDown(dialog, { key: 'ArrowUp' })).toBe(true);
    expect(fireEvent.keyDown(dialog, { key: 'Tab', shiftKey: true })).toBe(false);
    expect(dialog.contains(document.activeElement)).toBe(true);
    vi.spyOn(trigger, 'focus').mockImplementation(() => {});
    expect(fireEvent(dialog, new Event('cancel', { cancelable: true }))).toBe(false);
    expect(close).toHaveBeenCalledOnce();
    expect(ui.queryByRole('dialog')).toBeNull();
    expect(document.activeElement).toBe(ui.getByText('Drawer'));
  } finally {
    if (modal) Object.defineProperty(prototype, 'showModal', modal);
    else Reflect.deleteProperty(prototype, 'showModal');
    if (closer) Object.defineProperty(prototype, 'close', closer);
    else Reflect.deleteProperty(prototype, 'close');
  }
});

it('focuses the first available namespace when the requested profile is no longer present', () => {
  const profile = { id: 'shared', namespace: 'notes', busMode: 'nats', connected: true,
    identity: 'owner', mentions: [] };
  const props: NamespaceSwitcherProps = { namespaces: [profile, { ...profile, id: 'local' }], activeId: 'missing',
    mode: 'readonly', onSelect: vi.fn(), onJump: vi.fn(), onJoin: vi.fn() };
  const ui = render(<NamespaceSwitcher {...props} />);
  fireEvent.click(ui.getByTitle('Switch namespace · missing'));
  const dialog = ui.getByRole('dialog');
  expect(document.activeElement).toBe(ui.getByText('Profile shared').closest('button'));
  act(() => ui.getByLabelText('Close namespace switcher').focus());
  fireEvent.keyDown(dialog, { key: 'ArrowUp' });
  expect(document.activeElement).toBe(ui.getByText('Profile local').closest('button'));
  fireEvent.click(dialog);
  expect(ui.queryByRole('dialog')).toBeNull();
  expect(props.onSelect).not.toHaveBeenCalled();
});

it('expands earlier replies and focuses the log when a matching row has no action buttons', () => {
  const escape = vi.fn((key: string) => key.replaceAll('"', '\\"'));
  vi.stubGlobal('CSS', { escape });
  const row: FeedProps<string>['renderRow'] = id => <li data-timeline-key={id} key={id}>{id}</li>;
  const props: FeedProps<string> = {
    items: ['root'], getKey: id => id, renderRow: row, label: 'Timeline', collapseThreshold: 1,
    status: 'ready', error: null, empty: { title: 'No messages' }, onHighlightKey: vi.fn(),
  };
  const ui = render(<Feed {...props} />);
  const log = ui.getByRole('log');
  expect(ui.getByText('root')).toBeTruthy();
  ui.rerender(<Feed {...props} jumpNonce={1} jumpTargetKey="absent" />);
  expect(props.onHighlightKey).not.toHaveBeenCalled();
  const replies: FeedProps<string> = { ...props, getChildren: () => ['old"reply', 'latest'],
    renderChild: (id, _parent, i) => row(id, i) };
  ui.rerender(<Feed {...replies} />);
  expect(ui.queryByText('old"reply')).toBeNull();
  fireEvent.click(ui.getByRole('button', { name: 'Show 1 earlier reply' }));
  expect(ui.getByText('old"reply')).toBeTruthy();
  ui.rerender(<Feed {...replies} jumpNonce={2} jumpTargetKey={'old"reply'} />);
  expect(escape).toHaveBeenCalledWith('old"reply');
  expect(document.activeElement).toBe(log);
  expect(props.onHighlightKey).toHaveBeenCalledWith('old"reply');
});

it('presents unlisted identities, distinguishing a filter miss from absent adoption data', () => {
  const props: FleetAdoptionProps = {
    rows: [{ identity: 'unknown', sequenceHeld: null, state: 'unconfirmed', lagging: false }],
    actors: new Map(), sequence: 3, filter: undefined, onFilter: vi.fn(),
  };
  const ui = render(<FleetAdoption {...props} />);
  expect(ui.getByText('unknown')).toBeTruthy();
  expect(ui.getByText('No confirmed sequence')).toBeTruthy();
  ui.rerender(<FleetAdoption {...props} filter="behind" />);
  expect(ui.getByText('No sessions match this filter.')).toBeTruthy();
  ui.rerender(<FleetAdoption {...props} rows={[]} />);
  expect(ui.getByText('No session adoption data is available.')).toBeTruthy();
});

it('attributes log refresh to the right extension and avoids presenting missing facts or stale logs', () => {
  const name = 'recorder';
  const props: ExtensionDetailProps = {
    extension: { name, type: 'sink', runtime: null, driver: 'sink', mode: 'supervised', state: 'ready',
      supervised: true, installed: true, enabled: true, version: null, releaseTag: 'preview', repository: null,
      supervisorId: null, rooms: ['notes'], markers: ['INFO'], restartsTotal: 0, consecutiveFailures: 0,
      nextRetryAt: null, lastError: null, checkpoint: 0, lag: null, dlqCount: 1 },
    supervisorCount: 1, detailStatus: 'ready', detailError: null,
    detail: { name, health: {}, dlq: [{ id: null, seq: 5, at: null, error: 'Deferred', attempts: 1 }] },
    logsState: { name, status: 'ready', data: { name, supervisorId: null, fsmState: null, source: null, lines: [] }, error: null },
    mode: 'operator', isBusy: () => false, onRetry: vi.fn(), onLoadLogs: vi.fn(), onPause: vi.fn(),
    onRestart: vi.fn(), onResume: vi.fn(), onUnquarantine: vi.fn(),
  };
  const ui = render(<ExtensionDetail {...props} />);
  for (const label of ['preview', 'notes', 'INFO', 'Deferred']) expect(ui.getByText(label)).toBeTruthy();
  expect(ui.queryByText('At')).toBeNull();
  fireEvent.click(ui.getByText('Logs'));
  expect(ui.getByText('No stderr lines.')).toBeTruthy();
  fireEvent.click(ui.getByText('Refresh'));
  expect(props.onLoadLogs).toHaveBeenCalledExactlyOnceWith(name);
  const empty = { ...props.extension, releaseTag: null, rooms: [], markers: [], supervised: false, installed: false };
  ui.rerender(<ExtensionDetail {...props} extension={empty} />);
  expect(ui.queryByText('Release tag')).toBeNull();
  expect(ui.queryByText('Logs')).toBeNull();
  ui.rerender(<ExtensionDetail {...props} extension={{ ...empty, supervisorId: 'primary' }}
    logsState={{ name: 'other', status: 'ready', error: null,
      data: { name: 'other', supervisorId: null, fsmState: null, source: null, lines: ['Unrelated log'] } }} />);
  expect(ui.getByText('Logs')).toBeTruthy();
  expect(ui.queryByText('Unrelated log')).toBeNull();
});
