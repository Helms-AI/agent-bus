import { act, cleanup, fireEvent, render } from '@testing-library/preact';
import { afterEach, expect, it, vi } from 'vitest';
import type { WakeView } from '../server/wake';
import { Avatar } from '../src/atoms/Avatar';
import { Icon } from '../src/atoms/Icon';
import { IconButton } from '../src/atoms/IconButton';
import { Input } from '../src/atoms/Input';
import { SkipLink } from '../src/atoms/Primitives';
import { Select } from '../src/atoms/Select';
import { Textarea } from '../src/atoms/Textarea';
import { Time } from '../src/atoms/Time';
import { WaitAge } from '../src/atoms/WaitAge';
import { ActorName } from '../src/molecules/ActorName';
import { AttentionList } from '../src/molecules/AttentionList';
import { DataTable, type DataTableProps } from '../src/molecules/DataTable';
import { EnrollDetail } from '../src/organisms/EnrollDetail';
import { WakePreferences } from '../src/organisms/WakePreferences';
import { fixtureTime } from './fixtures/operator-snapshot';

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

it('reports canonical option values and multiline edits, then reflects invalid and disabled props', () => {
  const select = vi.fn<(next: 'local' | 'shared') => void>();
  const edit = vi.fn<(next: string) => void>();
  const options = [{ value: 'local', label: 'This device' }, { value: 'shared', label: 'Team' }] as const;
  const ui = render(<>
    <Select aria-label="Scope" options={options} value="local" onValueChange={select} />
    <Textarea aria-label="Purpose" value="" onValueChange={edit} />
  </>);
  const scope = ui.getByLabelText('Scope');
  const field = ui.getByLabelText('Purpose');
  if (!(scope instanceof HTMLSelectElement && field instanceof HTMLTextAreaElement)) throw Error('Expected form fields');
  expect(scope.selectedOptions.item(0)?.textContent).toBe('This device');
  expect(field.rows).toBe(3);
  fireEvent.change(scope, { target: { value: 'shared' } });
  fireEvent.input(field, { target: { value: 'First\nSecond' } });
  expect(select).toHaveBeenCalledWith('shared');
  expect(edit).toHaveBeenCalledWith('First\nSecond');
  ui.rerender(<>
    <Select aria-label="Scope" options={options} value="shared" onValueChange={select} invalid disabled className="scope" />
    <Textarea aria-label="Purpose" value="First" rows={5} onValueChange={edit} invalid disabled className="purpose" />
    <Input aria-label="Name" className="name" value="" invalid disabled onValueChange={edit} />
  </>);
  for (const control of [scope, field, ui.getByLabelText('Name')]) {
    expect(control.getAttribute('aria-invalid')).toBe('true');
    expect(control.hasAttribute('disabled')).toBe(true);
    expect(control.classList).toContain(control.getAttribute('aria-label')?.toLowerCase());
  }
  expect(scope.value).toBe('shared');
  expect(field.rows).toBe(5);
  expect(field.value).toBe('First');
});

it('skips to the main region without changing routes and follows attention links only on demand', () => {
  const onFollow = vi.fn();
  const href = window.location.hash;
  const ui = render(<><SkipLink /><main tabIndex={-1} id="main">
    <AttentionList items={[{ id: 'retry', text: 'Retry needed', tone: 'warn', href: '#/health' }]} onFollow={onFollow} />
  </main></>);
  expect(fireEvent.click(ui.getByText('Skip to main content'))).toBe(false);
  expect(document.activeElement).toBe(ui.getByRole('main'));
  expect(window.location.hash).toBe(href);
  expect(onFollow).not.toHaveBeenCalled();
  expect(ui.getByText('Retry needed').closest('a')?.getAttribute('href')).toBe('#/health');
  fireEvent.click(ui.getByText('Retry needed'));
  expect(onFollow).toHaveBeenCalledOnce();
  ui.rerender(<AttentionList items={[]} />);
  expect(ui.getByText(/Nothing on the bus/)).toBeTruthy();
});

