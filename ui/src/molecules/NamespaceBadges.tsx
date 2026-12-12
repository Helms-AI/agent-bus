import type { JSX } from 'preact';
import type { NamespaceMention } from '../../server/namespaces';
import { Count } from '../atoms/Count';
import { Icon } from '../atoms/Icon';

export interface NamespaceBadgesProps {
  readonly items: readonly NamespaceMention[];
  readonly elsewhere?: boolean;
}

/** A question awaiting this operator counts once, even before it is read. */
export function NamespaceBadges({ items, elsewhere = false }: NamespaceBadgesProps): JSX.Element | null {
  if (!items.length) return null;
  const waiting = items.reduce((total, item) => total + (item.waiting ? 1 : 0), 0);
  const unread = items.length - waiting;
  const mentions = unread === 1 ? 'unread mention' : 'unread mentions';
  const requests = waiting === 1 ? 'request waiting for your reply' : 'requests waiting for your reply';
  return (
    <span className="ab-ns-badges">
      {elsewhere && <span className="ab-ns-elsewhere">Elsewhere</span>}
      {unread > 0 && (
        <span key={'mentions-' + unread} className="ab-ns-badge" title={unread + ' ' + mentions}>
          <b aria-hidden="true">@</b>
          <Count value={unread} unit={mentions} />
        </span>
      )}
      {waiting > 0 && (
        <span key={'requests-' + waiting} className="ab-ns-badge ab-ns-waiting" title={waiting + ' ' + requests}>
          <Icon name="requests" />
          <Count value={waiting} unit={requests} />
        </span>
      )}
    </span>
  );
}
