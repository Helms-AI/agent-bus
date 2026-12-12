import { signal } from '@preact/signals';
import type { JSX } from 'preact';
import { useEffect } from 'preact/hooks';

export interface WaitAgeProps {
  readonly since: string;
}

// Only the age labels observe this clock. Don't rerender the conversation,
// perform a transport read, or allocate a timer for every pending question.
const now = signal(Date.now());
let readers = 0;
let timer: number | undefined;
function tick(): void {
  if (!document.hidden) now.value = Date.now();
}

function subscribe(): () => void {
  if (++readers === 1) {
    tick();
    timer = window.setInterval(tick, 15_000);
    document.addEventListener('visibilitychange', tick);
  }
  return () => {
    if (--readers === 0) {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', tick);
    }
  };
}

export function WaitAge({ since }: WaitAgeProps): JSX.Element | null {
  useEffect(subscribe, []);
  const minutes = Math.floor((now.value - Date.parse(since)) / 60_000);
  if (!Number.isFinite(minutes) || minutes < 0) return null;
  const age = minutes < 1 ? 'just now' : minutes < 60 ? minutes + 'm'
    : minutes < 1440 ? Math.floor(minutes / 60) + 'h ' + (minutes % 60) + 'm'
    : Math.floor(minutes / 1440) + 'd ' + Math.floor(minutes % 1440 / 60) + 'h';
  return <time className="ck-time" dateTime={since} title={'Asked ' + since} aria-live="off">{age}</time>;
}
