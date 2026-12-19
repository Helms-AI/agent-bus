import { useLayoutEffect, useState, type ReactElement, type ReactNode } from 'react';
import { createPortal } from 'react-dom';
import { Button, QuotedRequests } from '@helms-ai/ui';

interface ExampleDisplayProps {
  readonly children: ReactNode;
}

/** Keep quoted requests as the reading view. Offer syntax where examples appear. */
export function ExampleDisplay({ children }: ExampleDisplayProps): ReactElement {
  const [quoted, setQuoted] = useState(true);
  const [host, setHost] = useState<HTMLElement | null>(null);

  useLayoutEffect(() => {
    const root = document.getElementById('root');
    if (!root) return;
    // Both the shared article view and the installer mount after navigation.
    const locate = (): void => {
      const target = root.querySelector<HTMLElement>('.bus-setup, .hd-article-header');
      setHost(target);
    };
    const observer = new MutationObserver((updates) => {
      if (updates.some(({ type }) => type === 'childList')) locate();
      // CopyButton changes its visible label for the confirmation interval.
      // Keep its specific accessible name in sync until the original label returns.
      for (const { type, target } of updates) {
        if (type !== 'attributes' || !(target instanceof HTMLButtonElement)) continue;
        const label = target.getAttribute('aria-label');
        if (!label || !target.closest('[data-command-example]')) continue;
        const verb = target.dataset.state === 'copied' ? 'Copied' : 'Copy';
        target.setAttribute('aria-label', label.replace(/^(?:Copy|Copied)\b/, verb));
      }
    });
    observer.observe(root, { childList: true, subtree: true, attributeFilter: ['data-state'] });
    locate();
    return () => observer.disconnect();
  }, []);

  return (
    <QuotedRequests.Provider value={quoted}>
      {children}
      {host && createPortal(
        <div className="example-mode">
          <Button size="sm" onClick={() => setQuoted((current) => !current)}>
            {quoted ? 'Show CLI and MCP tabs' : 'Show requests only'}
          </Button>
        </div>,
        host,
      )}
    </QuotedRequests.Provider>
  );
}
