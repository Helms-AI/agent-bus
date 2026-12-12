import type { ComponentChildren, JSX } from 'preact';
import { useLayoutEffect, useRef, useState } from 'preact/hooks';
import { Button } from '../atoms/Button';
import type { AsyncStatus } from '../domain/types';
import { AsyncRegion } from '../molecules/AsyncRegion';
import type { EmptyStateProps } from '../molecules/EmptyState';

export interface FeedProps<TItem, TChild = TItem> {
  readonly items: readonly TItem[];
  readonly getKey: (item: TItem) => string;
  /** Renders the root as an `<li>`; `index` drives the entry stagger. */
  readonly renderRow: (item: TItem, index: number) => ComponentChildren;
  readonly getChildren?: (item: TItem) => readonly TChild[];
  readonly getChildKey?: (child: TChild) => string;
  /** Renders a reply as an `<li>` that follows its root in the same list. */
  readonly renderChild?: (child: TChild, parent: TItem, index: number) => ComponentChildren;
  readonly label: string;
  readonly collapseThreshold?: number;
  readonly scopeKey?: string;
  readonly jumpTargetKey?: string | null;
  readonly jumpNonce?: number;
  readonly onHighlightKey?: (key: string | null) => void;
  readonly status: AsyncStatus;
  readonly error: string | null;
  readonly empty: EmptyStateProps;
  readonly onRetry?: () => void;
}

interface TimelineEntryMeta {
  readonly key: string;
  readonly rootKey: string;
  readonly rootIndex: number;
  readonly isRoot: boolean;
}

interface Arrival {
  readonly key: string;
  readonly earlier: boolean;
}

interface ReadingPosition {
  readonly row: Element;
  readonly offset: number;
}

function atBottom(el: HTMLElement): boolean {
  // scrollTop is fractional, scrollHeight and clientHeight are rounded.
  // A small manual scroll up must stop following even on a high-density screen.
  return el.scrollHeight - el.scrollTop - el.clientHeight <= 1;
}

/** Reuse the visible row for small scrolls. For jumps, search the ordered
 * list's live children without selecting every message on every scroll. */
function readingPosition(
  el: HTMLElement,
  list: HTMLOListElement | null,
  previous: ReadingPosition | null,
): ReadingPosition | null {
  if (!list) return null;
  const top = el.getBoundingClientRect().top;
  if (previous?.row.parentElement === list) {
    const rect = previous.row.getBoundingClientRect();
    if (rect.top <= top && rect.bottom > top) return { row: previous.row, offset: rect.top - top };
  }
  const rows = list.children;
  let first = 0;
  let end = rows.length;
  let position: ReadingPosition | null = null;
  while (first < end) {
    const middle = Math.floor((first + end) / 2);
    const row = rows.item(middle);
    if (!row) break;
    const rect = row.getBoundingClientRect();
    if (rect.bottom <= top) {
      first = middle + 1;
    } else {
      position = { row, offset: rect.top - top };
      end = middle;
    }
  }
  return position;
}

