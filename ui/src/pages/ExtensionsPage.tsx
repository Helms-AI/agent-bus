import type { JSX } from 'preact';
import { Badge } from '../atoms/Badge';
import { Button } from '../atoms/Button';
import { Mono } from '../atoms/Mono';
import { EmptyCell } from '../atoms/Primitives';
import { StatusLight } from '../atoms/StatusLight';
import { Time } from '../atoms/Time';
import {
  allowedExtensionActions,
  extensionLight,
  extensionMatchesFilter,
  extensionNeedsAttention,
} from '../domain/selectors';
import type { ExtensionRecord, SupervisorNodeRecord } from '../domain/types';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { DataTable, type TableColumn } from '../molecules/DataTable';
import { Disclosure } from '../molecules/Disclosure';
import { InlineConfirm } from '../molecules/InlineConfirm';
import { KeyValueList } from '../molecules/KeyValueList';
import { SegmentedControl, type SegmentOption } from '../molecules/SegmentedControl';
import { ViewHeader } from '../molecules/ViewHeader';
import {
  isBusy,
  loadErrorSignal,
  loadExtensionDetail,
  loadStatusSignal,
  modeSignal,
  refreshSnapshot,
  routeSignal,
  runOperatorAction,
  selectItem,
  setQueryParam,
  snapshotSignal,
} from '../state/store';
import { BusViewTemplate } from '../templates/BusViewTemplate';

type ExtFilter = '' | 'attention' | 'paused' | 'ready';

const SUPERVISOR_COLUMNS: readonly TableColumn<SupervisorNodeRecord>[] = [
  { key: 'supervisor', header: 'Supervisor', render: (n) => <Mono value={n.supervisorId} ellipsis /> },
  { key: 'version', header: 'Version', render: (n) => (n.version ? <Mono value={n.version} /> : <EmptyCell />) },
  { key: 'runtimes', header: 'Runtimes', render: (n) => (n.runtimes.length > 0 ? n.runtimes.join(', ') : <EmptyCell />) },
  {
    key: 'leases',
    header: 'Leases',
    render: (n) => (n.activeLeases.length > 0 ? <Mono value={n.activeLeases.join(', ')} /> : <EmptyCell />),
  },
  { key: 'updated', header: 'Updated', render: (n) => <Time iso={n.updatedAt} emptyCell />, hasValue: (n) => Boolean(n.updatedAt) },
];

/** Runs an extension action with its own busy key, then refreshes the open detail. */
export function runExtensionAction(action: 'pause' | 'resume' | 'restart' | 'unquarantine', name: string): void {
  const verb = { pause: 'paused', resume: 'resumed', restart: 'restarted', unquarantine: 'released from quarantine' }[action];
  void runOperatorAction(
    `extension_${action}`,
    { name },
    { success: `${name} ${verb}.`, failure: `Could not ${action} ${name}` },
  ).then((res) => {
    if (res.ok && routeSignal.value.selection?.kind === 'extension' && routeSignal.value.selection.name === name) {
      void loadExtensionDetail(name);
    }
  });
}

