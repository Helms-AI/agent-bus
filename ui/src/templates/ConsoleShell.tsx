import type { ComponentChildren } from 'preact';
import { useEffect, useState } from 'preact/hooks';
import { SkipLink } from '../atoms/Primitives';

export interface ConsoleShellProps {
  readonly topBar: ComponentChildren;
  readonly sidebar: ComponentChildren;
  readonly banner?: ComponentChildren;
  readonly main: ComponentChildren;
  readonly details: ComponentChildren;
  readonly dock?: ComponentChildren;
  readonly palette?: ComponentChildren;
  readonly sideOpen: boolean;
  readonly detailsOpen: boolean;
  /** Shows the scrim behind a drawer (narrow screens only; CSS decides when it is visible). */
  readonly onScrim: () => void;
}

function useMedia(query: string): boolean {
  const get = (): boolean =>
    typeof window !== 'undefined' && typeof window.matchMedia === 'function' ? window.matchMedia(query).matches : false;
  const [matches, setMatches] = useState(get);
  useEffect(() => {
    if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return undefined;
    const mq = window.matchMedia(query);
    const on = (): void => setMatches(mq.matches);
    on();
    mq.addEventListener('change', on);
    return () => mq.removeEventListener('change', on);
  }, [query]);
  return matches;
}

/**
 * The console frame: top bar, sidebar, the main pane, the details panel. On narrow screens the sidebar and the details become drawers.
 */
export function ConsoleShell({
  topBar,
  sidebar,
  banner,
  main,
  details,
  dock,
  palette,
  sideOpen,
  detailsOpen,
  onScrim,
}: ConsoleShellProps) {
  // The sidebar is a drawer below 900px and the details panel below 1180px; the scrim sits behind an open drawer.
  const sideIsDrawer = useMedia('(max-width: 899px)');
  const detailsIsDrawer = useMedia('(max-width: 1179px)');
  const scrim = (sideIsDrawer && sideOpen) || (detailsIsDrawer && detailsOpen);
  return (
    <>
      <SkipLink href="#main" />
      <div className="ck-app" data-details={detailsOpen ? 'open' : 'closed'} data-side={sideOpen ? 'open' : 'closed'}>
        {topBar}
        <nav className="ck-side" id="side" aria-label="Rooms and bus views">
          {sidebar}
        </nav>
        <main className="ck-main" id="main" tabIndex={-1}>
          {banner}
          {main}
        </main>
        <aside className="ck-aside" id="details" aria-label="Details" hidden={!detailsOpen}>
          {details}
        </aside>
      </div>
      <div className="ck-scrim" aria-hidden="true" hidden={!scrim} onClick={onScrim} />
      {dock}
      {palette}
    </>
  );
}
