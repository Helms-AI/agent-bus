import type { JSX } from 'preact';
import { Button } from '../atoms/Button';
import { Mono } from '../atoms/Mono';
import { Time } from '../atoms/Time';
import { allowedExtensionActions, canUnquarantineInUi, extensionLight } from '../domain/selectors';
import type {
  AsyncStatus,
  ExtensionDetailPayload,
  ExtensionDlqEntry,
  ExtensionLogsPayload,
  ExtensionRecord,
  ExtensionMetric,
  UiMode,
} from '../domain/types';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { CopyField } from '../molecules/CopyField';
import { DataTable, type TableColumn } from '../molecules/DataTable';
import { Disclosure } from '../molecules/Disclosure';
import { InlineConfirm } from '../molecules/InlineConfirm';
import { KeyValueList, type KeyValueItem } from '../molecules/KeyValueList';
import { StateLine } from '../molecules/StateLine';

export type ExtensionAction = 'pause' | 'resume' | 'restart' | 'unquarantine';

export interface ExtensionLogsViewState {
  readonly name: string | null;
  readonly status: AsyncStatus;
  readonly data: ExtensionLogsPayload | null;
  readonly error: string | null;
}

export interface ExtensionDetailProps {
  readonly extension: ExtensionRecord;
  readonly supervisorCount: number;
  readonly detailStatus: AsyncStatus;
  readonly detail: ExtensionDetailPayload | null;
  readonly detailError: string | null;
  readonly logsState: ExtensionLogsViewState;
  readonly mode: UiMode;
  /** Busy per action, so one running action does not lock the others. */
  readonly isBusy: (action: ExtensionAction) => boolean;
  readonly onRetry: () => void;
  readonly onLoadLogs: (name: string) => void;
  readonly onPause: (name: string) => void;
  readonly onResume: (name: string) => void;
  readonly onRestart: (name: string) => void;
  readonly onUnquarantine: (name: string) => void;
}

const DLQ_COLUMNS: readonly TableColumn<ExtensionDlqEntry>[] = [
  { key: 'seq', header: 'Seq', render: (e) => <Mono value={String(e.seq)} /> },
  { key: 'error', header: 'Error', render: (e) => e.error },
  { key: 'at', header: 'At', render: (e) => <Time iso={e.at} emptyCell />, hasValue: (e) => Boolean(e.at) },
  { key: 'attempts', header: 'Attempts', render: (e) => String(e.attempts) },
];

const MONO_HEALTH_KEYS = new Set(['Delivered', 'Events written', 'Nacked', 'Queued inbound']);

function releaseTagDiffers(tag: string | null, version: string | null): boolean {
  if (!tag) return false;
  if (!version) return true;
  return tag.replace(/^v/i, '') !== version.replace(/^v/i, '');
}

function measurement({ name, value }: ExtensionMetric): KeyValueItem {
  const [field = '', stat] = name.split('.');
  const timed = field.endsWith('_ms');
  const label = (timed ? field.slice(0, -3) : field).replaceAll('_', ' ');
  const qualifier = stat?.replaceAll('_', ' ');
  const text = qualifier ? (timed ? `${qualifier} ${label}` : `${label} · ${qualifier}`) : label;
  return {
    term: text.replace(/^./, (first) => first.toUpperCase()),
    value: timed ? `${value.toLocaleString('en-US', { maximumFractionDigits: 3 })} ms` : String(value),
    mono: true,
  };
}

