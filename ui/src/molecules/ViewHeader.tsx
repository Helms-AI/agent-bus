import type { ComponentChildren, JSX } from 'preact';

export interface ViewHeaderProps {
  readonly title: ComponentChildren;
  readonly subtitle?: ComponentChildren;
  readonly actions?: ComponentChildren;
}

/** The head of a view: its name, one line about it, and its controls. */
export function ViewHeader({ title, subtitle, actions }: ViewHeaderProps): JSX.Element {
  return (
    <header className="ck-head grid-bg">
      <div className="ck-head-t">
        <h1>{title}</h1>
        {subtitle ? <p>{subtitle}</p> : null}
      </div>
      {actions ? <div className="ck-head-e">{actions}</div> : null}
    </header>
  );
}
