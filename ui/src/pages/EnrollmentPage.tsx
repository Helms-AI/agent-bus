import { JoinNamespace } from '../organisms/JoinNamespace';
import { directorySignal } from '../state/namespaceDirectory';
import { RemoteInvite } from '../organisms/RemoteInvite';
import { Avatar } from '../atoms/Avatar';
import { Badge } from '../atoms/Badge';
import { Time } from '../atoms/Time';
import { avatarLetters, plural } from '../domain/selectors';
import type { EnrollAutoStatus, EnrollRequest } from '../domain/types';
import { AsyncRegion } from '../molecules/AsyncRegion';
import { CopyField } from '../molecules/CopyField';
import { Fingerprint } from '../molecules/Fingerprint';
import { KeyValueList } from '../molecules/KeyValueList';
import { ViewHeader } from '../molecules/ViewHeader';
import { loadErrorSignal, loadStatusSignal, refreshSnapshot, routeSignal, selectItem, snapshotSignal } from '../state/store';
import { BusViewTemplate } from '../templates/BusViewTemplate';

export const APPROVE_TEMPLATE = 'agent-bus enroll approve <words the requester read to you>';

function autoWords(auto: EnrollAutoStatus): { readonly tone: 'warn' | 'ok'; readonly text: string } {
  switch (auto.state) {
    case 'on':
      return {
        tone: 'warn',
        text: `Auto-approve is on${auto.ruleCount > 0 ? ` with ${plural(auto.ruleCount, 'rule', 'rules')}` : ''}. Requests that match a rule are approved without you.`,
      };
    case 'env_off':
      return { tone: 'ok', text: 'Auto-approve is off by environment. Each request waits for you.' };
    case 'paused':
      return { tone: 'ok', text: 'Auto-approve is paused. Each request waits for you.' };
    case 'off':
    default:
      return { tone: 'ok', text: 'Auto-approve is off. Each request waits for you.' };
  }
}

/** Enrollment: identities asking to join. You check the fingerprint words with the requester, then approve from the CLI. */
export function EnrollmentPage() {
  const snap = snapshotSignal.value;
  const status = loadStatusSignal.value;
  const error = loadErrorSignal.value;
  const route = routeSignal.value;
  if (route.params['join'] === '1') {
    return (
      <BusViewTemplate header={<ViewHeader title="Enrollment" subtitle="Connect a trusted operator profile." />}>
        <JoinNamespace profiles={directorySignal.value?.namespaces.map((row) => row.id) ?? []} />
      </BusViewTemplate>
    );
  }
  const auto = autoWords(snap?.enrollment.autoApprove ?? { state: 'off', ruleCount: 0 });
  const pending = snap?.enrollment.pending ?? [];
  const selected = route.selection?.kind === 'enroll' ? route.selection.id : null;

  const card = (req: EnrollRequest, n: number) => (
    <article
      key={req.id}
      className={selected === req.id ? 'ck-card is-sel' : 'ck-card'}
      style={{ '--i': String(Math.min(n, 12)) }}
    >
      <header className="ck-card-h">
        <Avatar host="tool" letters={avatarLetters(req.requester, 'agent', req.host)} small />
        <h3>{req.requester}</h3>
        <Badge tone="warn">Pending</Badge>
      </header>
      <p className="label">Fingerprint · check each word with the requester</p>
      <Fingerprint fingerprint={req.fingerprint} />
      <KeyValueList
        inline
        items={[
          { term: 'Host', value: req.host },
          { term: 'Requested', value: req.requestedAt ? <Time iso={req.requestedAt} /> : null },
          { term: 'Expires', value: req.expiresAt ? <Time iso={req.expiresAt} /> : null },
        ]}
      />
      <p className="label">Approve from the CLI</p>
      <CopyField block value={APPROVE_TEMPLATE} label="Copy the approve command" />
      <div className="actions">
        <button
          type="button"
          className="btn sm quiet"
          aria-pressed={selected === req.id ? 'true' : 'false'}
          onClick={() => selectItem({ kind: 'enroll', id: req.id })}
        >
          Details
        </button>
      </div>
    </article>
  );

  return (
    <BusViewTemplate
      header={
        <ViewHeader
          title="Enrollment"
          subtitle="Prepare a remote invitation or review requests for approval."
        />
      }
    >
      {snap ? (
        <RemoteInvite
          key={route.params['room'] ?? ''}
          endpoint={snap.status.endpointHost ?? ''}
          namespace={snap.status.namespace ?? 'bus'}
          initialRoom={snap.rooms.find((r) => r.name === route.params['room'] && r.state === 'open')?.name ?? ''}
        />
      ) : null}
      <p className="status-note" data-tone={auto.tone}>
        {auto.text}
      </p>
      <AsyncRegion
        status={status}
        data={pending}
        isEmpty={(list) => list.length === 0}
        error={error}
        onRetry={() => void refreshSnapshot()}
        empty={{
          title: 'No pending enrollment requests',
          description: 'Requests appear here for you to check their fingerprint with the requester.',
          command: 'agent-bus enroll pending',
        }}
      >
        {(list) => <div className="ck-cards">{list.map(card)}</div>}
      </AsyncRegion>
    </BusViewTemplate>
  );
}
