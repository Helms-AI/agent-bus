import type { JSX, RefObject } from 'preact';
import { useLayoutEffect, useRef, useState } from 'preact/hooks';
import { insertionName, mentionTokens, type MentionMember, type MentionToken } from '../domain/mentions';

export interface MentionBodyProps {
  readonly input: RefObject<HTMLTextAreaElement>;
  readonly value: string;
  readonly placeholder: string;
  readonly invalid: boolean;
  readonly members: readonly MentionMember[];
  readonly onChange: (body: string) => void;
  readonly onSend: () => void;
}

function fitBody(el: HTMLTextAreaElement): void {
  el.style.height = 'auto';
  el.style.height = `${el.scrollHeight}px`;
}

/** Keep editing focus on the multiline textbox. The list uses a virtual
 * selection so arrow keys, pointer input and a screen reader reach the same item. */
export function MentionBody({ input, value, placeholder, invalid, members, onChange, onSend }: MentionBodyProps): JSX.Element {
  const restoreCaret = useRef<number | null>(null);
  const [token, setToken] = useState<MentionToken | null>(null);
  const [selected, setSelected] = useState(0);
  const query = token?.name.toLowerCase() ?? '';
  const options = token && value.slice(token.start, token.end) === '@' + token.name
    ? members.filter((m) => m.names.some((name) => name.toLowerCase().includes(query)))
    : [];
  const index = selected < options.length ? selected : 0;
  const current = options[index];

  useLayoutEffect(() => {
    const el = input.current;
    if (!el) return;
    fitBody(el);
    if (restoreCaret.current !== null) {
      el.setSelectionRange(restoreCaret.current, restoreCaret.current);
      restoreCaret.current = null;
    }
  }, [value]);

  useLayoutEffect(() => {
    const el = input.current;
    if (!el || typeof ResizeObserver === 'undefined') return;
    let width = el.clientWidth;
    const observer = new ResizeObserver(() => {
      if (width === el.clientWidth) return;
      width = el.clientWidth;
      fitBody(el);
    });
    observer.observe(el);
    return () => observer.disconnect();
  }, [input]);

  useLayoutEffect(() => {
    if (current) document.getElementById(`mention-${index}`)?.scrollIntoView?.({ block: 'nearest' });
  }, [index, current?.address]);

  const suggest = (el: HTMLTextAreaElement): void => {
    setSelected(0);
    setToken(members.length && el.selectionStart === el.selectionEnd
      ? mentionTokens(el.value).find((part) => part.end === el.selectionStart) ?? null
      : null);
  };

  const choose = (option: MentionMember): void => {
    if (!token) return;
    const rest = value.slice(token.end);
    const prefix = value.slice(0, token.start) + '@' + insertionName(option, members) + (rest ? '' : ' ');
    restoreCaret.current = prefix.length;
    onChange(prefix + rest);
    setToken(null);
    input.current?.focus();
  };

  return (
    <>
      <textarea
        ref={input}
        id="c-body"
        name="body"
        rows={1}
        aria-label="Envelope body"
        aria-describedby={current ? 'c-plain mention-help' : 'c-plain'}
        aria-invalid={invalid ? 'true' : undefined}
        aria-autocomplete={members.length ? 'list' : undefined}
        aria-controls={current ? 'mention-options' : undefined}
        aria-activedescendant={current ? `mention-${index}` : undefined}
        placeholder={placeholder}
        value={value}
        onInput={(e) => {
          onChange(e.currentTarget.value);
          suggest(e.currentTarget);
        }}
        onClick={(e) => suggest(e.currentTarget)}
        onBlur={() => setToken(null)}
        onKeyDown={(e) => {
          if (e.isComposing) return;
          if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
            e.preventDefault();
            onSend();
          } else if (current && (e.key === 'ArrowDown' || e.key === 'ArrowUp')) {
            e.preventDefault();
            setSelected((index + (e.key === 'ArrowDown' ? 1 : -1) + options.length) % options.length);
          } else if (current && (e.key === 'Enter' || (e.key === 'Tab' && !e.shiftKey))) {
            e.preventDefault();
            choose(current);
          } else if (current && e.key === 'Escape') {
            e.preventDefault();
            e.stopPropagation();
            setToken(null);
          } else if (['ArrowLeft', 'ArrowRight', 'Home', 'End'].includes(e.key)) {
            setToken(null);
          }
        }}
      />
      {current ? (
        <div className="ab-mentions">
          <p className="ck-meta" id="mention-help">Use ↑ or ↓ to choose, Enter to insert, Esc to dismiss.</p>
          <ul role="listbox" aria-label="Room members" id="mention-options">
            {options.map((option, i) => (
              <li key={option.address} role="option" id={`mention-${i}`} aria-selected={i === index}
                onMouseDown={(e) => e.preventDefault()} onClick={() => choose(option)}>
                <b>@{option.label}</b>
                <span>{option.kind}{option.active ? '' : ' · offline'}</span>
                <span className="ck-meta">{option.address}</span>
              </li>
            ))}
          </ul>
        </div>
      ) : null}
    </>
  );
}
