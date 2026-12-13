import { useEffect, useState } from 'preact/hooks';
import type { JSX } from 'preact';
import type { WakeView, WakeMode } from '../../server/wake';

import { SegmentedControl } from '../molecules/SegmentedControl';
import { Button } from '../atoms/Button';

interface WakePort {
  wake(update?: WakeView, namespace?: string): Promise<WakeView | null>;
}
interface WakeProps {
  readonly api: WakePort;
  readonly profile: string;
  readonly namespace: string;
}
export function WakePreferences({ api, profile, namespace }: WakeProps): JSX.Element {
  const [view, setView] = useState<WakeView | null>(null);
  const [draft, setDraft] = useState<WakeView | null>(null);
  const [status, setStatus] = useState('');
  useEffect(() => {
    let active = true;

    const refresh = async (): Promise<void> => {
      try {
        const value = await api.wake();
        if (active) setView(value);
      } catch {
        if (active) setView(null);
      }
    };
    void refresh();
    const timer = setInterval(() => void refresh(), 10000);
    return () => {
      active = false;
      clearInterval(timer);
    };
  }, [profile, namespace]);
  if (!view) return <p className="ck-meta">No local wake listener linked to this namespace.</p>;
  const selected = draft ?? view;
  const save = async (): Promise<void> => {
    setStatus('Saving…');
    try {
      const saved = await api.wake(selected, namespace);
      if (!saved) throw Error();
      setView(saved);
      setDraft(null);
      setStatus('Saved');
    } catch {
      setStatus('Could not save. Check the local connection.');
    }
  };
  return (
    <div className="ab-stack-v">
      <p className="ck-text">
        {view.target} · {view.online ? 'Listening' : 'Offline or retrying'}
      </p>
      <p className="ck-meta">Last wake request · {view.state}</p>
      {(['mentions', 'requests'] as const).map((key) => {
        const label = key === 'mentions' ? 'Mentions' : 'Reply requests';
        return (
          <div key={key}>
            <p className="ck-meta">{label}</p>
            <SegmentedControl<WakeMode>
              label={label}
              value={selected[key]}
              options={view.modes
                .filter((mode) => key === 'requests' || mode !== 'launch')
                .map((value) => ({ value, label: value.charAt(0).toUpperCase() + value.slice(1) }))}
              onChange={(value) => {
                setDraft({ ...selected, [key]: value });
                setStatus('');
              }}
            />
          </div>
        );
      })}
      {selected.requests === 'launch' ? (
        <p className="ck-meta">A request may start the locally approved session.</p>
      ) : null}
      <div>
        <Button disabled={!draft || status === 'Saving…'} onClick={() => void save()}>
          Save preferences
        </Button>
      </div>
      <span role="status" className="ck-meta">
        {status}
      </span>
    </div>
  );
}
