import { roomAudience } from '../server/attention';
import { namespaceHref } from './domain/namespaces';
import { directorySignal, namespaceRows, startNamespaceDirectory } from './state/namespaceDirectory';
import { NamespaceSwitcher } from './organisms/NamespaceSwitcher';
import { mentionReads } from './state/mentionReads';
import { Fragment, type JSX } from 'preact';
import { useEffect } from 'preact/hooks';
import {
  activePausedAdapters,
  busAttention,
  buildActorDisplayMap,
  directPeers,
  extensionAttentionCount,
  formatAbsoluteTime,
  openRequestCount,
  scopePath,
  roomSenders,
  sortRoomsByActivity,
  unreadPriorityCount,
} from './domain/selectors';
import type { NavTab, ThemePreference } from './domain/types';
import { CommandPalette, type PaletteItem } from './organisms/CommandPalette';
import { DetailsPanel } from './organisms/DetailsPanel';
import { KillSwitchBanner } from './organisms/KillSwitchBanner';
import { Sidebar, type DirectEntry } from './organisms/Sidebar';
import { ToastStack } from './organisms/ToastStack';
import { TopBar } from './organisms/TopBar';
import { AgentsPage } from './pages/AgentsPage';
import { ConversationPage } from './pages/ConversationPage';
import { DetailsContext } from './pages/DetailsContext';
import { EnrollmentPage } from './pages/EnrollmentPage';
import { ExtensionsPage } from './pages/ExtensionsPage';
import { HealthPage } from './pages/HealthPage';
import { ProtocolPage } from './pages/ProtocolPage';
import { RecordsPage } from './pages/RecordsPage';
import {
  actingOperatorSignal,
  applyTheme,
  connectionSignal,
  detailsOpenSignal,
  dismissToast,
  isBusy,
  loadArchivedRooms,
  modeSignal,
  navigate,
  messageJumpSignal,
  setQueryParam,
  navigateTab,
  navigateTrace,
  paletteOpenSignal,
  resolveEffectiveTheme,
  routeSignal,
  runOperatorAction,
  sideOpenSignal,
  snapshotSignal,
  startStoreLifecycle,
  switchNamespace,
  themeSignal,
  toastsSignal,
} from './state/store';
import { ConsoleShell } from './templates/ConsoleShell';

const VIEWS: readonly { readonly tab: NavTab; readonly label: string }[] = [
  { tab: 'agents', label: 'Agents and operators' },
  { tab: 'records', label: 'Records' },
  { tab: 'protocol', label: 'Protocol' },
  { tab: 'extensions', label: 'Extensions' },
  { tab: 'enrollment', label: 'Enrollment' },
  { tab: 'health', label: 'Health' },
];

const IS_MAC = typeof navigator !== 'undefined' && /Mac|iP(hone|ad|od)/.test(navigator.platform || navigator.userAgent);

