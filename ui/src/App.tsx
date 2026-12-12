import { useEffect } from 'preact/hooks';
import {
  activePausedAdapters,
  busAttention,
  buildActorDisplayMap,
  directPeers,
  extensionAttentionCount,
  scopePath,
  sortRoomsByActivity,
  unreadPriorityCount,
} from './domain/selectors';
import type { NavTab, ThemePreference } from './domain/types';
import { CommandPalette, type PaletteItem } from './organisms/CommandPalette';
import { DetailsPanel } from './organisms/DetailsPanel';
import { KillSwitchBanner } from './organisms/KillSwitchBanner';
import { Sidebar, type DirectEntry } from './organisms/Sidebar';
import { StatusBar } from './organisms/StatusBar';
import { ToastStack } from './organisms/ToastStack';
import { connectionWords, TopBar } from './organisms/TopBar';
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
  navigateTab,
  navigateTrace,
  paletteOpenSignal,
  resolveEffectiveTheme,
  routeSignal,
  runOperatorAction,
  sideOpenSignal,
  snapshotSignal,
  startStoreLifecycle,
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

export function App() {
  useEffect(() => startStoreLifecycle(), []);

  const snap = snapshotSignal.value;
  const route = routeSignal.value;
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
  const hasIdentity = Boolean(selfAddr);

  const roomUnread: Record<string, number> = Object.create(null);
  for (const env of envelopes) {
    if (env.room && (!hasIdentity || !env.handled)) roomUnread[env.room] = (roomUnread[env.room] ?? 0) + 1;
  }
  const direct: DirectEntry[] = directPeers(envelopes, identities).map((d) => {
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
  const attention = busAttention(snap);

  const paletteItems: PaletteItem[] = [
    ...(hasIdentity
      ? [
          { id: 'go:inbox', label: 'Inbox', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'inbox' }) },
          { id: 'go:requests', label: 'Open requests', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'requests' }) },
          { id: 'go:timeouts', label: 'Timeouts', group: 'Mailbox', onSelect: () => navigateTrace({ kind: 'timeouts' }) },
        ]
      : []),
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
        onSelect: () => navigate({ tab: 'agents', selection: { kind: 'peer', address: i.address }, params: {} }),
      })),
    ...envelopes
      .slice(-40)
      .reverse()
      .map((env) => ({
        id: `env:${env.id}`,
        label: `${env.marker} ${env.subject || env.id.slice(0, 8)}`,
        group: 'Envelope',
        keywords: `${env.id} ${env.from} ${env.room ?? ''}`,
        onSelect: () =>
          navigate({
            tab: 'rooms',
            trace: env.room ? { kind: 'room', name: env.room } : { kind: 'inbox' },
            selection: { kind: 'env', id: env.id },
            params: {},
          }),
      })),
    ...(['system', 'dark', 'light'] as readonly ThemePreference[]).map((pref) => ({
      id: `theme:${pref}`,
      label: `Theme: ${pref}`,
      group: 'Display',
      onSelect: () => applyTheme(pref),
    })),
  ];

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

  const connWords = connectionWords(conn);
  const lastEnv = envelopes.length > 0 ? envelopes[envelopes.length - 1]! : null;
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
          connection={conn}
          mode={mode}
          actingOperator={operator}
          theme={theme}
          resolvedTheme={resolvedTheme}
          sideOpen={sideOpen}
          detailsOpen={detailsOpen}
          isMac={IS_MAC}
          homeHref={scopePath(homeScope)}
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
          tab={route.tab}
          scope={route.trace}
          hasIdentity={hasIdentity}
          inboxUnread={unreadPriorityCount(envelopes)}
          openRequestsCount={snap?.openRequestIds.length ?? 0}
          timeoutsCount={snap?.timeoutIds.length ?? 0}
          rooms={sortedRooms}
          archivedCount={snap?.archivedRoomsCount ?? 0}
          roomUnread={roomUnread}
          direct={direct}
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
          pausedAdapters={pausedAdapters}
          mode={mode}
          busy={isBusy('adapter_resume', pausedAdapters.find((a) => a.adapter === 'ALL') ? 'ALL' : pausedAdapters[0]?.adapter ?? '')}
          onResume={(adapter) =>
            void runOperatorAction('adapter_resume', { adapter }, { success: adapter === 'ALL' ? 'Every adapter resumed.' : `${adapter} resumed.`, failure: 'Could not resume' })
          }
        />
      }
      main={page}
      details={
        <DetailsPanel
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
      statusBar={
        <StatusBar
          busState={pausedAdapters.length > 0 ? 'paused' : conn.status === 'connected' ? 'live' : conn.status}
          busWord={pausedAdapters.length > 0 ? 'paused' : conn.status === 'connected' ? 'live' : connWords.text.toLowerCase()}
          modeWord={mode === 'operator' ? (operator ? `operator @${operator.handle}` : 'operator') : 'read only'}
          activeAgents={identities.filter((i) => i.actorKind === 'agent' && i.active).length}
          transport={snap?.status.busMode ?? null}
          last={lastEnv ? `${lastEnv.marker} from ${labels.get(lastEnv.from) ?? lastEnv.fromAlias}` : null}
        />
      }
      dock={<ToastStack toasts={toasts} onDismiss={dismissToast} />}
      palette={
        <CommandPalette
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