it('keeps decorative icons and single-letter tiles out of the operator name and named action', () => {
  const click = vi.fn();
  const ui = render(<>
    <Avatar host="tool" letters="A" />
    <Icon name="agents" className="roster" />
    <ActorName displayName="" actorKind="operator" operator={{ name: 'Owner', handle: 'owner' }} showAvatar={false} />
    <IconButton icon="details" quiet className="expand" label="Show operator" onClick={click} />
  </>);
  expect(ui.getByText('A').getAttribute('aria-hidden')).toBe('true');
  expect(ui.getByText('A').getAttribute('data-tone')).toBe('0');
  expect(ui.container.querySelector('svg.roster')?.getAttribute('aria-hidden')).toBe('true');
  expect(ui.getByText('@owner')).toBeTruthy();
  fireEvent.click(ui.getByRole('button', { name: 'Show operator' }));
  expect(click).toHaveBeenCalledOnce();
});

it('hides future and invalid ages while displaying elapsed hours and days without rounding up', () => {
  vi.useFakeTimers();
  vi.setSystemTime(new Date(fixtureTime));
  const ui = render(<>
    <WaitAge since="2026-12-14T10:56:01Z" />
    <WaitAge since="2026-12-12T08:01:00Z" />
    <WaitAge since="2026-12-15T11:00:00Z" />
    <WaitAge since="unknown" />
    <Time iso={null} emptyCell />
    <Time iso={null} />
  </>);
  expect(ui.getByText('1h 3m')).toBeTruthy();
  expect(ui.getByText('2d 3h')).toBeTruthy();
  expect(ui.container.querySelectorAll('time')).toHaveLength(2);
  expect(ui.getByText('none')).toBeTruthy();
});

it('offers recovery only when the table supplied a retry and preserves embedded controls on selection', () => {
  const onRetry = vi.fn();
  const onSelect = vi.fn();
  const props: DataTableProps<string> = {
    rows: ['review'], getKey: id => id, empty: { title: 'No rows' }, onSelect,
    columns: [{ key: 'id', header: 'Room', render: id => id },
      { key: 'actions', header: 'Actions', srHeader: true, render: id => <button>Manage {id}</button> }],
  };
  const ui = render(<DataTable {...props} status="error" error=" " />);
  expect(ui.queryByRole('button')).toBeNull();
  expect(ui.getByRole('alert').querySelector('p')).toBeNull();
  ui.rerender(<DataTable {...props} status="error" onRetry={onRetry} />);
  expect(ui.getByText('Unable to load bus data')).toBeTruthy();
  fireEvent.click(ui.getByText('Try again'));
  expect(onRetry).toHaveBeenCalledOnce();
  ui.rerender(<DataTable {...props} />);
  fireEvent.click(ui.getByText('Manage review'));
  expect(onSelect).not.toHaveBeenCalled();
  fireEvent.click(ui.getByText('review'));
  expect(onSelect).toHaveBeenCalledExactlyOnceWith('review');
});

it('keeps enrollment instructions available for manual copying when clipboard access is unavailable', () => {
  vi.useFakeTimers();
  vi.stubGlobal('navigator', { clipboard: undefined });
  const request = { id: 'request', requester: 'reviewer', host: null, fingerprint: 'sample',
    adapters: [], requestedAt: null, expiresAt: null };
  const ui = render(<EnrollDetail request={request} approveTemplate="sample command" />);
  expect(ui.getByText('sample').tagName).toBe('CODE');
  expect(ui.queryByText('Adapters')).toBeNull();
  const copy = ui.getByLabelText('Copy the approve command');
  fireEvent.click(copy);
  expect(ui.getByText(/Could not copy/)).toBeTruthy();
  expect(ui.getByText('sample command')).toBeTruthy();
  act(() => { vi.advanceTimersByTime(1000); });
  fireEvent.click(copy);
  act(() => { vi.advanceTimersByTime(1000); });
  expect(copy.textContent).toBe('Copy failed');
  act(() => { vi.advanceTimersByTime(800); });
  expect(copy.textContent).toBe('Copy');
  ui.rerender(<EnrollDetail request={{ ...request, adapters: ['local', 'nats'], fingerprint: 'one two',
    requestedAt: fixtureTime, expiresAt: fixtureTime }} approveTemplate="sample command" />);
  expect(ui.getByText('local, nats')).toBeTruthy();
  expect(ui.getByLabelText('Fingerprint words').children).toHaveLength(2);
  expect(ui.container.querySelectorAll('time')).toHaveLength(2);
});