export function App(): JSX.Element {
  useEffect(() => startStoreLifecycle(), []);
  useEffect(() => startNamespaceDirectory(), []);

  const snap = snapshotSignal.value;
  const route = routeSignal.value;
  const directory = directorySignal.value;
  const namespaces = namespaceRows(directory, snap);
  const activeId = route.connectionId ?? snap?.status.connectionId ?? directory?.defaultId ?? '';
  const conn = connectionSignal.value;
  const mode = modeSignal.value;
  const operator = actingOperatorSignal.value;
  const theme = themeSignal.value;
  const sideOpen = sideOpenSignal.value;
  const detailsOpen = detailsOpenSignal.value;
  const paletteOpen = paletteOpenSignal.value;
  const toasts = toastsSignal.value;

  const envelopes = snap?.envelopes ?? [];
  const rooms = snap?.rooms ?? [];
  const identities = snap?.identities ?? [];
  const idByAddr = new Map(identities.map((i) => [i.address, i]));
  const selfAddr = snap?.status.identity ?? null;
  const selfId = selfAddr ? idByAddr.get(selfAddr) ?? null : null;
  const resolvedTheme = resolveEffectiveTheme(theme);
  const hasIdentity = mode === 'operator' && Boolean(selfAddr);
  const mentions = mentionReads.unread(snap);
  const nextMention = mentions[0];
  const jumpToMessage = (id: string, room: string | null, peer: string): void => {
    navigateTrace(room ? { kind: 'room', name: room } : { kind: 'direct', peer });
    if (window.matchMedia?.('(max-width: 1179px)').matches) detailsOpenSignal.value = false;
    messageJumpSignal.value = id;
  };

  const roomUnread: Record<string, number> = Object.create(null);
  for (const env of envelopes) {
    const room = roomAudience(env);
    if (room && (!hasIdentity || !env.handled)) roomUnread[room] = (roomUnread[room] ?? 0) + 1;
  }
  const direct: DirectEntry[] = directPeers(hasIdentity ? envelopes : [], identities, selfAddr).map((d) => {
    const id = idByAddr.get(d.peer);
    const env = envelopes.find((e) => e.from === d.peer);
    return {
      peer: d.peer,
      label: d.label,
      unread: d.unread,
      actorKind: id?.actorKind ?? env?.actorKind ?? 'agent',
      host: id?.host ?? null,
      leaseActive: id?.active ?? false,
    };
  });

  const labels = buildActorDisplayMap(
    identities.map((i) => ({ address: i.address, actorKind: i.actorKind, operator: i.operator, alias: i.alias, agentName: i.agentName })),
  );
  const me = selfId
    ? { displayName: labels.get(selfId.address) ?? selfId.alias, actorKind: selfId.actorKind, host: selfId.host }
    : operator
      ? { displayName: `@${operator.handle}`, actorKind: 'operator' as const, host: null }
      : null;

  const pausedAdapters = activePausedAdapters(snap?.adapters ?? []);
  const attention = busAttention(snap).map((item) => ({ ...item, href: namespaceHref(item.href, route.connectionId) }));

  const paletteItems: PaletteItem[] = paletteOpen ? [
    ...(hasIdentity
      ? [
          { id: 'go:inbox', label: 'Inbox', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'inbox' }) },
          { id: 'go:requests', label: 'Open requests', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'requests' }) },
          { id: 'go:timeouts', label: 'Timeouts', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'timeouts' }) },
        ]
      : []),
    ...namespaces.filter((row) => row.id !== activeId).map((row) => ({
      id: 'namespace:' + row.id, label: row.namespace || row.id, detail: row.id,
      keywords: row.id, group: 'Switch namespace', onSelect: () => switchNamespace(row.id),
    })),
    ...VIEWS.map((v) => ({ id: `view:${v.tab}`, label: v.label, group: 'Bus view', onSelect: () => navigateTab(v.tab) })),
    ...rooms.map((room) => ({
      id: `room:${room.name}`,
      label: `#${room.name}`,
      group: room.state === 'archived' ? 'Archived room' : 'Room',
      keywords: room.purpose ?? '',
      onSelect: () => navigateTrace({ kind: 'room', name: room.name }),
    })),
    ...identities
      .filter((i) => i.address !== selfAddr)
      .map((i) => ({
        id: `peer:${i.address}`,
        label: labels.get(i.address) ?? i.alias,
        group: i.actorKind === 'operator' ? 'Operator' : 'Agent',
        keywords: `${i.address} ${i.host}`,
        onSelect: () => {
          navigate({ tab: 'agents', selection: { kind: 'peer', address: i.address }, params: {} });
          detailsOpenSignal.value = true;
        },
      })),
    ...(['system', 'dark', 'light'] as readonly ThemePreference[]).map((pref) => ({
      id: `theme:${pref}`,
      label: `Theme: ${pref}`,
      group: 'Display',
      onSelect: () => applyTheme(pref),
    })),
    ...envelopes.slice().reverse().map((env) => ({
      id: `env:${env.id}`,
      label: env.subject || env.marker,
      group: 'Message',
      detail: `${labels.get(env.from) ?? env.fromAlias} · ${roomAudience(env) ? '#' + env.room : 'Direct'} · ${formatAbsoluteTime(env.ts)}`,
      body: env.body,
      keywords: `${env.id} ${env.from} ${env.marker} ${env.ts}`,
      onSelect: () => jumpToMessage(env.id, roomAudience(env), env.from === selfAddr ? env.to : env.from),
    })),
  ] : [];

  let page;
  switch (route.tab) {
    case 'agents':
      page = <AgentsPage />;
      break;
    case 'records':
      page = <RecordsPage />;
      break;
    case 'protocol':
      page = <ProtocolPage />;
      break;
    case 'extensions':
      page = <ExtensionsPage />;
      break;
    case 'enrollment':
      page = <EnrollmentPage />;
      break;
    case 'health':
      page = <HealthPage />;
      break;
    case 'rooms':
    default:
      page = <ConversationPage key="conversation" />;
      break;
  }

  const sortedRooms = sortRoomsByActivity(rooms, envelopes);
  const homeScope = hasIdentity ? ({ kind: 'inbox' } as const) : sortedRooms[0] ? ({ kind: 'room', name: sortedRooms[0].name } as const) : ({ kind: 'inbox' } as const);

  return (
    <ConsoleShell
      sideOpen={sideOpen}
      detailsOpen={detailsOpen}
      onScrim={() => {
        sideOpenSignal.value = false;
        if (window.matchMedia?.('(max-width: 1179px)').matches) detailsOpenSignal.value = false;
      }}
      topBar={
        <TopBar
          hasNamespaceActivity={mode === 'operator' && namespaces.some((row) => row.id !== activeId && row.mentions.length > 0)}
          connection={conn}
          mode={mode}
          actingOperator={operator}
          theme={theme}
          resolvedTheme={resolvedTheme}
          sideOpen={sideOpen}
          detailsOpen={detailsOpen}
          isMac={IS_MAC}
          homeHref={namespaceHref(scopePath(homeScope), route.connectionId)}
          onHome={() => navigateTrace(homeScope)}
          onToggleSide={() => {
            sideOpenSignal.value = !sideOpenSignal.value;
          }}
          onToggleDetails={() => {
            detailsOpenSignal.value = !detailsOpenSignal.value;
          }}
          onOpenPalette={() => {
            paletteOpenSignal.value = true;
          }}
          onToggleTheme={() => applyTheme(resolvedTheme === 'dark' ? 'light' : 'dark')}
        />
      }
      sidebar={
        <Sidebar
          key={activeId}
          namespaceControl={
            <NamespaceSwitcher namespaces={namespaces} activeId={activeId} mode={mode}
              onSelect={(id) => switchNamespace(id)} onJump={switchNamespace}
              onJoin={() => navigate({ tab: 'enrollment', params: { join: '1' }, selection: null })} />
          }
          connectionId={route.connectionId}
          tab={route.tab}
          scope={route.trace}
          hasIdentity={hasIdentity}
          inboxUnread={unreadPriorityCount(envelopes)}
          mentionCount={mentions.length}
          onJumpMention={() => {
            if (nextMention) jumpToMessage(nextMention.id, roomAudience(nextMention), nextMention.from);
          }}
          openRequestsCount={openRequestCount(snap)}
          timeoutsCount={snap?.timeoutIds.length ?? 0}
          rooms={sortedRooms}
          archivedCount={snap?.archivedRoomsCount ?? 0}
          roomUnread={roomUnread}
          direct={direct}
          senders={route.tab === 'rooms' && route.trace.kind === 'room' ? roomSenders(route.trace.name, envelopes, idByAddr) : []}
          activeSender={route.params['from'] ?? ''}
          onFilterSender={(address) => setQueryParam('from', address)}
          transport={snap?.status.busMode ?? ''}
          activeAgents={identities.filter((i) => i.actorKind === 'agent' && i.active).length}
          extensionAttention={extensionAttentionCount(snap)}
          pendingEnroll={snap?.enrollment.pending.length ?? 0}
          mode={mode}
          me={me}
          createBusy={isBusy('room_create')}
          onSelectScope={navigateTrace}
          onSelectTab={navigateTab}
          onExpandArchived={() => void loadArchivedRooms()}
          onCreateRoom={async (name, purpose) => {
            const res = await runOperatorAction('room_create', { name, purpose }, { target: '', success: `#${name} created.`, failure: 'Could not create the room' });
            if (res.ok) navigateTrace({ kind: 'room', name });
            return res.ok;
          }}
        />
      }
      banner={
        <KillSwitchBanner
          key={activeId}
          pausedAdapters={pausedAdapters}
          mode={mode}
          busy={isBusy('adapter_resume', pausedAdapters.find((a) => a.adapter === 'ALL') ? 'ALL' : pausedAdapters[0]?.adapter ?? '')}
          onResume={(adapter) =>
            void runOperatorAction('adapter_resume', { adapter }, { success: adapter === 'ALL' ? 'Every adapter resumed.' : `${adapter} resumed.`, failure: 'Could not resume' })
          }
        />
      }
      main={<Fragment key={activeId}>{page}</Fragment>}
      details={
        <DetailsPanel
          key={activeId}
          context={<DetailsContext />}
          attention={attention}
          onFollowAttention={() => {
            if (window.matchMedia?.('(max-width: 1179px)').matches) detailsOpenSignal.value = false;
          }}
          onClose={() => {
            detailsOpenSignal.value = false;
          }}
        />
      }
      dock={<ToastStack toasts={toasts} onDismiss={dismissToast} />}
      palette={
        <CommandPalette
          key={activeId}
          open={paletteOpen}
          items={paletteItems}
          onClose={() => {
            paletteOpenSignal.value = false;
          }}
        />
      }
    />
  );
}