function escapeAttrValue(value: string): string {
  if (typeof CSS !== 'undefined' && typeof CSS.escape === 'function') {
    return CSS.escape(value);
  }
  return value.replace(/["\\]/g, '\\$&');
}

/**
 * The bus rail: envelopes in time order, each reply under its root. Holds the
 * reader's place: new envelopes that arrive while the reader is scrolled up
 * raise a Latest pill instead of moving the page.
 */
export function Feed<TItem, TChild = TItem>({
  items,
  getKey,
  renderRow,
  getChildren,
  getChildKey,
  renderChild,
  label,
  collapseThreshold = 3,
  scopeKey = '',
  jumpTargetKey = null,
  jumpNonce = 0,
  onHighlightKey,
  status,
  error,
  empty,
  onRetry,
}: FeedProps<TItem, TChild>): JSX.Element {
  const scrollRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const listRef = useRef<HTMLOListElement>(null);
  const pinnedRef = useRef(true);
  const prevScopeRef = useRef(scopeKey);
  const seenKeysRef = useRef<Set<string> | null>(null);
  const positionRef = useRef<ReadingPosition | null>(null);
  const lastJumpNonceRef = useRef(jumpNonce);
  const [following, setFollowing] = useState(true);
  const [unseen, setUnseen] = useState<readonly Arrival[]>([]);
  const [expandedThreads, setExpandedThreads] = useState<ReadonlySet<string>>(() => new Set());
  const [pendingReveal, setPendingReveal] = useState<string | null>(null);

  const entries: TimelineEntryMeta[] = [];
  const entryByKey = new Map<string, TimelineEntryMeta>();
  for (const [idx, item] of items.entries()) {
    const rootKey = getKey(item);
    const rootMeta: TimelineEntryMeta = {
      key: rootKey,
      rootKey,
      rootIndex: idx,
      isRoot: true,
    };
    entries.push(rootMeta);
    entryByKey.set(rootKey, rootMeta);

    const children = getChildren ? getChildren(item) : [];
    for (const child of children) {
      const cKey = getChildKey ? getChildKey(child) : getKey(child as unknown as TItem);
      const childMeta: TimelineEntryMeta = {
        key: cKey,
        rootKey,
        rootIndex: idx,
        isRoot: false,
      };
      entries.push(childMeta);
      entryByKey.set(cKey, childMeta);
    }
  }
  const entriesSignature = entries.map((e) => `${e.rootIndex}:${e.isRoot ? 'r' : 'c'}:${e.key}`).join('|');

  const expandThread = (rootKey: string): void => {
    setExpandedThreads((prev) => {
      if (prev.has(rootKey)) return prev;
      const next = new Set(prev);
      next.add(rootKey);
      return next;
    });
  };

  const handleScroll = (): void => {
    const el = scrollRef.current;
    if (!el) return;
    const pinned = atBottom(el);
    positionRef.current = pinned ? null : readingPosition(el, listRef.current, positionRef.current);
    if (pinned === pinnedRef.current) return;
    pinnedRef.current = pinned;
    setFollowing(pinned);
    if (pinned) setUnseen((prev) => prev.filter((arrival) => arrival.earlier));
  };

  const reconcilePosition = (): void => {
    const el = scrollRef.current;
    if (!el) return;
    if (pinnedRef.current) {
      el.scrollTop = el.scrollHeight;
      return;
    }
    const anchor = positionRef.current;
    const list = listRef.current;
    if (anchor && list && anchor.row.parentElement === list) {
      const nextOffset = anchor.row.getBoundingClientRect().top - el.getBoundingClientRect().top;
      const shift = nextOffset - anchor.offset;
      if (shift) el.scrollTop += shift;
    } else if (anchor && list) {
      // A capped snapshot can evict the row being read. Keep the oldest
      // available message in view instead of skipping another page of history.
      const key = anchor.row.getAttribute('data-timeline-key');
      if (key && !seenKeysRef.current?.has(key)) {
        el.scrollTop += list.getBoundingClientRect().top - el.getBoundingClientRect().top;
      }
      positionRef.current = readingPosition(el, list, null);
    }
    if (atBottom(el)) handleScroll();
  };

  // Text can wrap, a body can grow in place and the composer can resize
  // without any change in message IDs. Observe both sides of the viewport.
  useLayoutEffect(() => {
    const scroll = scrollRef.current;
    const content = contentRef.current;
    if (!scroll || !content || typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(reconcilePosition);
    observer.observe(scroll);
    observer.observe(content);
    return () => observer.disconnect();
  }, []);

  const scrollToKey = (key: string): boolean => {
    const container = scrollRef.current;
    if (!container) return false;
    const selector = `[data-timeline-key="${escapeAttrValue(key)}"]`;
    const targetEl = container.querySelector<HTMLElement>(selector);
    if (!targetEl) return false;
    // Keep the sender and opening lines visible even when the actions are
    // several screens below them. Focus can change the row layout on mobile.
    const tall = targetEl.getBoundingClientRect().height > container.clientHeight;
    const focusTarget = tall ? targetEl : targetEl.querySelector<HTMLElement>('.ck-row-tools button:last-child');
    (focusTarget ?? container).focus({ preventScroll: true });
    targetEl.scrollIntoView?.({ block: tall ? 'start' : 'center', behavior: 'auto' });
    handleScroll();
    onHighlightKey?.(key);
    return true;
  };

  const revealKey = (key: string): void => {
    const meta = entryByKey.get(key);
    if (!meta) return;
    if (scrollToKey(key)) return;
    if (!meta.isRoot && !expandedThreads.has(meta.rootKey)) {
      expandThread(meta.rootKey);
      setPendingReveal(key);
    }
  };

  // Reconcile before paint. The scroll event from an earlier DOM update may
  // already be queued when two or more envelopes arrive in the same frame.
  useLayoutEffect(() => {
    const el = scrollRef.current;
    if (!el) return;
    if (prevScopeRef.current !== scopeKey) {
      prevScopeRef.current = scopeKey;
      seenKeysRef.current = null;
      positionRef.current = null;
      pinnedRef.current = true;
      setFollowing(true);
      setUnseen([]);
      setExpandedThreads(new Set());
      setPendingReveal(null);
    }
    if (status !== 'ready') return;
    const previous = seenKeysRef.current;
    const current = new Set(entryByKey.keys());
    seenKeysRef.current = current;
    if (!previous?.size) {
      if (pinnedRef.current) el.scrollTop = el.scrollHeight;
      return;
    }

    // Every row after the last retained entry belongs to the live end,
    // including multiple newly appended roots. Earlier replies need a link
    // even when a batch also appends visible messages at the bottom.
    const boundary = entries.findLastIndex((entry) => previous.has(entry.key));
    const arrivals: Arrival[] = [];
    entries.forEach(({ key }, index) => {
      if (previous.has(key)) return;
      const earlier = index < boundary;
      if (earlier || !pinnedRef.current) arrivals.push({ key, earlier });
    });
    setUnseen((prev) => {
      if (!arrivals.length && !prev.length) return prev;
      return [...prev.filter(({ key }) => current.has(key)), ...arrivals];
    });
    reconcilePosition();
  }, [entriesSignature, scopeKey, status]);

  // Inserting the earlier-reply button can shrink the viewport before the
  // previous scroll event fires. Realign before that event can unpin it.
  const showLatest = unseen.length > 0 || !following;
  useLayoutEffect(() => {
    if (pinnedRef.current) reconcilePosition();
  }, [showLatest]);

  useLayoutEffect(() => {
    if (jumpNonce === lastJumpNonceRef.current) return;
    lastJumpNonceRef.current = jumpNonce;
    if (jumpTargetKey) revealKey(jumpTargetKey);
  }, [jumpNonce, jumpTargetKey]);

  useLayoutEffect(() => {
    if (!pendingReveal) return;
    if (!entryByKey.has(pendingReveal) || scrollToKey(pendingReveal)) {
      setPendingReveal(null);
    }
  }, [pendingReveal, expandedThreads, entriesSignature]);

  // One click always reaches the live end when there are new messages
  // there. Keep links to unread replies higher in the list after that jump.
  const earlierReply = unseen.some((arrival) => !arrival.earlier) ? undefined : unseen.at(-1);
  const jumpToLatest = (): void => {
    if (earlierReply) {
      setUnseen((prev) => prev.filter((item) => item.key !== earlierReply.key));
      revealKey(earlierReply.key);
      return;
    }
    const el = scrollRef.current;
    if (!el) return;
    setPendingReveal(null);
    setUnseen((prev) => prev.filter((arrival) => arrival.earlier));
    positionRef.current = null;
    pinnedRef.current = true;
    setFollowing(true);
    el.scrollTop = el.scrollHeight;
    el.focus({ preventScroll: true });
  };

  let rowIndex = 0;
  return (
    <div className="ab-feed-wrap">
      <div className="ck-feed" ref={scrollRef} onScroll={handleScroll} role="log" aria-label={label} tabIndex={0}>
        <div className="ck-feed-in" ref={contentRef}>
          <AsyncRegion
            status={status}
            data={items}
            isEmpty={(list) => list.length === 0}
            empty={empty}
            error={error}
            {...(onRetry ? { onRetry } : {})}
          >
            {(list) => (
              <ol className="ck-list" ref={listRef}>
                {list.flatMap((item) => {
                  const rootKey = getKey(item);
                  const children = getChildren ? getChildren(item) : [];
                  const hasBranch = children.length > 0 && Boolean(renderChild);
                  const isExpanded = expandedThreads.has(rootKey);
                  const hiddenCount =
                    hasBranch && !isExpanded && children.length > collapseThreshold
                      ? children.length - collapseThreshold
                      : 0;
                  const visibleChildren = hiddenCount > 0 ? children.slice(-collapseThreshold) : children;
                  const out: ComponentChildren[] = [renderRow(item, rowIndex++)];
                  if (hiddenCount > 0) {
                    out.push(
                      <li key={`${rootKey}:more`} className="ck-row ck-more" style={{ '--i': String(Math.min(rowIndex++, 12)) }}>
                        <button
                          type="button"
                          className="ck-more-b"
                          aria-expanded="false"
                          onClick={() => expandThread(rootKey)}
                        >
                          Show {hiddenCount} earlier {hiddenCount === 1 ? 'reply' : 'replies'}
                        </button>
                      </li>,
                    );
                  }
                  if (hasBranch && renderChild) {
                    for (const child of visibleChildren) {
                      out.push(renderChild(child, item, rowIndex++));
                    }
                  }
                  return out;
                })}
              </ol>
            )}
          </AsyncRegion>
        </div>
      </div>

      {showLatest ? (
        <div className="ab-latest" aria-live="polite" aria-atomic="true">
          <Button
            variant="primary"
            size="sm"
            title={earlierReply ? 'Jump to a new reply in an earlier thread' : 'Follow live messages'}
            onClick={jumpToLatest}
          >
            {unseen.length > 0 ? `Latest (${unseen.length} new)` : 'Back to live'}
          </Button>
        </div>
      ) : null}
    </div>
  );
}
