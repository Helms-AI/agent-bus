import { BusApiClient } from '../api/client';
import { WakePreferences } from '../organisms/WakePreferences';
import type { ComponentChildren } from 'preact';
import { useState } from 'preact/hooks';
import { Badge } from '../atoms/Badge';
import { Button } from '../atoms/Button';
import { Mono } from '../atoms/Mono';
import { EmptyCell } from '../atoms/Primitives';
import { Time } from '../atoms/Time';
import { resolveActors } from '../domain/selectors';
import type {
  AdapterState,
  ConfigExplainRow,
  DoctorCheck,
  DoctorLevel,
  NatsBucket,
  NatsGrant,
  ThemePreference,
} from '../domain/types';
import { ActorName } from '../molecules/ActorName';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { DataTable, type TableColumn } from '../molecules/DataTable';
import { Disclosure } from '../molecules/Disclosure';
import { InlineConfirm } from '../molecules/InlineConfirm';
import { KeyValueList, type KeyValueItem } from '../molecules/KeyValueList';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { StateLine } from '../molecules/StateLine';
import { ViewHeader } from '../molecules/ViewHeader';
import {
  applyTheme,
  configStateSignal,
  doctorStateSignal,
  isBusy,
  loadConfigAndTopology,
  loadDoctor,
  loadErrorSignal,
  loadStatusSignal,
  modeSignal,
  refreshSnapshot,
  runOperatorAction,
  snapshotSignal,
  themeSignal,
  topologyStateSignal,
} from '../state/store';
import { BusViewTemplate } from '../templates/BusViewTemplate';

const DOCTOR_WORDS: Readonly<Record<DoctorLevel, string>> = { ok: 'passing', warn: 'warning', fail: 'failing' };

function Panel({ index, title, extra, wide, children }: { readonly index: number; readonly title: string; readonly extra?: ComponentChildren; readonly wide?: boolean; readonly children: ComponentChildren }) {
  return (
    <section className={wide ? 'panel ck-wide' : 'panel'} style={{ '--i': String(index) }}>
      <div className="panel-h">
        <h2 className="label">{title}</h2>
        {extra}
      </div>
      <div className="panel-b">{children}</div>
    </section>
  );
}

const DOCTOR_COLUMNS: readonly TableColumn<DoctorCheck>[] = [
  { key: 'id', header: 'Check', render: (c) => <Mono value={c.id} ellipsis /> },
  {
    key: 'level',
    header: 'Result',
    render: (c) => <StateLine state={c.level} word={DOCTOR_WORDS[c.level]} />,
  },
  { key: 'detail', header: 'Detail', render: (c) => c.detail },
];

const CONFIG_COLUMNS: readonly TableColumn<ConfigExplainRow>[] = [
  { key: 'key', header: 'Key', render: (r) => <Mono value={r.key} /> },
  { key: 'value', header: 'Value', render: (r) => <Mono value={r.value} /> },
  { key: 'source', header: 'Source', render: (r) => r.source },
];

const BUCKET_COLUMNS: readonly TableColumn<NatsBucket>[] = [
  { key: 'name', header: 'Name', render: (b) => <Mono value={b.name} /> },
  { key: 'kind', header: 'Kind', render: (b) => b.kind },
];

const GRANT_COLUMNS: readonly TableColumn<NatsGrant>[] = [
  {
    key: 'subject',
    header: 'Subject',
    render: (g) => (
      <span className="ab-inline-v">
        <Mono value={g.subject} />
        {g.broad ? <Badge tone="warn">broad</Badge> : null}
      </span>
    ),
  },
  { key: 'publish', header: 'Publish', render: (g) => (g.publish ? 'yes' : 'no') },
  { key: 'subscribe', header: 'Subscribe', render: (g) => (g.subscribe ? 'yes' : 'no') },
];