/** Extensions: bridges, wiretaps and taps, with their state, checkpoint and dead letters. */
export function ExtensionsPage(): JSX.Element {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const error = loadErrorSignal.value;
  const route = routeSignal.value;
  const mode = modeSignal.value;

  const raw = route.params['state'] ?? '';
  const filter: ExtFilter = raw === 'attention' || raw === 'paused' || raw === 'ready' ? raw : '';
  const all = snap?.extensions ?? [];
  const supervisors = snap?.supervisors ?? [];
  const shown = all.filter((e) => extensionMatchesFilter(e, filter));
  const selected = route.selection?.kind === 'extension' ? route.selection.name : null;
  const count = (f: ExtFilter): number => all.filter((e) => extensionMatchesFilter(e, f)).length;

  const states: SegmentOption<ExtFilter>[] = [
    { value: 'attention', label: 'Needs attention', count: count('attention') },
    { value: 'paused', label: 'Paused or stopped', count: count('paused') },
    { value: 'ready', label: 'Ready', count: count('ready') },
  ];
  const options = states.filter((entry) => entry.value === filter || (entry.count && entry.count < all.length));
  const card = (ext: ExtensionRecord, n: number): JSX.Element => {
    const bad = extensionNeedsAttention(ext);
    const acts = allowedExtensionActions(ext);
    const isSel = selected === ext.name;
    return (
      <article
        key={ext.name}
        className={isSel ? 'ck-card is-sel' : 'ck-card'}
        data-tone={bad ? 'fail' : undefined}
        style={{ '--i': String(Math.min(n, 12)) }}
      >
        <header className="ck-card-h">
          <StatusLight state={extensionLight(ext.state)} />
          <h3>{ext.name}</h3>
          <Badge tone={extensionLight(ext.state) === 'ok' ? 'ok' : extensionLight(ext.state) === 'fail' ? 'bad' : 'neutral'}>{ext.state}</Badge>
          {bad ? <Badge tone="warn">Needs attention</Badge> : null}
        </header>
        <KeyValueList
          inline
          items={[
            { term: 'Runtime', value: ext.runtime ?? ext.type },
            { term: 'Mode', value: ext.mode },
            { term: 'Checkpoint', value: String(ext.checkpoint), mono: true },
            { term: 'Lag', value: ext.lag !== null ? String(ext.lag) : null, mono: true },
            { term: 'Dead letters', value: ext.dlqCount ? String(ext.dlqCount) : null, mono: true, ...(ext.dlqCount > 0 ? { tone: 'fail' as const } : {}) },
          ]}
        />
        <div className="actions">
          {mode === 'operator' && acts.canResume ? (
            <Button size="sm" variant="primary" loading={isBusy('extension_resume', ext.name)} onClick={() => runExtensionAction('resume', ext.name)}>
              Resume
            </Button>
          ) : null}
          {mode === 'operator' && acts.canPause ? (
            <Button size="sm" loading={isBusy('extension_pause', ext.name)} onClick={() => runExtensionAction('pause', ext.name)}>
              Pause
            </Button>
          ) : null}
          {mode === 'operator' && acts.canRestart ? (
            <InlineConfirm
              label="Restart"
              prompt={`Restart ${ext.name}?`}
              confirmLabel="Restart"
              loading={isBusy('extension_restart', ext.name)}
              onConfirm={() => runExtensionAction('restart', ext.name)}
            />
          ) : null}
          <Button
            size="sm"
            variant="quiet"
            aria-label={`Details for ${ext.name}`}
            aria-pressed={isSel ? 'true' : 'false'}
            onClick={() => selectItem({ kind: 'extension', name: ext.name })}
          >
            Details
          </Button>
        </div>
      </article>
    );
  };

  return (
    <BusViewTemplate
      header={
        <ViewHeader
          title="Extensions"
          subtitle={all.length ? `${all.length} configured · ${count('ready')} ready` : null}
          actions={options.length > 0 && (
            <SegmentedControl<ExtFilter>
              label="State"
              value={filter}
              options={[{ value: '', label: 'All states' }, ...options]}
              onChange={(v) => setQueryParam('state', v)}
            />
          )}
        />
      }
    >
      <AsyncRegion
        status={status}
        data={shown}
        isEmpty={(list) => list.length === 0}
        error={error}
        onRetry={() => void refreshSnapshot()}
        empty={
          filter && all.length > 0
            ? { title: 'No extensions in this state', description: 'Choose “All states” to see every extension.' }
            : {
                title: 'No extensions configured',
                description: 'Configured bridges and wiretaps report checkpoints and dead letters here.',
                command: 'agent-bus extension list',
              }
        }
      >
        {(list) => <div className="ck-cards">{list.map(card)}</div>}
      </AsyncRegion>
      {supervisors.length > 0 ? (
        <section className="ck-block" style={{ '--i': '1' }}>
          <Disclosure summary={`Supervisors (${supervisors.length})`}>
            <DataTable
              caption="Supervisors"
              columns={SUPERVISOR_COLUMNS}
              rows={supervisors}
              getKey={(n) => n.supervisorId}
              empty={{ title: 'No active supervisors' }}
            />
          </Disclosure>
        </section>
      ) : null}
    </BusViewTemplate>
  );
}
