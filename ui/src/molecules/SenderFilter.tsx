import type { JSX } from 'preact';
import { Avatar } from '../atoms/Avatar';
import type { RoomSender } from '../domain/selectors';
import { Disclosure } from './Disclosure';

export interface SenderFilterProps {
  readonly senders: readonly RoomSender[];
  readonly selected: string;
  readonly onChange: (address: string) => void;
}

const VISIBLE = 6;

export function SenderFilter({ senders, selected, onChange }: SenderFilterProps): JSX.Element {
  const rows = (list: readonly RoomSender[]): JSX.Element => (
    <ul className="ck-nav-list">
      {list.map((s) => (
        <li key={s.address}>
          <button className="ck-nav-i ab-sender" type="button" aria-pressed={s.address === selected}
            title={`${s.label} · ${s.count} messages in this room`}
            onClick={() => onChange(s.address === selected ? '' : s.address)}>
            <Avatar host={s.host} letters={s.letters} small leaseActive={s.active} />
            <span className="ck-nav-t">{s.label}</span>
            <span className="ab-total">{s.count}</span>
          </button>
        </li>
      ))}
    </ul>
  );
  const extra = senders.slice(VISIBLE);
  return (
    <>
      {rows(senders.slice(0, VISIBLE))}
      {extra.length > 0 && (
        <Disclosure summary={`${extra.length} more senders`} defaultOpen={extra.some((s) => s.address === selected)}>
          {rows(extra)}
        </Disclosure>
      )}
    </>
  );
}
