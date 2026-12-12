import { namespaceHref } from '../domain/namespaces';
import type { ComponentChildren, JSX } from 'preact';
import { useState } from 'preact/hooks';
import { Count } from '../atoms/Count';
import { Avatar } from '../atoms/Avatar';
import { Button } from '../atoms/Button';
import { Icon, type IconName } from '../atoms/Icon';
import { Input } from '../atoms/Input';
import { avatarHostOf, avatarLetters, scopePath, type RoomSender } from '../domain/selectors';
import type { ActorKind, NavTab, RoomRecord, TraceScope, UiMode } from '../domain/types';
import { Disclosure } from '../molecules/Disclosure';
import { Field } from '../molecules/Field';
import { SenderFilter } from '../molecules/SenderFilter';
import { NavItem } from '../molecules/NavItem';

const LABEL_MAX = 24;
const DIRECT_VISIBLE_CAP = 8;

export interface DirectEntry {
  readonly peer: string;
  readonly label: string;
  readonly unread: number;
  readonly actorKind: ActorKind;
  readonly host: string | null;
  readonly leaseActive: boolean;
}

export interface SidebarMe {
  readonly displayName: string;
  readonly actorKind: ActorKind;
  readonly host: string | null;
}

export interface SidebarProps {
  readonly namespaceControl: JSX.Element;
  readonly connectionId?: string | undefined;
  readonly tab: NavTab;
  readonly scope: TraceScope;
  readonly hasIdentity: boolean;
  readonly inboxUnread: number;
  readonly mentionCount?: number;
  readonly onJumpMention?: () => void;
  readonly openRequestsCount: number;
  readonly timeoutsCount: number;
  readonly rooms: readonly RoomRecord[];
  readonly archivedCount: number;
  readonly roomUnread: Readonly<Record<string, number>>;
  readonly senders: readonly RoomSender[];
  readonly activeSender: string;
  readonly onFilterSender: (address: string) => void;
  readonly transport: string;
  readonly activeAgents: number;
  readonly direct: readonly DirectEntry[];
  readonly extensionAttention: number;
  readonly pendingEnroll: number;
  readonly mode: UiMode;
  readonly me: SidebarMe | null;
  readonly createBusy?: boolean;
  readonly onSelectScope: (scope: TraceScope) => void;
  readonly onSelectTab: (tab: NavTab) => void;
  readonly onExpandArchived?: () => void;
  readonly onCreateRoom?: (name: string, purpose: string) => Promise<boolean>;
}

const BUS_VIEWS: readonly { readonly tab: NavTab; readonly label: string; readonly icon: IconName }[] = [
  { tab: 'agents', label: 'Agents and operators', icon: 'agents' },
  { tab: 'records', label: 'Records', icon: 'records' },
  { tab: 'protocol', label: 'Protocol', icon: 'protocol' },
  { tab: 'extensions', label: 'Extensions', icon: 'extensions' },
  { tab: 'enrollment', label: 'Enrollment', icon: 'enrollment' },
  { tab: 'health', label: 'Health', icon: 'health' },
];

function Section({ id, title, extra, children }: { readonly id: string; readonly title: string; readonly extra?: ComponentChildren; readonly children: ComponentChildren }) {
  return (
    <section className="ck-nav-sec" aria-labelledby={`nav-${id}`}>
      <div className="ck-nav-h">
        <h2 className="label" id={`nav-${id}`}>
          {title}
        </h2>
        {extra}
      </div>
      {children}
    </section>
  );
}

