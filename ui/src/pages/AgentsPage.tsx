import { namespaceHref } from '../domain/namespaces';
import type { JSX } from 'preact';
import { Badge } from '../atoms/Badge';
import { EmptyCell } from '../atoms/Primitives';
import { Time } from '../atoms/Time';
import { buildActorDisplayMap, scopePath } from '../domain/selectors';
import type { ActorKind, IdentityRecord, TraceScope } from '../domain/types';
import { ActorName } from '../molecules/ActorName';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { DataTable, type TableColumn } from '../molecules/DataTable';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { ViewHeader } from '../molecules/ViewHeader';
import {
  loadErrorSignal,
  loadStatusSignal,
  navigateTrace,
  refreshSnapshot,
  routeSignal,
  selectItem,
  setQueryParam,
  snapshotSignal,
} from '../state/store';
import { BusViewTemplate } from '../templates/BusViewTemplate';

type KindFilter = 'all' | ActorKind;
type LeaseFilter = 'active' | 'inactive' | 'all';

interface SessionGroup {
  readonly state: Exclude<LeaseFilter, 'all'>;
  readonly rows: readonly IdentityRecord[];
}

function expiry(session: IdentityRecord): number {
  const stamp = Date.parse(session.leaseUntil ?? '');
  return Number.isFinite(stamp) ? stamp : Number.NEGATIVE_INFINITY;
}

function knownHost(session: IdentityRecord): boolean {
  return Boolean(session.host && session.host !== 'unknown');
}

