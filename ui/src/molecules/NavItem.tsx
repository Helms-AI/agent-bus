import type { ComponentChildren } from 'preact';
import { Count } from '../atoms/Count';
import { middleTruncate } from '../domain/selectors';

export interface NavItemProps {
  readonly href: string;
  readonly label: string;
  readonly leading?: ComponentChildren;
  readonly truncate?: number;
  readonly count?: number;
  readonly countUnit?: string;
  readonly countTone?: 'neutral' | 'warn' | 'fail';
  readonly active?: boolean;
  readonly title?: string;
  readonly onSelect: () => void;
}

/** One place in the sidebar: a room, a direct line, the inbox or a bus view. */
export function NavItem({
  href,
  label,
  leading,
  truncate,
  count,
  countUnit = 'unread',
  countTone = 'neutral',
  active = false,
  title,
  onSelect,
}: NavItemProps) {
  const showCount = typeof count === 'number' && count > 0;
  const display = truncate && label.length > truncate ? middleTruncate(label, truncate) : label;
  const unread = showCount && countTone === 'neutral' && countUnit === 'unread';
  return (
    <li>
      <a
        className={unread ? 'ck-nav-i is-unread' : 'ck-nav-i'}
        href={href}
        aria-current={active ? 'page' : undefined}
        title={title ?? (display !== label ? label : undefined)}
        onClick={(e) => {
          if (e.metaKey || e.ctrlKey || e.shiftKey || e.button !== 0) return;
          e.preventDefault();
          onSelect();
        }}
      >
        {leading}
        <span className="ck-nav-t">{display}</span>
        {showCount ? <Count value={count!} unit={countUnit} tone={countTone} /> : null}
      </a>
    </li>
  );
}
