import type { JSX } from 'preact';
import { adoptionCounts } from '../domain/selectors';
import type { ResolvedActor } from '../domain/selectors';
import type { LightState, ProtocolAdoptionRow, ProtocolAdoptionState } from '../domain/types';
import { ActorName } from '../molecules/ActorName';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { StateLine } from '../molecules/StateLine';

type FleetFilter = 'all' | ProtocolAdoptionState;

interface AdoptionLabel {
  readonly word: string;
  readonly light: LightState;
}

const labels: Readonly<Record<ProtocolAdoptionState, AdoptionLabel>> = {
  current: { word: 'Current', light: 'ok' },
  behind: { word: 'Behind', light: 'warn' },
  unconfirmed: { word: 'Unconfirmed', light: 'idle' },
};

export interface FleetAdoptionProps {
  readonly rows: readonly ProtocolAdoptionRow[];
  readonly actors: ReadonlyMap<string, ResolvedActor>;
  readonly sequence: number | null;
  readonly filter: string | undefined;
  readonly onFilter: (value: FleetFilter) => void;
}

/** Show each session once, with the last sequence it actually confirmed. */
export function FleetAdoption({ rows, actors, sequence, filter, onFilter }: FleetAdoptionProps): JSX.Element {
  const selected = filter === 'current' || filter === 'behind' || filter === 'unconfirmed' ? filter : 'all';
  const counts = adoptionCounts(rows);
  const visible = selected === 'all' ? rows : rows.filter((row) => row.state === selected);
  return (
    <section className="ck-block ab-adoption" aria-labelledby="fleet-title" style={{ '--i': '2' }}>
      <div className="ck-block-h">
        <h2 id="fleet-title">Fleet adoption</h2>
        {rows.length > 0 && (
          <span role="status" aria-atomic="true" className="ck-meta">
            {counts.current} current, {counts.behind} behind, {counts.unconfirmed} unconfirmed
          </span>
        )}
      </div>
      {sequence === 0 ? (
        <p className="muted">The built-in protocol uses sequence 0. Loading it does not require a receipt.</p>
      ) : counts.unconfirmed > 0 && (
        <p className="muted">Unconfirmed means the console cannot verify which sequence a session has loaded.</p>
      )}
      {rows.length > 0 && (
        <SegmentedControl<FleetFilter> label="Filter fleet adoption" value={selected} onChange={onFilter} options={[
          { value: 'all', label: 'All' },
          { value: 'current', label: labels.current.word },
          { value: 'behind', label: labels.behind.word },
          { value: 'unconfirmed', label: labels.unconfirmed.word },
        ]} />
      )}
      {visible.length ? (
        <ul className="ck-fleet" aria-label="Protocol status by session">
          {visible.map((row, index) => {
            const actor = actors.get(row.identity);
            const label = labels[row.state];
            return (
              <li key={row.identity} style={{ '--i': String(Math.min(index, 12)) }}>
                <span className="ck-f-t">
                  <ActorName
                    displayName={actor?.displayName ?? row.identity}
                    actorKind={actor?.actorKind ?? 'agent'}
                    operator={actor?.operator ?? null}
                    host={actor?.host ?? null}
                    addressTitle={row.identity}
                  />
                  <span className="ck-meta">
                    {row.sequenceHeld === null ? 'No confirmed sequence' : 'Sequence ' + row.sequenceHeld}
                  </span>
                </span>
                <StateLine state={label.light} word={label.word} />
              </li>
            );
          })}
        </ul>
      ) : (
        <p className="muted">{rows.length ? 'No sessions match this filter.' : 'No session adoption data is available.'}</p>
      )}
    </section>
  );
}
