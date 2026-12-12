import type { ComponentChildren } from 'preact';
import { IconButton } from '../atoms/IconButton';
import type { AttentionItem } from '../domain/selectors';
import { AttentionList } from '../molecules/AttentionList';

export interface DetailsPanelProps {
  /** Details for what is selected, or for the place you are in. */
  readonly context: ComponentChildren;
  readonly attention: readonly AttentionItem[];
  readonly onFollowAttention?: () => void;
  readonly onClose: () => void;
}

/** The panel on the right: details for what you picked, then what on the bus needs a person. */
export function DetailsPanel({ context, attention, onFollowAttention, onClose }: DetailsPanelProps) {
  return (
    <>
      <div className="ck-aside-h">
        <h2 className="label">Details</h2>
        <IconButton icon="close" label="Close details" quiet onClick={onClose} />
      </div>
      <div className="ck-aside-scroll">
        {context}
        {attention.length > 0 && <section className="ck-sec">
          <h3 className="label">Bus attention</h3>
          <AttentionList items={attention} {...(onFollowAttention ? { onFollow: onFollowAttention } : {})} />
        </section>}
      </div>
    </>
  );
}