it('polls wake status only while mounted and ignores stale responses after switching namespaces', async () => {
  vi.useFakeTimers();
  const current: WakeView = { target: 'reviewer', online: true, state: 'ready',
    modes: ['off', 'notify'], mentions: 'notify', requests: 'off' };
  let resolveFirst!: (value: WakeView) => void;
  const first = new Promise<WakeView>(resolve => { resolveFirst = resolve; });
  const wake = vi.fn<() => Promise<WakeView>>().mockReturnValueOnce(first).mockResolvedValueOnce(current)
    .mockResolvedValue({ ...current, online: false });
  const ui = render(<WakePreferences api={{ wake }} profile="local" namespace="first" />);
  ui.rerender(<WakePreferences api={{ wake }} profile="local" namespace="second" />);
  await act(async () => { await Promise.resolve(); });
  expect(ui.getByText(/reviewer · Listening/)).toBeTruthy();
  await act(async () => { resolveFirst({ ...current, target: 'old' }); });
  expect(ui.queryByText(/old · Listening/)).toBeNull();
  await act(async () => { await vi.advanceTimersByTimeAsync(10000); });
  expect(ui.getByText(/reviewer · Offline/)).toBeTruthy();
  ui.unmount();
  await vi.advanceTimersByTimeAsync(10000);
  expect(wake).toHaveBeenCalledTimes(3);
});

it('restricts launch to reply requests and preserves a failed wake draft for retry in the selected namespace', async () => {
  const initial: WakeView = { target: 'reviewer', online: true, state: 'ready',
    modes: ['off', 'notify', 'resume', 'launch'], mentions: 'notify', requests: 'off' };
  const saved: WakeView = { ...initial, requests: 'launch' };
  const wake = vi.fn<(update?: WakeView, namespace?: string) => Promise<WakeView | null>>()
    .mockResolvedValueOnce(initial).mockResolvedValueOnce(null).mockResolvedValueOnce(saved)
    .mockRejectedValueOnce(new Error('Unavailable'));
  const ui = render(<WakePreferences api={{ wake }} profile="local" namespace="notes" />);
  const launch = await ui.findByText('Launch');
  expect(launch.closest('[role=group]')?.getAttribute('aria-label')).toBe('Reply requests');
  const save = ui.getByText('Save preferences');
  expect(save.hasAttribute('disabled')).toBe(true);
  fireEvent.click(launch);
  expect(ui.getByText(/locally approved session/)).toBeTruthy();
  fireEvent.click(save);
  expect(await ui.findByText(/Could not save/)).toBeTruthy();
  expect(wake).toHaveBeenLastCalledWith(saved, 'notes');
  expect(save.hasAttribute('disabled')).toBe(false);
  fireEvent.click(save);
  expect(await ui.findByText('Saved')).toBeTruthy();
  expect(wake).toHaveBeenLastCalledWith(saved, 'notes');
  expect(save.hasAttribute('disabled')).toBe(true);
  ui.rerender(<WakePreferences api={{ wake }} profile="local" namespace="other" />);
  expect(await ui.findByText(/No local wake listener/)).toBeTruthy();
});
