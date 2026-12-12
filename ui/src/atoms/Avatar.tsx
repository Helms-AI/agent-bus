import type { AvatarHost } from '../domain/types';
import { StatusLight } from './StatusLight';

export interface AvatarProps {
  readonly host: AvatarHost;
  readonly letters: string;
  readonly small?: boolean;
  /** Shows the green lease light. Only pass true when the roster names this exact identity with an active lease. */
  readonly leaseActive?: boolean;
}

/**
 * The square tile for one agent, tool or operator. It is decoration: the name
 * beside it is the real text, so the tile is hidden from screen readers.
 */
export function Avatar({ host, letters, small = false, leaseActive = false }: AvatarProps) {
  return (
    <span className={small ? 'ck-avatar sm' : 'ck-avatar'} data-host={host} data-tone={host === 'tool' ? (2 * letters.charCodeAt(0) + (letters.charCodeAt(1) || 0)) % 5 : undefined} aria-hidden="true">
      {letters}
      {leaseActive ? <StatusLight state="ok" /> : null}
    </span>
  );
}