export function HealthPage() {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const error = loadErrorSignal.value;
  const mode = modeSignal.value;
  const theme = themeSignal.value;
  const doctorState = doctorStateSignal.value;
  const configState = configStateSignal.value;
  const topoState = topologyStateSignal.value;

  const [showAllDoctor, setShowAllDoctor] = useState(false);
  const [configLoaded, setConfigLoaded] = useState(false);

  const summary = snap?.status;
  const adapters = snap?.adapters ?? [];
  const identities = snap?.identities ?? [];
  const service = snap?.service;
  const updates = snap?.updates;

  // H2 + K5: Resolve paused_by and status.identity addresses through shared resolveActors helper
  const resolvedActors = resolveActors(
    [
      ...adapters.filter((a) => !a.pausedViaAll && Boolean(a.pausedBy)).map((a) => a.pausedBy!),
      ...(summary?.identity ? [summary.identity] : []),
    ],
    identities,
  );

  const identityActor = summary?.identity ? resolvedActors.get(summary.identity) : null;
  const statusItems: KeyValueItem[] = [
    { term: 'Version', value: summary?.version, mono: true },
    { term: 'Mode', value: summary?.busMode },
    { term: 'Routes', value: summary && summary.routes.length > 0 ? summary.routes.join(', ') : null },
    { term: 'Endpoint', value: summary?.endpointHost ?? 'local', mono: true },
    {
      term: 'Identity',
      value: summary?.identity ? (
        <ActorName
          displayName={identityActor?.displayName ?? summary.identity}
          actorKind={identityActor?.actorKind ?? 'agent'}
          operator={identityActor?.operator ?? null}
          addressTitle={summary.identity}
        />
      ) : null,
    },
  ];

  const adapterColumns: readonly TableColumn<AdapterState>[] = [
    { key: 'adapter', header: 'Adapter', render: (a) => <Mono value={a.adapter} /> },
    {
      key: 'state',
      header: 'State',
      render: (a) =>
        a.pausedViaAll ? (
          <StateLine state="fail" word="paused by ALL" />
        ) : a.paused ? (
          <StateLine state="fail" word="paused" />
        ) : (
          <StateLine state="ok" word="active" />
        ),
    },
    {
      key: 'since',
      header: 'Paused since',
      render: (a) => (a.pausedViaAll ? <EmptyCell /> : <Time iso={a.pausedSince} emptyCell />),
      hasValue: (a) => !a.pausedViaAll && Boolean(a.pausedSince),
    },
    {
      key: 'by',
      header: 'Paused by',
      render: (a) => {
        if (a.pausedViaAll || !a.pausedBy) return <EmptyCell />;
        const resolved = resolvedActors.get(a.pausedBy);
        return (
          <ActorName
            displayName={resolved?.displayName ?? a.pausedBy}
            actorKind={resolved?.actorKind ?? 'agent'}
            operator={resolved?.operator ?? null}
            addressTitle={a.pausedBy}
          />
        );
      },
      hasValue: (a) => !a.pausedViaAll && Boolean(a.pausedBy),
    },
    {
      key: 'reason',
      header: 'Reason',
      render: (a) => (!a.pausedViaAll && a.reason ? a.reason : <EmptyCell />),
      hasValue: (a) => !a.pausedViaAll && Boolean(a.reason),
    },
    ...(mode === 'operator'
      ? [
          {
            key: 'action',
            header: 'Action',
            srHeader: true,
            // The banner is the one place to resume ALL; rows paused by ALL have no action of their own.
            hasValue: (a: AdapterState) => !a.pausedViaAll,
            render: (a: AdapterState) => {
              if (a.pausedViaAll) return <EmptyCell />;
              if (a.paused && a.adapter === 'ALL') {
                return (
                  <InlineConfirm
                    label="Resume"
                    prompt="Resume every adapter?"
                    confirmLabel="Resume all"
                    variant="primary"
                    loading={isBusy('adapter_resume', 'ALL')}
                    onConfirm={() =>
                      void runOperatorAction('adapter_resume', { adapter: 'ALL' }, { success: 'Every adapter resumed.', failure: 'Could not resume' })
                    }
                  />
                );
              }
              if (a.paused) {
                return (
                  <Button
                    size="sm"
                    variant="primary"
                    loading={isBusy('adapter_resume', a.adapter)}
                    onClick={() =>
                      void runOperatorAction('adapter_resume', { adapter: a.adapter }, { success: `${a.adapter} resumed.`, failure: `Could not resume ${a.adapter}` })
                    }
                  >
                    Resume
                  </Button>
                );
              }
              return a.adapter === 'ALL' ? (
                <InlineConfirm
                  label="Pause all"
                  prompt="Pause every adapter? Nothing leaves the bus until you resume."
                  confirmLabel="Pause all"
                  variant="danger"
                  loading={isBusy('adapter_pause', 'ALL')}
                  onConfirm={() =>
                    void runOperatorAction('adapter_pause', { adapter: 'ALL' }, { success: 'Every adapter paused.', failure: 'Could not pause' })
                  }
                />
              ) : (
                <InlineConfirm
                  label="Pause"
                  prompt={`Pause ${a.adapter}?`}
                  confirmLabel="Pause"
                  variant="danger"
                  loading={isBusy('adapter_pause', a.adapter)}
                  onConfirm={() =>
                    void runOperatorAction('adapter_pause', { adapter: a.adapter }, { success: `${a.adapter} paused.`, failure: `Could not pause ${a.adapter}` })
                  }
                />
              );
            },
          },
        ]
      : []),
  ];

  const doctorReport = doctorState.data;
  const doctorChecks = doctorReport?.checks ?? [];
  const visibleDoctorChecks = showAllDoctor
    ? doctorChecks
    : doctorChecks.filter((c) => c.level !== 'ok');

  const serviceItems: KeyValueItem[] = [
    {
      term: 'Service',
      value: service ? <StateLine state={service.healthy ? 'ok' : 'fail'} word={service.state || (service.healthy ? 'healthy' : 'unhealthy')} /> : null,
    },
    { term: 'Supervisor', value: service?.supervisorId, mono: true },
    { term: 'Started', value: service?.startedAt ? <Time iso={service.startedAt} /> : null },
    { term: 'Uptime', value: service?.uptime },
    { term: 'Current version', value: updates?.currentVersion ?? summary?.version, mono: true },
    {
      term: 'Latest version',
      value: updates?.latestVersion ? (
        <span className="ab-inline-v">
          <Mono value={updates.latestVersion} />
          {updates.updateAvailable ? <Badge tone="warn">update available</Badge> : null}
        </span>
      ) : null,
    },
    {
      term: 'Failed extensions',
      value:
        service && service.failedExtensions.length > 0 ? (
          <ul className="ab-plain-l">
            {service.failedExtensions.map((item) => (
              <li key={item.name}>
                <Mono value={item.name} /> <span>{item.reason}</span>
              </li>
            ))}
          </ul>
        ) : null,
      tone: 'fail',
    },
  ];

  return (
    <BusViewTemplate
      header={<ViewHeader title="Health" subtitle="Transport status, adapter kill switches, diagnostics and configuration." />}
    >
      <div className="ck-health">
        <Panel index={0} title="Status">
          <KeyValueList items={statusItems} />
        </Panel>

        <Panel
          index={1}
          title="Doctor"
          extra={
            <div className="actions">
              {doctorChecks.length > 0 ? (
                <Button variant="quiet" size="sm" onClick={() => setShowAllDoctor((v) => !v)}>
                  {showAllDoctor ? 'Show issues only' : `Show all (${doctorChecks.length})`}
                </Button>
              ) : null}
              <Button size="sm" loading={doctorState.status === 'loading'} onClick={() => void loadDoctor(false)}>
                Run doctor
              </Button>
            </div>
          }
        >
          {doctorReport?.ranAt ? (
            <p className="ck-meta">
              Last run <Time iso={doctorReport.ranAt} /> · {doctorReport.ok} passing, {doctorReport.warn} warning, {doctorReport.fail} failing
            </p>
          ) : null}
          <DataTable
            caption="Doctor checks"
            columns={DOCTOR_COLUMNS}
            rows={visibleDoctorChecks}
            getKey={(c) => c.id}
            status={doctorState.status}
            error={doctorState.error}
            onRetry={() => void loadDoctor(false)}
            empty={{
              title: doctorReport ? 'All checks passing' : 'Doctor has not run yet',
              description: doctorReport
                ? `${doctorReport.ok} passing checks. Choose Show all to see every check.`
                : 'Run doctor to verify configuration, state permissions and transport health.',
            }}
          />
        </Panel>

        <Panel index={2} title="Adapters" wide>
          <DataTable
            caption="Adapters"
            columns={adapterColumns}
            rows={adapters}
            getKey={(a) => a.adapter}
            status={status}
            error={error}
            onRetry={() => void refreshSnapshot()}
            empty={{
              title: 'No adapters reported',
              description: 'Configured transport adapters appear here once the bus responds.',
              command: 'agent-bus status',
            }}
          />
        </Panel>

        <Panel index={3} title="Service and updates">
          <KeyValueList items={serviceItems} />
        </Panel>

        <Panel index={4} title="Config provenance">
          <Disclosure
            summary="Show configuration keys"
            onToggle={(open) => {
              if (open && !configLoaded) {
                setConfigLoaded(true);
                void loadConfigAndTopology();
              }
            }}
          >
            <DataTable
              caption="Configuration keys"
              columns={CONFIG_COLUMNS}
              rows={configState.data}
              getKey={(r) => r.key}
              status={configState.status}
              error={configState.error}
              onRetry={() => void loadConfigAndTopology()}
              empty={{
                title: 'No configuration rows',
                description: 'Effective configuration keys, with secrets redacted, appear here.',
                command: 'agent-bus config explain',
              }}
            />
            {summary?.busMode === 'nats' ? (
              <>
                <h3 className="label">NATS stream and buckets</h3>
                <AsyncRegion
                  status={topoState.status}
                  data={topoState.data}
                  isEmpty={(t) => t === null}
                  error={topoState.error}
                  onRetry={() => void loadConfigAndTopology()}
                  empty={{ title: 'NATS topology unavailable', description: 'Stream, buckets and subject grants appear when using NATS.' }}
                >
                  {(topo) => (
                    <>
                      <KeyValueList items={[{ term: 'Stream', value: topo!.stream, mono: true }]} />
                      <DataTable
                        caption="KV buckets"
                        columns={BUCKET_COLUMNS}
                        rows={topo!.buckets}
                        getKey={(b) => b.name}
                        empty={{ title: 'No KV buckets reported' }}
                      />
                      <h3 className="label">Subject grants</h3>
                      <DataTable
                        caption="Subject grants"
                        columns={GRANT_COLUMNS}
                        rows={topo!.grants}
                        getKey={(g) => g.subject}
                        empty={{ title: 'No subject grants reported' }}
                      />
                    </>
                  )}
                </AsyncRegion>
              </>
            ) : null}
          </Disclosure>
        </Panel>

        {mode==='operator' && snap?.status.namespace && snap.status.connectionId ?
          <Panel index={5} title="Session wakeup">
            <WakePreferences api={new BusApiClient('.',snap.status.connectionId)} key={snap.status.connectionId+':'+snap.status.namespace} profile={snap.status.connectionId} namespace={snap.status.namespace}/>
          </Panel>:null}
        <Panel index={6} title="Display">
          <p className="ck-meta">Theme for this console on this device.</p>
          <SegmentedControl<ThemePreference>
            label="Theme"
            value={theme}
            options={[
              { value: 'system', label: 'System' },
              { value: 'dark', label: 'Dark' },
              { value: 'light', label: 'Light' },
            ]}
            onChange={applyTheme}
          />
        </Panel>
      </div>
    </BusViewTemplate>
  );
}
