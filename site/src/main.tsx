import '@helms-ai/ui/css/fonts.css';
import '@helms-ai/tokens/index.css';
import '@helms-ai/ui/css/index.css';
import '@helms-ai/docs/styles.css';
import './styles/site.css';

import geist from '@helms-ai/ui/css/fonts/OFL-geist.txt?url&no-inline';
import geistMono from '@helms-ai/ui/css/fonts/OFL-geist-mono.txt?url&no-inline';
import spaceGrotesk from '@helms-ai/ui/css/fonts/OFL-space-grotesk.txt?url&no-inline';
import { StrictMode, useLayoutEffect, type ReactElement } from 'react';
import { createRoot } from 'react-dom/client';
import { App } from './App';
import { ProductIdentity } from './organisms/ProductIdentity';
import { CommandGuide } from '@helms-ai/ui';
import { lookupExample, siteWithExamples } from './commandExamples';

function Site(): ReactElement {
  useLayoutEffect(() => {
    // Navigation may wrap at any width. Leave room for it above anchored
    // headings, focused controls and pinned documentation rails.
    const header = document.querySelector('nav[aria-label="Primary"]')?.closest('header');
    if (!header) return;
    const measure = (): void => {
      document.documentElement.style.setProperty('--site-header-height', `${header.offsetHeight}px`);
    };
    measure();
    if (typeof ResizeObserver === 'undefined') return;
    const observer = new ResizeObserver(measure);
    observer.observe(header);
    return () => observer.disconnect();
  }, []);

  return (
    <>
      <ProductIdentity slug="agent-bus" description="The five homepage characters ride together. Choose a passenger to answer Pi’s message as the bus travels." />
      <link rel="license" href={geist} title="Geist" />
      <link rel="license" href={geistMono} title="Geist Mono" />
      <link rel="license" href={spaceGrotesk} title="Space Grotesk" />
      <App config={siteWithExamples} />
      <CommandGuide lookup={lookupExample} />
    </>
  );
}

createRoot(document.getElementById('root')!).render(
  <StrictMode>
    <Site />
  </StrictMode>,
);
