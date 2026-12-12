import type { JSX } from 'preact';
import { Icon } from '../atoms/Icon';
import { StatusLight } from '../atoms/StatusLight';
import type { ConnectionState, LightState, OperatorAttribution, ThemePreference, UiMode } from '../domain/types';

export interface TopBarProps {
  readonly hasNamespaceActivity: boolean;
  readonly connection: ConnectionState;
  readonly mode: UiMode;
  readonly actingOperator: OperatorAttribution | null;
  readonly theme: ThemePreference;
  readonly resolvedTheme: 'dark' | 'light';
  readonly sideOpen: boolean;
  readonly detailsOpen: boolean;
  readonly isMac: boolean;
  readonly homeHref: string;
  readonly onHome: () => void;
  readonly onToggleSide: () => void;
  readonly onToggleDetails: () => void;
  readonly onOpenPalette: () => void;
  readonly onToggleTheme: () => void;
}

export function connectionWords(connection: ConnectionState): { readonly light: LightState; readonly text: string } {
  switch (connection.status) {
    case 'connecting':
      return { light: 'busy', text: 'Connecting' };
    case 'reconnecting':
      return { light: 'warn', text: `Reconnecting, attempt ${connection.attempt}` };
    case 'disconnected':
      return { light: 'fail', text: connection.reason ? `Disconnected: ${connection.reason}` : 'Disconnected' };
    case 'connected':
    default:
      return { light: 'live', text: 'Live' };
  }
}

/** The bar across the top: the way home, search, the bus connection, and the switches for this page. */
export function TopBar({
  hasNamespaceActivity,
  connection,
  mode,
  actingOperator,
  theme,
  resolvedTheme,
  sideOpen,
  detailsOpen,
  isMac,
  homeHref,
  onHome,
  onToggleSide,
  onToggleDetails,
  onOpenPalette,
  onToggleTheme,
}: TopBarProps): JSX.Element {
  const conn = connectionWords(connection);
  const handle = mode === 'operator' && actingOperator ? `@${actingOperator.handle}` : null;
  const nextTheme = resolvedTheme === 'dark' ? 'light' : 'dark';
  const themeWord = theme === 'system' ? `System (${resolvedTheme})` : resolvedTheme === 'dark' ? 'Dark' : 'Light';

  return (
    <header className="ck-top">
      <button
        className="ck-icon-btn ck-burger"
        type="button"
        aria-controls="side"
        aria-expanded={sideOpen ? 'true' : 'false'}
        aria-label={hasNamespaceActivity ? 'Rooms and bus views, activity in other namespaces' : 'Rooms and bus views'}
        onClick={onToggleSide}
      >
        <svg viewBox="0 0 16 16" aria-hidden="true">
          <path d="M2 4h12M2 8h12M2 12h12" />
        </svg>
        {hasNamespaceActivity && <span className="ab-ns-dot" aria-hidden="true" />}
      </button>
      <a
        className="mark ck-brandmark"
        href={homeHref}
        aria-label="Agent Bus, home"
        onClick={(e) => {
          e.preventDefault();
          onHome();
        }}
      >
        <span className="product-mark" aria-hidden="true">
          <svg viewBox="0 0 72 72" focusable="false">
            <path
              className="pm-rail"
              style={{ '--i': '0' }}
              d="M8 4H16V18H23C24.1 18 24.6 17.8 25.2 17.2L35.2 7.2C37.3 5.1 39.8 4 43 4H67V12H43C41.9 12 41.4 12.2 40.8 12.8L30.8 22.8C28.7 24.9 26.2 26 23 26H16Q12 24.45 8 26Z"
            />
            <path className="pm-rail" style={{ '--i': '1' }} d="M21.7 32H57V40H21.7Q23.3 36 21.7 32Z" />
            <path
              className="pm-rail"
              style={{ '--i': '2' }}
              transform="translate(0 72) scale(1 -1)"
              d="M8 4H16V18H23C24.1 18 24.6 17.8 25.2 17.2L35.2 7.2C37.3 5.1 39.8 4 43 4H67V12H43C41.9 12 41.4 12.2 40.8 12.8L30.8 22.8C28.7 24.9 26.2 26 23 26H16Q12 24.45 8 26Z"
            />
            <circle className="pm-node" cx="12" cy="36" r="6.1" />
          </svg>
        </span>
        <span>Agent Bus</span>
      </a>
      <button className="ck-search" aria-label="Search messages, rooms, agents and commands" type="button" aria-haspopup="dialog" onClick={onOpenPalette}>
        <svg viewBox="0 0 16 16" aria-hidden="true">
          <circle cx="7" cy="7" r="4.5" />
          <path d="M10.5 10.5 14 14" />
        </svg>
        <span className="ck-search-t">Search messages, rooms, agents and commands</span>
        <span className="kw" aria-hidden="true">
          {isMac ? '⌘ K' : 'Ctrl K'}
        </span>
      </button>
      <div className="ck-top-end">
        <p className="ck-conn" role="status" data-state={connection.status === 'connected' ? 'live' : connection.status}>
          <StatusLight state={conn.light} />
          <span>
            <b>{conn.text}</b>
          </span>
        </p>
        <p className="ck-mode">
          <span className={mode === 'operator' ? 'tag accent' : 'tag'} title={handle ?? undefined}>
            {mode === 'operator' ? 'Operator' : 'Read only'}
            {handle && <span className="ab-mode-handle">{handle}</span>}
          </span>
        </p>
        <div className="tools">
          <button
            type="button"
            aria-label={`Theme: ${themeWord}. Switch to ${nextTheme}.`}
            title={`Switch to ${nextTheme}`}
            onClick={onToggleTheme}
          >
            <Icon name="theme" />
          </button>
          <button type="button" aria-label="Details" title="Toggle details" aria-controls="details" aria-pressed={detailsOpen ? 'true' : 'false'} onClick={onToggleDetails}>
            <Icon name="details" />
          </button>
        </div>
      </div>
    </header>
  );
}
