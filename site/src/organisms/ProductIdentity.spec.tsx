import { fireEvent, render, screen, waitFor } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { ProductIdentity } from './ProductIdentity';

describe('Product identity', () => {
  it('preserves the original view and remounts once after visiting documentation', async () => {
    function page(home: boolean): React.JSX.Element {
      return <>
        <main id="main-content">
          {home ? <section aria-labelledby="hero-heading"><section aria-label="Explore capabilities">
            <input aria-label="Example" defaultValue="Example" />
          </section></section> : <article>Documentation</article>}
        </main>
        <ProductIdentity slug="sample" description="An interactive example" />
      </>;
    }
    const { rerender, container } = render(page(true));
    const example = screen.getByLabelText('Example');
    fireEvent.change(example, { target: { value: 'Saved state' } });
    fireEvent.click(screen.getByRole('button', { name: 'Capabilities' }));
    expect(screen.getByRole('button', { name: 'Product demo' })).toHaveAttribute('aria-pressed', 'false');
    expect(screen.getByLabelText('Example')).toHaveValue('Saved state');
    rerender(page(false));
    expect(container.querySelector('helms-product-hero')).toBeNull();
    rerender(page(true));
    await waitFor(() => expect(container.querySelectorAll('helms-product-hero')).toHaveLength(1));
  });
});
