import { roomAudience } from '../../server/attention';
import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { Button } from '../atoms/Button';
import { Input } from '../atoms/Input';
import { Time } from '../atoms/Time';
import { resolveActors, roomRoster } from '../domain/selectors';
import type { EnvelopeRecord, IdentityRecord, RoomMember, RoomRecord, UiMode } from '../domain/types';
import { ActorList, type ActorListEntry } from '../molecules/ActorList';
import { ActorName } from '../molecules/ActorName';
import { CopyField } from '../molecules/CopyField';
import { Disclosure } from '../molecules/Disclosure';
import { Field } from '../molecules/Field';
import { InlineConfirm } from '../molecules/InlineConfirm';
import { KeyValueList, type KeyValueItem } from '../molecules/KeyValueList';

export interface RoomDetailProps {
  readonly room: RoomRecord;
  readonly identities: readonly IdentityRecord[];
  readonly envelopes?: readonly EnvelopeRecord[];
  readonly mode: UiMode;
  readonly inviteBusy?: boolean;
  readonly archiveBusy?: boolean;
  readonly onInvite?: (roomName: string, member: string) => Promise<boolean>;
  readonly onArchive?: (roomName: string) => void;
  readonly onSelectMessage?: (id: string) => void;
}

export function RoomDetail({
  room,
  identities,
  envelopes = [],
  mode,
  inviteBusy = false,
  archiveBusy = false,
  onInvite,
  onArchive,
  onSelectMessage,
}: RoomDetailProps): JSX.Element {
  const [inviteTarget, setInviteTarget] = useState('');
  const { joined, invited } = roomRoster(room);
  const actorMap = resolveActors(
    [room.owner, ...joined.map((m) => m.address), ...invited.map((m) => m.address), ...room.viewers.map((v) => v.address)],
    identities,
  );
  const roster = new Set(identities.map((id) => id.address));
  const toEntry = (member: RoomMember): ActorListEntry => {
    const actor = roster.has(member.address) ? actorMap.get(member.address) : undefined;
    return {
      address: member.address,
      displayName: actor?.displayName ?? member.address,
      actorKind: actor?.actorKind ?? member.actorKind,
      operator: actor?.operator ?? null,
      host: actor?.host ?? null,
      leaseActive: member.status === 'member' && Boolean(actor?.leaseActive),
      meta: member.address === room.owner ? 'Owner' : null,
    };
  };
  const viewerEntries: ActorListEntry[] = room.viewers.map((viewer) => {
    const actor = roster.has(viewer.address) ? actorMap.get(viewer.address) : undefined;
    return {
      address: viewer.address,
      displayName: actor?.displayName ?? (viewer.alias || viewer.address),
      actorKind: actor?.actorKind ?? viewer.actorKind,
      operator: actor?.operator ?? viewer.operator,
      host: actor?.host ?? null,
      leaseActive: actor?.leaseActive ?? false,
      meta: viewer.since ? <Time iso={viewer.since} prefix="since" /> : null,
    };
  });

  // Snapshots are chronological and bounded. Do not present their size as the
  // room's lifetime message count or an empty snapshot as an empty room.
  const latest = envelopes.findLast((message) => roomAudience(message) === room.name);
  const owner = actorMap.get(room.owner);
  const ownerListed = joined.some((m) => m.address === room.owner);
  const items: KeyValueItem[] = [
    {
      term: 'Owner',
      value: owner && !ownerListed ? (
        <ActorName
          displayName={owner.displayName}
          actorKind={owner.actorKind}
          operator={owner.operator}
          host={owner.host}
          leaseActive={owner.leaseActive}
          addressTitle={owner.address}
        />
      ) : null,
    },
    {
      term: 'Latest',
      value: latest ? (
        <span className="ab-inline-v">
          {latest.fromAlias || latest.from}
          <Time iso={latest.ts} />
          {onSelectMessage ? (
            <button type="button" className="ck-mini" onClick={() => onSelectMessage(latest.id)}>
              View message
            </button>
          ) : null}
        </span>
      ) : null,
    },
  ];

  const handleInvite = async (): Promise<void> => {
    if (!onInvite || !inviteTarget.trim() || inviteBusy) return;
    const ok = await onInvite(room.name, inviteTarget.trim());
    if (ok) setInviteTarget('');
  };

  return (
    <>
      <section className="ck-sec">
        <div className="ck-meta ab-inline-v">
          {room.isPrivate ? 'Private room' : 'Public room'}
          {room.state === 'archived' ? (
            <span>Archived {room.archivedAt ? <Time iso={room.archivedAt} /> : null}</span>
          ) : null}
        </div>
        {room.purpose ? <p className="ck-text">{room.purpose}</p> : null}
        <KeyValueList items={items} />
      </section>

      <section className="ck-sec">
        <h3 className="label">Members{room.membersKnown ? ` · ${joined.length}` : ''}</h3>
        {room.membersKnown ? (
          joined.length ? <ActorList entries={joined.map(toEntry)} /> : null
        ) : (
          <p className="ck-meta">Member list unavailable</p>
        )}
      </section>

      {invited.length > 0 ? (
        <section className="ck-sec">
          <h3 className="label">Invited · {invited.length}</h3>
          <ActorList entries={invited.map(toEntry)} />
        </section>
      ) : null}

      {viewerEntries.length > 0 ? (
        <section className="ck-sec">
          <h3 className="label">Viewing now · {viewerEntries.length}</h3>
          <ActorList entries={viewerEntries} />
        </section>
      ) : null}

      {mode === 'operator' && room.state === 'open' && (onInvite || onArchive) ? (
        <section className="ck-sec">
          <h3 className="label">Manage</h3>
          {onInvite ? (
            <form
              className="ck-inline"
              onSubmit={(e) => {
                e.preventDefault();
                void handleInvite();
              }}
            >
              <Field id="invite-member" label="Invite an identity">
                <Input
                  id="invite-member"
                  value={inviteTarget}
                  placeholder="Agent address or alias"
                  onValueChange={setInviteTarget}
                />
              </Field>
              <Button type="submit" size="sm" variant="primary" loading={inviteBusy} disabled={!inviteTarget.trim()}>
                Invite
              </Button>
            </form>
          ) : null}

          {onArchive ? (
            <div className="actions">
              <InlineConfirm
                label="Archive room"
                prompt={`Archive #${room.name}?`}
                confirmLabel="Archive"
                variant="danger"
                loading={archiveBusy}
                onConfirm={() => onArchive(room.name)}
              />
            </div>
          ) : null}
        </section>
      ) : null}

      {room.refs.length > 0 ? (
        <section className="ck-sec">
          <Disclosure summary="Room references">
            {room.refs.map((ref, index) => (
              <CopyField key={index} value={ref} label={`Copy ref ${ref}`} truncate={28} />
            ))}
          </Disclosure>
        </section>
      ) : null}
    </>
  );
}