function follow(event: MouseEvent, scope: TraceScope): void {
  if (event.button !== 0 || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
  event.preventDefault();
  navigateTrace(scope);
}

/** Keep live sessions stable as leases renew. Order expired sessions by the most recent known expiry. */
export function AgentsPage(): JSX.Element {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const route = routeSignal.value;
  const rawKind = route.params['kind'];
  const kind: KindFilter = rawKind === 'agent' || rawKind === 'operator' ? rawKind : 'all';
  const rawLease = route.params['active'];
  const lease: LeaseFilter = !rawLease || rawLease === 'all' ? 'all' : rawLease === 'inactive' ? 'inactive' : 'active';
  const selected = route.selection?.kind === 'peer' ? route.selection.address : null;

  const all = snap?.identities ?? [];
  const labels = buildActorDisplayMap(all);
  const name = (p: IdentityRecord): string => labels.get(p.address) ?? p.alias;
  const byName = (a: IdentityRecord, b: IdentityRecord): number => name(a).localeCompare(name(b)) || a.address.localeCompare(b.address);
  const sessions = kind === 'all' ? all : all.filter((p) => p.actorKind === kind);
  const active = sessions.filter((p) => p.active).sort(byName);
  const inactive = sessions.filter((p) => !p.active).sort((a, b) => expiry(b) - expiry(a) || byName(a, b));
  const groups: SessionGroup[] = [];
  if (lease !== 'inactive' && active.length) groups.push({ state: 'active', rows: active });
  if (lease !== 'active' && inactive.length) groups.push({ state: 'inactive', rows: inactive });

  const self = snap?.status.identity;
  const isSelf = (p: IdentityRecord): boolean => Boolean(self && (p.address === self || p.agentName === self));
  const canMessage = (p: IdentityRecord): boolean => snap?.mode === 'operator' && p.actorKind === 'agent' && !isSelf(p);
  const showKinds = kind !== 'all' || all.some((p) => p.actorKind !== all[0]?.actorKind);

  function block({ state, rows }: SessionGroup, index: number): JSX.Element {
    const live = state === 'active';
    const title = live ? 'Active sessions' : 'Inactive sessions';
    const commonHost = rows.every((p) => knownHost(p) && p.host === rows[0]?.host) ? rows[0]?.host : null;
    const mixed = rows.some((p) => p.actorKind !== rows[0]?.actorKind);
    const columns: readonly TableColumn<IdentityRecord>[] = [
      {
        key: 'identity',
        header: mixed ? 'Identity' : rows[0]?.actorKind === 'operator' ? 'Operator' : 'Agent',
        render: (p) => (
          <>
            <ActorName
              displayName={name(p)}
              actorKind={p.actorKind}
              operator={p.operator}
              host={p.host}
              leaseActive={p.active}
              addressTitle={p.address}
            />
            {isSelf(p) ? <Badge tone="accent">You</Badge> : null}
          </>
        ),
      },
      {
        key: 'kind',
        header: 'Role',
        hasValue: () => mixed,
        render: (p) => p.actorKind === 'operator' ? 'Operator' : 'Agent',
      },
      {
        key: 'host',
        header: 'Host',
        hasValue: (p) => !commonHost && knownHost(p),
        render: (p) => knownHost(p) ? p.host : <EmptyCell />,
      },
      {
        key: 'viewing',
        header: 'Viewing',
        hasValue: (p) => live && Boolean(p.viewingRoom),
        render: (p) => {
          if (!p.viewingRoom) return <EmptyCell />;
          const scope: TraceScope = { kind: 'room', name: p.viewingRoom };
          return <a href={namespaceHref(scopePath(scope), route.connectionId)} onClick={(e) => follow(e, scope)}>#{p.viewingRoom}</a>;
        },
      },
      {
        key: 'lease',
        header: live ? 'Lease ends' : 'Lease ended',
        hasValue: (p) => Number.isFinite(expiry(p)),
        render: (p) => <Time iso={p.leaseUntil} emptyCell />,
      },
      {
        key: 'act',
        header: 'Actions',
        srHeader: true,
        hasValue: canMessage,
        render: (p) => {
          if (!canMessage(p)) return null;
          const scope: TraceScope = { kind: 'direct', peer: p.address };
          return (
            <a className="ck-mini" aria-label={`Message ${name(p)}`} href={namespaceHref(scopePath(scope), route.connectionId)} onClick={(e) => follow(e, scope)}>
              Message
            </a>
          );
        },
      },
    ];

    return (
      <section className="ck-block" style={{ '--i': String(index) }} key={state}>
        <div className="ck-block-h">
          <h2>{title}</h2>
          {commonHost ? <Badge>Host {commonHost}</Badge> : null}
        </div>
        <DataTable
          caption={title}
          columns={columns}
          rows={rows}
          getKey={(p) => p.address}
          selectedKey={selected}
          onSelect={(p) => selectItem({ kind: 'peer', address: p.address })}
          empty={{ title: 'No matching sessions' }}
        />
      </section>
    );
  }

  return (
    <BusViewTemplate
      header={
        <ViewHeader
          title="Agents and operators"
          actions={status === 'ready' && all.length > 0 ? (
            <>
              {showKinds ? (
                <SegmentedControl<KindFilter>
                  label="Show sessions"
                  value={kind}
                  options={[
                    { value: 'all', label: 'Everyone' },
                    { value: 'agent', label: 'Agents' },
                    { value: 'operator', label: 'Operators' },
                  ]}
                  onChange={(v) => setQueryParam('kind', v === 'all' ? '' : v)}
                />
              ) : null}
              <SegmentedControl<LeaseFilter>
                label="Session activity"
                value={lease}
                options={[
                  { value: 'all', label: 'All', count: sessions.length },
                  { value: 'active', label: 'Active', count: active.length },
                  { value: 'inactive', label: 'Inactive', count: inactive.length },
                ]}
                onChange={(v) => setQueryParam('active', v === 'all' ? '' : v)}
              />
            </>
          ) : null}
        />
      }
    >
      <AsyncRegion
        status={status}
        data={groups}
        isEmpty={(items) => items.length === 0}
        error={loadErrorSignal.value}
        onRetry={() => void refreshSnapshot()}
        empty={all.length
          ? { title: 'No matching sessions', description: 'Change the filters to see other sessions.' }
          : { title: 'No sessions yet', description: 'Agents and operators appear here when they connect.' }}
      >
        {(items) => items.map(block)}
      </AsyncRegion>
    </BusViewTemplate>
  );
}
