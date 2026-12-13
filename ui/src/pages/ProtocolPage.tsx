import { Badge } from '../atoms/Badge';
import { Button } from '../atoms/Button';
import { Mono } from '../atoms/Mono';
import { EmptyCell } from '../atoms/Primitives';
import { Time } from '../atoms/Time';
import { plural, resolveActors } from '../domain/selectors';
import type { ProtocolVersion } from '../domain/types';
import { ActorName } from '../molecules/ActorName';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { CopyField } from '../molecules/CopyField';
import { DataTable, type TableColumn } from '../molecules/DataTable';
import { Disclosure } from '../molecules/Disclosure';
import { KeyValueList } from '../molecules/KeyValueList';
import { ViewHeader } from '../molecules/ViewHeader';
import { FleetAdoption } from '../organisms/FleetAdoption';
import {
  isBusy,
  loadErrorSignal,
  loadStatusSignal,
  modeSignal,
  refreshSnapshot,
  routeSignal,
  runOperatorAction,
  setQueryParam,
  snapshotSignal,
} from '../state/store';
import { BusViewTemplate } from '../templates/BusViewTemplate';

/** Protocol: the signed revision in force, its history, and which identities hold it. */
export function ProtocolPage() {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const error = loadErrorSignal.value;
  const route = routeSignal.value;
  const mode = modeSignal.value;

  const head = snap?.protocol.head ?? null;
  const versions = snap?.protocol.versions ?? [];
  const adoption = snap?.protocol.adoption ?? [];
  const actors = resolveActors(
    [...versions.flatMap((v) => (v.publishedBy ? [v.publishedBy] : [])), ...adoption.map((a) => a.identity)],
    snap?.identities ?? [],
  );

  const versionColumns: readonly TableColumn<ProtocolVersion>[] = [
    { key: 'seq', header: 'Sequence', numeric: true, render: (v) => String(v.sequence) },
    { key: 'rev', header: 'Revision', render: (v) => <Mono value={v.revision} truncate={24} /> },
    {
      key: 'by',
      header: 'Published by',
      render: (v) => {
        if (!v.publishedBy) return <EmptyCell />;
        const a = actors.get(v.publishedBy);
        return (
          <ActorName
            displayName={a?.displayName ?? v.publishedBy}
            actorKind={a?.actorKind ?? 'agent'}
            operator={a?.operator ?? null}
            host={a?.host ?? null}
            addressTitle={v.publishedBy}
          />
        );
      },
      hasValue: (v) => Boolean(v.publishedBy),
    },
    { key: 'at', header: 'At', render: (v) => <Time iso={v.at} emptyCell />, hasValue: (v) => Boolean(v.at) },
    {
      key: 'state',
      header: 'State',
      render: (v) => (v.state === 'active' ? <Badge tone="ok">active</Badge> : <Badge>superseded</Badge>),
    },
  ];

  return (
    <BusViewTemplate
      header={
        <ViewHeader
          title="Protocol"
          subtitle="The signed protocol revision in force, its history, and fleet adoption."
          actions={
            mode === 'operator' ? (
              <Button
                size="sm"
                loading={isBusy('protocol_reload')}
                onClick={() =>
                  void runOperatorAction('protocol_reload', {}, { success: 'Protocol reloaded.', failure: 'Could not reload the protocol' })
                }
              >
                Reload
              </Button>
            ) : null
          }
        />
      }
    >
      <AsyncRegion
        status={status}
        data={head}
        isEmpty={(h) => h === null}
        error={error}
        onRetry={() => void refreshSnapshot()}
        empty={{
          title: 'No active protocol',
          description: 'Publish a signed protocol bundle from the CLI to govern markers and routes.',
          command: 'agent-bus protocol show',
        }}
      >
        {(h) => (
          <section className="ck-block" style={{ '--i': '0' }}>
            <dl className="ck-stats">
              <div>
                <dt>Active id</dt>
                <dd>{h!.id}</dd>
              </div>
              <div>
                <dt>Revision</dt>
                <dd>{h!.revision ? <CopyField value={h!.revision} label="Copy the full revision digest" truncate={18} /> : 'none'}</dd>
              </div>
              <div>
                <dt>Sequence</dt>
                <dd>{h!.sequence}</dd>
              </div>
              {h!.activatedAt ? (
                <div>
                  <dt>Activated</dt>
                  <dd>
                    <Time iso={h!.activatedAt} />
                  </dd>
                </div>
              ) : null}
            </dl>
            {h!.rules.length > 0 ? (
              <Disclosure summary={`Rules and markers (${h!.rules.length})`}>
                <KeyValueList items={h!.rules.map((r) => ({ term: r.marker, value: r.summary }))} />
              </Disclosure>
            ) : null}
          </section>
        )}
      </AsyncRegion>

      <section className="ck-block" style={{ '--i': '1' }}>
        <div className="ck-block-h">
          <h2>Versions</h2>
          <span className="ck-meta">{plural(versions.length, 'version', 'versions')}</span>
        </div>
        <DataTable
          caption="Protocol versions"
          columns={versionColumns}
          rows={versions}
          getKey={(v) => `${v.sequence}-${v.revision}`}
          status={status}
          error={error}
          onRetry={() => void refreshSnapshot()}
          empty={{ title: 'No published protocol versions', command: 'agent-bus protocol show' }}
        />
      </section>

      <FleetAdoption
        rows={adoption}
        actors={actors}
        sequence={head?.sequence ?? null}
        filter={route.params['adoption']}
        onFilter={(value) => setQueryParam('adoption', value === 'all' ? '' : value)}
      />
    </BusViewTemplate>
  );
}
