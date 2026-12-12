import type { JSX } from 'preact';
import { useEffect, useRef, useState } from 'preact/hooks';

export interface PaletteItem {
  readonly id: string;
  readonly label: string;
  readonly group: string;
  readonly keywords?: string;
  readonly detail?: string;
  readonly body?: string;
  readonly onSelect: () => void;
}

export interface CommandPaletteProps {
  readonly open: boolean;
  readonly items: readonly PaletteItem[];
  readonly onClose: () => void;
}

const PAGE_SIZE = 24;

function preview(body: string, query: string): string {
  const start = Math.max(0, body.toLowerCase().indexOf(query) - 26);
  return (start ? '…' : '') + body.slice(start, start + 110).replace(/\s+/g, ' ');
}

/** Find a room, an agent, an envelope or a command, and go there. */
export function CommandPalette({ open, items, onClose }: CommandPaletteProps): JSX.Element | null {
  const inputRef = useRef<HTMLInputElement>(null);
  const listRef = useRef<HTMLUListElement>(null);
  const openerRef = useRef<HTMLElement | null>(null);
  const chosenRef = useRef(false);
  const [limit, setLimit] = useState(PAGE_SIZE);
  const [query, setQuery] = useState('');
  const [activeIdx, setActiveIdx] = useState(0);

  useEffect(() => {
    if (open) {
      openerRef.current =
        typeof document !== 'undefined' && document.activeElement instanceof HTMLElement ? document.activeElement : null;
      chosenRef.current = false;
      setQuery('');
      setLimit(PAGE_SIZE);
      setActiveIdx(0);
      inputRef.current?.focus();
    } else if (!chosenRef.current && openerRef.current?.isConnected) {
      openerRef.current.focus();
      openerRef.current = null;
    }
  }, [open]);

  const q = query.trim().toLowerCase();
  const filtered = q
    ? items.filter(
        (item) =>
          item.label.toLowerCase().includes(q) ||
          item.group.toLowerCase().includes(q) ||
          item.detail?.toLowerCase().includes(q) ||
          item.body?.toLowerCase().includes(q) ||
          (item.keywords?.toLowerCase().includes(q) ?? false),
      )
    : items;
  const shown = filtered.slice(0, limit);
  const active = Math.max(0, Math.min(activeIdx, shown.length - 1));

  useEffect(() => {
    listRef.current?.querySelector<HTMLElement>('[aria-selected="true"]')?.scrollIntoView?.({ block: 'nearest' });
  }, [activeIdx, q]);

  if (!open) return null;

  const choose = (item: PaletteItem): void => {
    chosenRef.current = true;
    onClose();
    item.onSelect();
  };

  return (
    <div
      className="pal-back"
      onClick={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <div
        className="pal"
        role="dialog"
        aria-modal="true"
        aria-label="Search messages, rooms, agents and commands"
        onKeyDown={(e) => {
          if (e.key === 'Escape') {
            e.preventDefault();
            e.stopPropagation();
            onClose();
          } else if (e.key === 'Tab') {
            // The dialog holds focus: its only stops are the search and the close button.
            const stops = [inputRef.current, e.currentTarget.querySelector<HTMLElement>('.pal-in button')].filter(
              Boolean,
            ) as HTMLElement[];
            const idx = stops.indexOf(document.activeElement as HTMLElement);
            e.preventDefault();
            stops[(idx + (e.shiftKey ? stops.length - 1 : 1)) % stops.length]?.focus();
          }
        }}
      >
        <div className="pal-in">
          <span aria-hidden="true">&gt;</span>
          <input
            ref={inputRef}
            id="pal-q"
            type="text"
            autoComplete="off"
            spellcheck={false}
            placeholder="Search messages, rooms, agents and commands"
            aria-label="Search"
            role="combobox"
            aria-expanded="true"
            aria-controls="pal-list"
            aria-autocomplete="list"
            aria-activedescendant={shown[active] ? `pal-o-${active}` : undefined}
            value={query}
            onInput={(e) => {
              setQuery((e.currentTarget as HTMLInputElement).value);
              setActiveIdx(0);
              setLimit(PAGE_SIZE);
            }}
            onKeyDown={(e) => {
              if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
                e.preventDefault();
                const len = filtered.length;
                const next = (active + (e.key === 'ArrowDown' ? 1 : len - 1)) % len;
                if (next >= limit) setLimit(next + PAGE_SIZE);
                if (len) setActiveIdx(next);
              } else if (e.key === 'Enter' && shown[active]) {
                e.preventDefault();
                choose(shown[active]!);
              }
            }}
          />
          <button type="button" onClick={onClose}>
            Esc
          </button>
        </div>
        <ul id="pal-list" role="listbox" aria-label="Results" ref={listRef}
          onScroll={({ currentTarget: list }) => {
            if (limit < filtered.length && list.scrollHeight - list.scrollTop - list.clientHeight < 100) {
              setLimit((current) => current + PAGE_SIZE);
            }
          }}
        >
          {shown.map((item, idx) => (
            <li
              key={item.id}
              id={`pal-o-${idx}`}
              role="option"
              aria-selected={idx === active ? 'true' : 'false'}
              onClick={() => choose(item)}
              onMouseMove={() => {
                if (idx !== active) setActiveIdx(idx);
              }}
            >
              <span className="pl">
                {item.label}
                {item.detail && <small>{item.detail}{item.body && q ? ' · ' + preview(item.body, q) : ''}</small>}
              </span>
              <span className="pk">{item.group}</span>
            </li>
          ))}
          {shown.length === 0 ? (
            <li className="none" role="presentation">
              Nothing matches. Try a room name, an agent or a view.
            </li>
          ) : null}
        </ul>
        <div className="pal-f">
          <span className="label">↑ ↓ move</span>
          <span className="label">Enter open</span>
          <span className="label pal-n" aria-live="polite">
            {filtered.length === 1 ? '1 result' : `${filtered.length} results`}
          </span>
        </div>
      </div>
    </div>
  );
}
