import type { JSX } from 'preact';
import { useEffect, useRef, useState } from 'preact/hooks';
import { formatAbsoluteTime } from '../domain/selectors';
import type { IdentityRecord, RoomReader } from '../domain/types';

interface SeenBadgeProps {
  readonly readers: readonly RoomReader[];
  readonly identities: readonly IdentityRecord[];
  readonly details?: boolean;
}

export function SeenBadge({ readers, identities, details }: SeenBadgeProps): JSX.Element | null {
  const [open, setOpen] = useState(false);
  const button = useRef<HTMLButtonElement>(null);
  const previous = useRef(readers);
  useEffect(() => {
    const before = previous.current;
    previous.current = readers;
    if (readers.some(reader => !before.some(old => old.address === reader.address)) &&
        window.matchMedia?.('(prefers-reduced-motion: no-preference)').matches) {
      button.current?.animate?.([{ transform: 'scale(1)' }, { transform: 'scale(1.13)' },
        { transform: 'scale(1)' }], { duration: 260 });
    }
  }, [readers]);
  if (!readers.length) return null;

  const labels = readers.map(reader => {
    const actor = identities.find(identity => identity.address === reader.address);
    const name = actor?.actorKind === 'operator' ? actor.operator?.handle : actor?.agentName ?? actor?.mailbox;
    return name ? '@' + name : actor?.alias || 'Room member';
  });
  const lines = readers.map((reader, index) => {
    const name = labels[index];
    const suffix = labels.indexOf(name ?? '') !== labels.lastIndexOf(name ?? '') ? ' · ' + reader.address.slice(-4) : '';
    return name + suffix + ' at ' + formatAbsoluteTime(reader.at);
  });
  return (
    <div className="ab-seen">
      <button type="button" ref={button} className="ab-seen-count" aria-expanded={open}
        aria-label={'Seen by ' + lines.join(', ')}
        onMouseEnter={() => setOpen(true)} onMouseLeave={() => { if (document.activeElement !== button.current) setOpen(false); }}
        onFocus={() => setOpen(true)} onBlur={() => setOpen(false)}
        onClick={event => { event.stopPropagation(); setOpen(true); }}
        onKeyDown={event => {
          if (event.key === 'Escape' && open) { event.stopPropagation(); setOpen(false); }
          if (event.key === 'Enter' || event.key === ' ') event.stopPropagation();
        }}>
        <span aria-hidden="true">👀</span> {readers.length}
      </button>
      {open && !details && <span className="ab-seen-list" role="tooltip">Seen by {lines.join(', ')}</span>}
      {details && <ul>{readers.map((reader, i) =>
        <li key={reader.address}>{lines[i]} · <code>{reader.address}</code></li>)}</ul>}
    </div>
  );
}
