import type { JSX } from 'preact';
import type { MentionMember } from '../domain/mentions';

export interface AudiencePreviewProps {
  readonly destination?: string;
  readonly room: string | null;
  readonly to: string;
  readonly alerts: readonly MentionMember[];
  readonly responders: readonly string[];
  readonly requiresAnswer: boolean;
  readonly problem: string | null;
  readonly onToggle: (address: string) => void;
}

export function AudiencePreview({
  destination, room, to, alerts, responders, requiresAnswer, problem, onToggle,
}: AudiencePreviewProps): JSX.Element {
  const expected = alerts.filter((m) => responders.includes(m.address));
  const labels = (members: readonly MentionMember[]): string =>
    members.map((m) => '@' + m.label).join(', ');
  const replies = expected.length ? labels(expected) : !requiresAnswer ? 'None' : alerts.length
    ? 'Choose below' : room ? 'All room members' : to;
  return (
    <div className="ab-audience">
      <p role="status" aria-atomic="true">
        {destination && <span>Via <b>{destination}</b></span>}
        <span>{room ? <>Everyone in <b>#{room}</b></> : <>Private to <b>{to}</b></>}</span>
        {alerts.length > 0 && <span>Alerts <b>{labels(alerts)}</b></span>}
        <span>Expected replies <b>{replies}</b></span>
      </p>
      {alerts.length > 0 && (
        <fieldset>
          <legend>Request a reply from</legend>
          {alerts.map((m) => (
            <label key={m.address} title={m.address}>
              <input type="checkbox" checked={responders.includes(m.address)} onChange={() => onToggle(m.address)} />
              @{m.label}
            </label>
          ))}
        </fieldset>
      )}
      {problem && <p className="help err" role="alert">{problem}</p>}
    </div>
  );
}
