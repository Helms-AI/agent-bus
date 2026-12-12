import type { ComponentChildren } from 'preact';

export interface ConversationTemplateProps {
  readonly header: ComponentChildren;
  readonly feed: ComponentChildren;
  readonly composer?: ComponentChildren;
}

/** A conversation: its head, the bus rail of envelopes, and the composer at the foot. */
export function ConversationTemplate({ header, feed, composer }: ConversationTemplateProps) {
  return (
    <div className="ck-pane ab-conversation">
      {header}
      {feed}
      {composer}
    </div>
  );
}
