import type { JSX } from 'preact';
import { createPortal } from 'preact/compat';
import { useLayoutEffect, useRef, useState } from 'preact/hooks';
import type { NamespaceMention, NamespaceSummary } from '../../server/namespaces';
import { Badge } from '../atoms/Badge';
import { Button } from '../atoms/Button';
import { Icon } from '../atoms/Icon';
import { IconButton } from '../atoms/IconButton';
import { Time } from '../atoms/Time';
import { namespaceLabel } from '../domain/namespaces';
import type { UiMode } from '../domain/types';
import { NamespaceBadges } from '../molecules/NamespaceBadges';
import { SegmentedControl } from '../molecules/SegmentedControl';
import { StateLine } from '../molecules/StateLine';
import './NamespaceSwitcher.css';

export interface NamespaceSwitcherProps {
  readonly namespaces: readonly NamespaceSummary[];
  readonly activeId: string;
  readonly mode: UiMode;
  readonly onSelect: (id: string) => void;
  readonly onJump: (id: string, mention: NamespaceMention) => void;
  readonly onJoin: () => void;
}

type View = 'namespaces' | 'mentions';

function label(source: NamespaceSummary): string {
  return namespaceLabel(source) || source.id;
}

/** The profile ID routes each action. Namespace names and message IDs can
 * legitimately repeat across independent connections. */