/** Where you can go: your mailbox, the rooms, direct lines and the bus views. */
export function Sidebar({
  namespaceControl,
  connectionId,
  tab,
  scope,
  hasIdentity,
  inboxUnread,
  mentionCount = 0,
  onJumpMention,
  openRequestsCount,
  timeoutsCount,
  rooms,
  archivedCount,
  roomUnread,
  direct,
  senders, activeSender, onFilterSender, transport, activeAgents,
  extensionAttention,
  pendingEnroll,
  mode,
  me,
  createBusy = false,
  onSelectScope,
  onSelectTab,
  onExpandArchived,
  onCreateRoom,
}: SidebarProps): JSX.Element {
  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState('');
  const [newPurpose, setNewPurpose] = useState('');
  const [archivedLoaded, setArchivedLoaded] = useState(false);

  const inRooms = tab === 'rooms';
  const isScope = (kind: TraceScope['kind'], key?: string): boolean => {
    if (!inRooms || scope.kind !== kind) return false;
    if (scope.kind === 'room') return scope.name === key;
    if (scope.kind === 'direct') return scope.peer === key;
    return true;
  };

  const openRooms = rooms.filter((r) => r.state === 'open');
  const archivedRooms = rooms.filter((r) => r.state === 'archived');
  const totalArchived = Math.max(archivedCount, archivedRooms.length);
  const visibleDirect = direct.slice(0, DIRECT_VISIBLE_CAP);
  const overflowDirect = direct.slice(DIRECT_VISIBLE_CAP);
  const activeInOverflow = inRooms && scope.kind === 'direct' && overflowDirect.some((d) => d.peer === scope.peer);

  const submitCreate = async (): Promise<void> => {
    if (!onCreateRoom || !newName.trim()) return;
    const ok = await onCreateRoom(newName.trim(), newPurpose.trim());
    if (ok) {
      setNewName('');
      setNewPurpose('');
      setCreating(false);
    }
  };

  const roomItem = (room: RoomRecord) => (
    <NavItem
      key={room.name}
      href={namespaceHref(scopePath({ kind: 'room', name: room.name }), connectionId)}
      label={room.name}
      title={`#${room.name}`}
      truncate={LABEL_MAX}
      leading={
        <span className="ck-hash" aria-hidden="true">
          #
        </span>
      }
      count={roomUnread[room.name] ?? 0}
      countUnit={hasIdentity ? 'unread' : 'messages'}
      active={isScope('room', room.name)}
      onSelect={() => onSelectScope({ kind: 'room', name: room.name })}
    />
  );

  const directItem = (entry: DirectEntry) => (
    <NavItem
      key={entry.peer}
      href={namespaceHref(scopePath({ kind: 'direct', peer: entry.peer }), connectionId)}
      label={entry.label}
      truncate={LABEL_MAX}
      title={entry.peer}
      leading={
        <Avatar
          host={avatarHostOf(entry.actorKind, entry.host)}
          letters={avatarLetters(entry.label, entry.actorKind, entry.host)}
          small
          leaseActive={entry.leaseActive}
        />
      }
      count={hasIdentity ? entry.unread : 0}
      active={isScope('direct', entry.peer)}
      onSelect={() => onSelectScope({ kind: 'direct', peer: entry.peer })}
    />
  );

  return (
    <>
      <div className="ck-side-scroll">
        {hasIdentity && mode === 'operator' ? (
          <Section id="mailbox" title="Mailbox">
            <ul>
              <NavItem
                href={namespaceHref('#/inbox', connectionId)}
                label="Inbox"
                leading={<Icon name="inbox" />}
                count={inboxUnread}
                active={isScope('inbox')}
                onSelect={() => onSelectScope({ kind: 'inbox' })}
              />
              {mentionCount > 0 && onJumpMention && (
                <li aria-live="polite">
                  <button type="button" className="ck-nav-i is-unread ab-mention-jump"
                    title="Jump to the oldest unread mention" onClick={onJumpMention}>
                    <b aria-hidden="true">@</b>
                    <span className="ck-nav-t">Mentions</span>
                    <Count value={mentionCount} unit="unread. Jump to the oldest mention" />
                  </button>
                </li>
              )}
              <NavItem
                href={namespaceHref('#/requests', connectionId)}
                label="Open requests"
                leading={<Icon name="requests" />}
                count={openRequestsCount}
                countTone="warn"
                countUnit="waiting"
                active={isScope('requests')}
                onSelect={() => onSelectScope({ kind: 'requests' })}
              />
              <NavItem
                href={namespaceHref('#/timeouts', connectionId)}
                label="Timeouts"
                leading={<Icon name="timeouts" />}
                count={timeoutsCount}
                countTone="fail"
                countUnit="timed out"
                active={isScope('timeouts')}
                onSelect={() => onSelectScope({ kind: 'timeouts' })}
              />
            </ul>
          </Section>
        ) : null}

        <Section id="namespace" title="Namespace">
          {namespaceControl}
        </Section>

        <Section
          id="rooms"
          title="Rooms"
          extra={
            mode === 'operator' && onCreateRoom ? (
              <button
                type="button"
                className="ck-mini"
                aria-expanded={creating ? 'true' : 'false'}
                aria-controls="room-new"
                onClick={() => setCreating((v) => !v)}
              >
                {creating ? 'Cancel' : 'New'}
              </button>
            ) : null
          }
        >
          {creating && mode === 'operator' ? (
            <form
              className="ck-room-new"
              id="room-new"
              noValidate
              onSubmit={(e) => {
                e.preventDefault();
                void submitCreate();
              }}
            >
              <Field id="rn-name" label="Room name">
                <Input id="rn-name" value={newName} placeholder="ops-triage" onValueChange={setNewName} />
              </Field>
              <Field id="rn-purpose" label="Purpose">
                <Input
                  id="rn-purpose"
                  value={newPurpose}
                  placeholder="Coordination topic"
                  onValueChange={setNewPurpose}
                />
              </Field>
              <div className="actions">
                <Button type="submit" variant="primary" size="sm" loading={createBusy} disabled={!newName.trim()}>
                  Create room
                </Button>
              </div>
            </form>
          ) : null}
          {openRooms.length > 0 ? (
            <ul>{openRooms.map(roomItem)}</ul>
          ) : (
            <p className="ab-nav-none">No open rooms.</p>
          )}
          {totalArchived > 0 ? (
            <Disclosure
              summary={`Archived (${totalArchived})`}
              className="ck-arch"
              onToggle={(isOpen) => {
                if (isOpen && !archivedLoaded) {
                  setArchivedLoaded(true);
                  onExpandArchived?.();
                }
              }}
            >
              {archivedRooms.length > 0 ? (
                <ul>{archivedRooms.map(roomItem)}</ul>
              ) : (
                <p className="ab-nav-none">Loading archived rooms.</p>
              )}
            </Disclosure>
          ) : null}
        </Section>

        {senders.length > 1 && (
          <Section id="senders" title="Senders">
            <SenderFilter senders={senders} selected={activeSender} onChange={onFilterSender} />
          </Section>
        )}
        {direct.length > 0 ? (
          <Section id="direct" title="Direct">
            <ul>{visibleDirect.map(directItem)}</ul>
            {overflowDirect.length > 0 ? (
              <Disclosure summary={`Show all (${direct.length})`} defaultOpen={activeInOverflow}>
                <ul>{overflowDirect.map(directItem)}</ul>
              </Disclosure>
            ) : null}
          </Section>
        ) : null}

        <Section id="bus" title="Bus">
          <ul>
            {BUS_VIEWS.map((view) => (
              <NavItem
                key={view.tab}
                href={namespaceHref(`#/${view.tab}`, connectionId)}
                label={view.label}
                leading={<Icon name={view.icon} />}
                {...(view.tab === 'extensions'
                  ? { count: extensionAttention, countTone: 'fail' as const, countUnit: 'need attention' }
                  : view.tab === 'enrollment'
                    ? { count: pendingEnroll, countTone: 'warn' as const, countUnit: 'requests' }
                    : {})}
                active={tab === view.tab}
                onSelect={() => onSelectTab(view.tab)}
              />
            ))}
          </ul>
        </Section>
      </div>
      <div className="ck-me">
        {me ? (
          <Avatar host={avatarHostOf(me.actorKind, me.host)} letters={avatarLetters(me.displayName, me.actorKind, me.host)} />
        ) : null}
        <div className="ck-me-t">
          {me ? <b className="ck-who">{me.displayName}</b> : <b className="ck-who">{transport.toUpperCase() || 'Connecting'}</b>}
          <span className="label">{me && transport ? transport + ' · ' : ''}{activeAgents} active {activeAgents === 1 ? 'agent' : 'agents'}</span>
        </div>
      </div>
    </>
  );
}