export function ExtensionDetail({
  extension,
  supervisorCount,
  detailStatus,
  detail,
  detailError,
  logsState,
  mode,
  isBusy,
  onRetry,
  onLoadLogs,
  onPause,
  onResume,
  onRestart,
  onUnquarantine,
}: ExtensionDetailProps): JSX.Element {
  const healthItems: KeyValueItem[] = detail
    ? Object.entries(detail.health).map(([k, v]) => ({
        term: k,
        value: v,
        mono: MONO_HEALTH_KEYS.has(k) || (k === 'Last error' && /^[a-z0-9_]+$/.test(v)),
      }))
    : [];

  const metrics = (detail?.metrics ?? []).map(measurement);

  const detailLastError = detail?.health['Last error'] ?? null;
  const quarantineReason = extension.lastError ?? detailLastError;
  const actions = allowedExtensionActions(extension);
  const isQuarantined = actions.showUnquarantine;
  const allowUiUnquarantine = isQuarantined && canUnquarantineInUi(quarantineReason);
  const hasActionButtons = allowUiUnquarantine || actions.canPause || actions.canResume || actions.canRestart;

  const factItems: KeyValueItem[] = [
    { term: 'Version', value: extension.version, mono: true },
    {
      term: 'Release tag',
      value: releaseTagDiffers(extension.releaseTag, extension.version) ? extension.releaseTag : null,
      mono: true,
    },
    { term: 'Repository', value: extension.repository, mono: true },
    { term: 'Driver', value: extension.driver === extension.type ? null : extension.driver },
    { term: 'Enabled', value: extension.enabled === false ? 'disabled' : null },
    { term: 'Supervisor', value: supervisorCount > 1 ? extension.supervisorId : null, mono: true },
    { term: 'Rooms', value: extension.rooms.length > 0 ? extension.rooms.join(', ') : null, mono: true },
    { term: 'Markers', value: extension.markers.length > 0 ? extension.markers.join(', ') : null, mono: true },
    { term: 'Restarts', value: extension.restartsTotal > 0 ? String(extension.restartsTotal) : null, mono: true },
    {
      term: 'Consecutive failures',
      value: extension.consecutiveFailures > 0 ? String(extension.consecutiveFailures) : null,
      mono: true,
    },
    {
      term: 'Next retry',
      value: extension.nextRetryAt ? <Time iso={extension.nextRetryAt} /> : null,
    },
    {
      term: 'Last error',
      value: extension.lastError && extension.lastError !== detailLastError ? extension.lastError : null,
      mono: Boolean(extension.lastError && /^[a-z0-9_]+$/.test(extension.lastError)),
    },
  ];

  const hasFacts = factItems.some((item) => item.value !== null && item.value !== undefined && item.value !== '');
  const showLogs =
    mode === 'operator' && (extension.supervised || extension.installed || Boolean(extension.supervisorId));
  const logsForThis = logsState.name === extension.name ? logsState : null;

  return (
    <>
      <section className="ck-sec">
        <p className="ck-sec-t">
          <StateLine state={extensionLight(extension.state)} word={extension.state} />
          <span className="ck-meta">{extension.type}{extension.runtime ? ` · ${extension.runtime}` : ''}</span>
        </p>
      {mode === 'operator' && hasActionButtons ? (
        <div className="actions">
          {allowUiUnquarantine ? (
            <InlineConfirm
              label="Unquarantine"
              prompt={`Unquarantine ${extension.name}?`}
              confirmLabel="Unquarantine"
              variant="primary"
              loading={isBusy('unquarantine')}
              onConfirm={() => onUnquarantine(extension.name)}
            />
          ) : null}
          {actions.canResume ? (
            <Button variant="primary" size="sm" loading={isBusy('resume')} onClick={() => onResume(extension.name)}>
              Resume
            </Button>
          ) : null}
          {actions.canPause ? (
            <Button variant="quiet" size="sm" loading={isBusy('pause')} onClick={() => onPause(extension.name)}>
              Pause
            </Button>
          ) : null}
          {actions.canRestart ? (
            <InlineConfirm
              label="Restart"
              prompt={`Restart ${extension.name}?`}
              confirmLabel="Restart"
              variant="quiet"
              loading={isBusy('restart')}
              onConfirm={() => onRestart(extension.name)}
            />
          ) : null}
        </div>
      ) : null}

      {mode === 'operator' && isQuarantined && !allowUiUnquarantine ? (
        <div className="ab-stack-v">
          <p className="muted">
            {quarantineReason
              ? 'Integrity quarantine must be cleared from the CLI after verifying the package.'
              : 'Quarantine reason is unknown. Clear it from the CLI after inspection.'}
          </p>
          <CopyField
            value={`agent-bus extension unquarantine ${extension.name}`}
            label="Copy unquarantine command"
            block
          />
        </div>
      ) : null}

      {hasFacts ? <KeyValueList items={factItems} /> : null}
      </section>

      <AsyncRegion
        status={detailStatus}
        data={detail}
        isEmpty={(d) => d === null}
        empty={{ title: 'No extension detail', description: 'Extension health has not been reported yet.' }}
        error={detailError}
        onRetry={onRetry}
      >
        {(loaded) => (
          <>
            {metrics.length > 0 && (
              <section className="ck-sec">
                <div className="ab-inline-v">
                  <h3 className="label">Worker metrics</h3>
                  <Button size="sm" aria-label="Refresh worker metrics" onClick={onRetry}>Refresh</Button>
                </div>
                <KeyValueList items={metrics.slice(0, 6)} />
                {metrics.length > 6 && (
                  <Disclosure summary={`${metrics.length - 6} more metrics`}>
                    <KeyValueList items={metrics.slice(6)} />
                  </Disclosure>
                )}
              </section>
            )}
            {healthItems.length > 0 ? (
              <section className="ck-sec">
                <h3 className="label">Health</h3>
                <KeyValueList items={healthItems} />
              </section>
            ) : null}
            {loaded && loaded.dlq.length > 0 ? (
              <section className="ck-sec">
                <h3 className="label">Dead letters · {loaded.dlq.length}</h3>
                <DataTable
                  columns={DLQ_COLUMNS}
                  rows={loaded.dlq}
                  getKey={(d) => d.id ?? `${d.seq}-${d.at ?? ''}-${d.attempts}`}
                  caption={`Dead letters for ${extension.name}`}
                  empty={{ title: 'No dead letters' }}
                />
              </section>
            ) : null}
            {metrics.length === 0 && healthItems.length === 0 && (!loaded || loaded.dlq.length === 0) ? (
              <p className="ck-sec muted">No faults or dead letters.</p>
            ) : null}
          </>
        )}
      </AsyncRegion>

      {showLogs ? (
        <section className="ck-sec">
        <Disclosure
          summary="Logs"
          onToggle={(open) => {
            if (open && logsState.name !== extension.name) {
              onLoadLogs(extension.name);
            }
          }}
        >
          <div className="ab-stack-v">
            <div className="actions">
              <Button
                variant="quiet"
                size="sm"
                loading={logsForThis?.status === 'loading'}
                onClick={() => onLoadLogs(extension.name)}
              >
                Refresh
              </Button>
            </div>
            <AsyncRegion
              status={logsForThis ? logsForThis.status : 'loading'}
              data={logsForThis?.data ?? null}
              isEmpty={(d) => d === null}
              empty={{ title: 'No stderr lines' }}
              error={logsForThis?.error ?? null}
              onRetry={() => onLoadLogs(extension.name)}
            >
              {(loaded) =>
                loaded && loaded.lines.length > 0 ? (
                  <pre className="ab-json">{loaded.lines.join('\n')}</pre>
                ) : (
                  <p className="muted">No stderr lines.</p>
                )
              }
            </AsyncRegion>
          </div>
        </Disclosure>
        </section>
      ) : null}
    </>
  );
}
