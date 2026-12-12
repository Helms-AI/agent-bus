import { useEffect, useMemo, useRef, useState, type ReactElement } from 'react';
import {
  BrowserSearchEngine,
  docsHref,
  type DocsSearchIndexData,
  type DocsVirtualModule,
} from '@helms-ai/docs';
import { Dialog, TextField } from '@helms-ai/ui';

export interface SearchEntry {
  readonly title: string;
  readonly detail: string;
  readonly href: string;
}

export interface GuideSearchProps {
  docs: DocsVirtualModule;
  entries: readonly SearchEntry[];
  onClose: () => void;
  navigate: (href: string) => void;
}

function isSearchIndex(value: unknown): value is DocsSearchIndexData {
  return (
    typeof value === 'object' && value !== null &&
    'format' in value && typeof value.format === 'string' &&
    'digest' in value && typeof value.digest === 'string' &&
    'docs' in value && Array.isArray(value.docs) &&
    value.docs.every((row: unknown) =>
      Array.isArray(row) && row.length === 2 && typeof row[0] === 'string' && Number.isFinite(row[1]),
    ) &&
    'terms' in value && typeof value.terms === 'object' && value.terms !== null &&
    !Array.isArray(value.terms) &&
    Object.values(value.terms).every((list: unknown) =>
      Array.isArray(list) && list.length % 2 === 0 && list.every(Number.isFinite),
    )
  );
}

// Larger bundles ship the index separately. Metadata remains searchable offline.
function useSearchEngine({ searchIndex, manifest }: DocsVirtualModule): BrowserSearchEngine | null {
  const [loaded, setLoaded] = useState<DocsSearchIndexData | null>(null);
  const index = searchIndex ?? (loaded?.digest === manifest.digest ? loaded : null);
  useEffect(() => {
    if (index || !manifest.conceptCount) return;
    const controller = new AbortController();
    const load = async (): Promise<void> => {
      const response = await fetch('/docs-index.json', { signal: controller.signal });
      if (!response.ok) return;
      const data: unknown = await response.json();
      if (isSearchIndex(data) && data.digest === manifest.digest) setLoaded(data);
    };
    void load().catch(() => {
      // A failed or cancelled fetch leaves the local results intact.
    });
    return () => controller.abort();
  }, [index, manifest.conceptCount, manifest.digest]);
  return useMemo(() => (index ? new BrowserSearchEngine(index) : null), [index]);
}

function rank(item: SearchEntry, term: string): number {
  if (!term) return 1;
  const title = item.title.toLowerCase();
  if (title === term) return 100;
  if (title.includes(term)) return 48;
  if (item.href.toLowerCase().includes(term)) return 25;
  if (item.detail.toLowerCase().includes(term)) return 15;
  return 0;
}

export function GuideSearch({ docs, entries, onClose, navigate }: GuideSearchProps): ReactElement {
  const [query, setQuery] = useState('');
  const [active, setActive] = useState(0);
  const input = useRef<HTMLInputElement>(null);
  const selected = useRef<HTMLAnchorElement>(null);
  const engine = useSearchEngine(docs);
  const results = useMemo(() => {
    const term = query.trim().toLowerCase();
    const scores = engine?.score(term);
    const concepts = docs.manifest.concepts.map((concept) => {
      const item: SearchEntry = {
        title: concept.title,
        detail: concept.description,
        href: docsHref(concept.key),
      };
      return { item, score: rank(item, term) + (scores?.get(concept.key) ?? 0) };
    });
    const extra = entries.map((item) => ({ item, score: rank(item, term) }));
    return [...concepts, ...extra]
      .filter((hit) => hit.score > 0)
      .sort((a, b) => b.score - a.score)
      .map((hit) => hit.item);
  }, [query, engine, entries, docs.manifest.concepts]);

  useEffect(() => {
    input.current?.focus();
  }, []);
  useEffect(() => {
    selected.current?.scrollIntoView?.({ block: 'nearest' });
  }, [active, results]);

  const open = (item: SearchEntry): void => {
    onClose();
    navigate(item.href);
  };

  return (
    <Dialog
      open
      onClose={onClose}
      title={'Search ' + docs.manifest.displayName}
      closeIcon="✕"
      size="wide"
      footer={<span className="hd-search-footer">↑ ↓ Select · Enter Open · Esc Close</span>}
    >
      <div className="guide-search hd-search-body">
        <TextField
          ref={input}
          label="Search documentation"
          hideLabel
          value={query}
          placeholder="Search pages and documentation"
          onChange={(value) => {
            setQuery(value);
            setActive(0);
          }}
          onCancel={onClose}
          onSubmit={() => {
            const item = results[active];
            if (item) open(item);
          }}
          onKeyDown={(event) => {
            if (event.key === 'ArrowDown' || event.key === 'ArrowUp') {
              event.preventDefault();
              const delta = event.key === 'ArrowDown' ? 1 : -1;
              setActive((i) => Math.max(0, Math.min(results.length - 1, i + delta)));
            }
          }}
        />
        <div role="status">
          {results.length === 0
            ? 'No results. Try another term.'
            : `${results.length} result${results.length === 1 ? '' : 's'}`}
          {results[active] && <span className="guide-selection">Selected {results[active].title}</span>}
        </div>
        <div className="hd-search-results">
          {results.map((item, i) => (
            <a
              className={'hd-search-item' + (i === active ? ' hd-search-item--active' : '')}
              key={item.href}
              href={item.href}
              ref={i === active ? selected : undefined}
              aria-current={i === active ? 'true' : undefined}
              onClick={(event) => {
                if (!event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey) {
                  event.preventDefault();
                  open(item);
                }
              }}
            >
              <span className="hd-search-item-title">{item.title}</span>
              <small className="hd-search-item-key">{item.href}</small>
              <span className="hd-search-item-desc">{item.detail}</span>
            </a>
          ))}
        </div>
      </div>
    </Dialog>
  );
}
