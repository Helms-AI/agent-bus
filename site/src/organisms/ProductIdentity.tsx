import { createElement, useLayoutEffect, useState, type ReactElement } from 'react';
import { createPortal } from 'react-dom';
import '../styles/product-identity.css';

export interface ProductArtwork {
  readonly slug: string;
  readonly description: string;
}

interface Mount {
  readonly host: HTMLElement;
  readonly alternate: string;
}

// The stock template exposes an accessible explorer, but no React slot for a
// second view. Keep its children, state and handlers intact on both routes.
function useProductMount(): Mount | null {
  const [mount, show] = useState<Mount | null>(null);
  useLayoutEffect(() => {
    const main = document.getElementById('main-content');
    if (!main) return;
    let host: HTMLElement | undefined;
    const refresh = (): void => {
      if (host?.isConnected) return;
      const region = main.querySelector<HTMLElement>(
        'section[aria-labelledby="hero-heading"] [aria-label="Explore capabilities"], .spi-hero figure.flow',
      );
      if (!region) {
        if (host) show(null);
        host = undefined;
        return;
      }
      host = document.createElement('div');
      host.className = 'identity-host';
      region.prepend(host);
      show({ host, alternate: region.matches('figure') ? 'Provider diagram' : 'Capabilities' });
    };
    refresh();
    const observer = new MutationObserver(refresh);
    observer.observe(main, { childList: true });
    return () => {
      observer.disconnect();
      host?.remove();
    };
  }, []);
  return mount;
}

function Views({ artwork, alternate }: { readonly artwork: ProductArtwork; readonly alternate: string }): ReactElement {
  const [demo, setDemo] = useState(true);
  return (
    <div className="product-views" data-demo={demo}>
      <div className="product-switch" role="group" aria-label="Product views">
        <button type="button" aria-pressed={demo} onClick={() => setDemo(true)}>Product demo</button>
        <button type="button" aria-pressed={!demo} onClick={() => setDemo(false)}>{alternate}</button>
      </div>
      <div hidden={!demo}>
        {createElement('helms-product-hero', { 'data-product': artwork.slug },
          <img src={'/identity/' + artwork.slug + '.webp'} alt={artwork.description} width={1536} height={896} />,
        )}
      </div>
    </div>
  );
}

export function ProductIdentity(artwork: ProductArtwork): ReactElement | null {
  const mount = useProductMount();
  return mount ? createPortal(<Views artwork={artwork} alternate={mount.alternate} />, mount.host) : null;
}