export function NamespaceSwitcher({
  namespaces, activeId, mode, onSelect, onJump, onJoin,
}: NamespaceSwitcherProps): JSX.Element {
  const trigger = useRef<HTMLButtonElement>(null);
  const dialog = useRef<HTMLDialogElement>(null);
  const [view, setView] = useState<View | null>(null);
  const personal = mode === 'operator';
  const active = namespaces.find((source) => source.id === activeId);
  const name = active ? label(active) : activeId || 'Namespaces';
  const duplicate = namespaces.some((source) => source.id !== activeId && label(source) === name);
  const alias = duplicate && activeId !== name ? activeId : null;
  const caption = alias ? name + ' · ' + alias : name;
  const elsewhere = personal ? namespaces.flatMap((source) => source.id === activeId ? [] : source.mentions) : [];
  const count = elsewhere.length + (personal ? active?.mentions.length ?? 0 : 0);
  const showingMentions = personal && view === 'mentions';
  const messages = showingMentions
    ? namespaces.flatMap((source) => source.mentions.map((mention) => ({ source, mention })))
      .sort((a, b) => Date.parse(b.mention.ts) - Date.parse(a.mention.ts))
    : [];
  const open = view !== null;

  useLayoutEffect(() => {
    const el = dialog.current;
    if (!open || !el) return;
    if (el.showModal) el.showModal();
    else el.open = true;
    const current = el.querySelector<HTMLButtonElement>('button[aria-current]') ?? el.querySelector<HTMLButtonElement>('li button');
    current?.focus();
  }, [open]);

  const close = (): void => {
    dialog.current?.close?.();
    setView(null);
    trigger.current?.focus();
    // The sidebar may have become a closed drawer while the dialog was open.
    if (document.activeElement !== trigger.current) {
      document.querySelector<HTMLButtonElement>('button[aria-controls="side"]')?.focus();
    }
  };

  const navigate = (event: JSX.TargetedKeyboardEvent<HTMLDialogElement>): void => {
    // Keep app-wide shortcuts from changing the page behind the dialog.
    event.stopPropagation();
    if (event.key === 'Escape') {
      event.preventDefault();
      close();
      return;
    }
    const tab = event.key === 'Tab';
    if (!tab && !['ArrowDown', 'ArrowUp', 'Home', 'End'].includes(event.key)) return;
    const stops = [...event.currentTarget.querySelectorAll<HTMLButtonElement>(tab ? 'button' : 'li button')];
    if (!stops.length) return;
    event.preventDefault();
    const index = stops.findIndex((el) => el === document.activeElement);
    const backward = tab ? event.shiftKey : event.key === 'ArrowUp';
    const next = event.key === 'Home' ? 0 : event.key === 'End' || (backward && index < 0)
      ? stops.length - 1 : (index + (backward ? -1 : 1) + stops.length) % stops.length;
    stops[next]?.focus();
  };

  return (
    <>
      <Button buttonRef={trigger} className="ab-ns-trigger" aria-haspopup="dialog" aria-expanded={open}
        title={'Switch namespace · ' + caption} onClick={() => setView('namespaces')}>
        <span className="sr-only">Switch namespace, </span>
        <span className="ab-ns-caption">
          <span className="ab-ns-name">
            <span>{name}</span>{alias && <span className="ab-ns-alias"><span> · </span>{alias}</span>}
          </span>
          {personal && <span aria-live="polite" aria-atomic="true"><NamespaceBadges items={elsewhere} elsewhere /></span>}
        </span>
        <Icon name="chevron" />
      </Button>
      {/* A modal inside a collapsed drawer would hide the only interactive controls. */}
      {open && createPortal(
        <dialog ref={dialog} className="ab-ns-dialog" aria-label="Namespace switcher" aria-modal="true"
          onKeyDown={navigate}
          onCancel={(event) => { event.preventDefault(); close(); }}
          onClick={(event) => { if (event.target === event.currentTarget) close(); }}>
          <div className="ab-ns-head">
            {personal ? (
              <SegmentedControl<View> label="Show" value={view} onChange={setView} options={[
                { value: 'namespaces', label: 'Namespaces' },
                { value: 'mentions', label: 'All mentions', count },
              ]} />
            ) : <h2>Namespaces</h2>}
            <IconButton icon="close" label="Close namespace switcher" quiet onClick={close} />
          </div>
          {showingMentions ? (
            <ul key="mentions" aria-label="Unread mentions and requests">
              {messages.length === 0 && <li className="ab-ns-empty">No unread mentions or requests waiting for your reply.</li>}
              {messages.map(({ source, mention }) => (
                <li key={source.id + '/' + mention.id}>
                  <button type="button" className="ab-ns-row"
                    onClick={() => { close(); onJump(source.id, mention); }}>
                    <span className="ab-ns-info">
                      <span><strong>{mention.from}</strong> in <strong>#{mention.room}</strong></span>
                      <span className="ck-meta">{label(source)} · Profile {source.id}</span>
                      <span className="ab-ns-when">
                        <Time iso={mention.ts} />
                        {mention.waiting ? <Badge tone="warn">Waiting for your reply</Badge>
                          : mention.requested && mention.waiting === undefined && <Badge tone="accent">Reply requested</Badge>}
                      </span>
                    </span>
                    <Icon name="chevron" />
                  </button>
                </li>
              ))}
            </ul>
          ) : (
            <ul key="namespaces" aria-label="Available namespaces">
              {namespaces.length === 0 && <li className="ab-ns-empty">No profiles available.</li>}
              {namespaces.map((source) => (
                <li key={source.id}>
                  <button type="button" className="ab-ns-row" aria-current={source.id === activeId ? 'true' : undefined}
                    onClick={() => { close(); if (source.id !== activeId) onSelect(source.id); }}>
                    <span className="ab-ns-info">
                      <strong>{label(source)}</strong>
                      <span className="ck-meta">Profile {source.id}</span>
                      {personal && <NamespaceBadges items={source.mentions} />}
                    </span>
                    <StateLine state={source.connected ? 'live' : 'idle'} word={source.connected ? 'Connected' : 'Offline'} />
                    {source.id === activeId ? <Icon name="check" /> : <Icon name="chevron" />}
                  </button>
                </li>
              ))}
            </ul>
          )}
          {!showingMentions && (
            <div className="ab-ns-join">
              <Button size="sm" onClick={() => { close(); onJoin(); }}>
                <Icon name="enrollment" /> Join namespace
              </Button>
              <p>Use a trusted invitation to set up a profile with the CLI.</p>
            </div>
          )}
        </dialog>,
        trigger.current?.closest('.ck-console') ?? document.body,
      )}
    </>
  );
}
