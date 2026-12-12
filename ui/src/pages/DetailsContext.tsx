import { roomAudience } from '../../server/attention';
import type { ComponentChildren } from 'preact';
import { useEffect } from 'preact/hooks';
import {
  buildActorDisplayMap,
  canOperatorAck,
  indexAnswers,
  isOwnMailboxEnvelope,
  resolveActors,
  waitsForAnswer,
} from '../domain/selectors';
import type { IdentityRecord, UiSnapshot } from '../domain/types';
import { EnrollDetail } from '../organisms/EnrollDetail';
import { EnvelopeDetail } from '../organisms/EnvelopeDetail';
import { ExtensionDetail } from '../organisms/ExtensionDetail';
import { IdentityDetail } from '../organisms/IdentityDetail';
import { RecordDetail } from '../organisms/RecordDetail';
import { RoomDetail } from '../organisms/RoomDetail';
import {
  actingOperatorSignal,
  extensionDetailSignal,
  extensionLogsSignal,
  isBusy,
  loadExtensionDetail,
  loadExtensionLogs,
  modeSignal,
  navigateTrace,
  replyTargetIdSignal,
  resetExtensionLogs,
  routeSignal,
  runOperatorAction,
  selectItem,
  navigate,
  detailsOpenSignal,
  snapshotSignal,
} from '../state/store';
import { APPROVE_TEMPLATE } from './EnrollmentPage';
import { runExtensionAction } from './ExtensionsPage';

function labelFor(identity: IdentityRecord, identities: readonly IdentityRecord[]): string {
  const map = buildActorDisplayMap(
    identities.map((i) => ({ address: i.address, actorKind: i.actorKind, operator: i.operator, alias: i.alias, agentName: i.agentName })),
  );
  return map.get(identity.address) ?? identity.alias;
}

function Back({ label }: { readonly label: string }) {
  return (
    <button type="button" className="ck-mini ck-back" onClick={() => selectItem(null)}>
      ← {label}
    </button>
  );
}

function Hint({ title, text }: { readonly title: string; readonly text: string }) {
  return (
    <section className="ck-sec">
      <h3 className="ck-sec-t">{title}</h3>
      <p className="muted">{text}</p>
    </section>
  );
}

function roomContext(snap: UiSnapshot, name: string): ComponentChildren {
  const room = snap.rooms.find((r) => r.name === name);
  if (!room) return <Hint title={`#${name}`} text="This room is not in the snapshot." />;
  const mode = modeSignal.value;
  return (
    <>
      <section className="ck-sec">
        <h3 className="ck-sec-t">#{room.name}</h3>
      </section>
      <RoomDetail
        key={room.name}
        envelopes={snap.envelopes}
        onSelectMessage={(id) => selectItem({ kind: 'env', id })}
        room={room}
        identities={snap.identities}
        mode={mode}
        inviteBusy={isBusy('room_invite', room.name)}
        archiveBusy={isBusy('room_archive', room.name)}
        onInvite={async (roomName, member) =>
          (await runOperatorAction('room_invite', { room: roomName, member }, { success: `Invited ${member} to #${roomName}.`, failure: 'Could not invite' })).ok
        }
        onArchive={(roomName) =>
          void runOperatorAction('room_archive', { room: roomName }, { success: `#${roomName} archived.`, failure: `Could not archive #${roomName}` })
        }
      />
    </>
  );
}

/**
 * What the details panel shows: the selected item, else details for the place you are in,
 * else a line on what you can select here. It loads extension detail itself, and drops a
 * late answer for an extension you have left.
 */
export function DetailsContext() {
  const snap = snapshotSignal.value;
  const route = routeSignal.value;
  const mode = modeSignal.value;
  const operator = actingOperatorSignal.value;
  const sel = route.selection;
  const extName = sel?.kind === 'extension' ? sel.name : null;

  useEffect(() => {
    resetExtensionLogs();
    if (extName) void loadExtensionDetail(extName);
  }, [extName]);

  if (!snap) return <Hint title="Details" text="Waiting for the bus." />;
  const self = snap.status.identity;

  if (sel?.kind === 'env') {
    const env = snap.envelopes.find((e) => e.id === sel.id);
    if (!env) return <Hint title="Envelope" text="This envelope is no longer in the snapshot." />;
    const sender = snap.identities.find((i) => i.address === env.from);
    const display = sender ? labelFor(sender, snap.identities) : env.fromAlias;
    const audience = roomAudience(env);
    const room = audience ? snap.rooms.find((r) => r.name === audience) : null;
    return (
      <section className="ab-sec-group">
        <div className="ck-sec">
          <Back label={route.trace.kind === 'room' ? 'Room details' : 'Back'} />
        </div>
        <EnvelopeDetail
          key={env.id}
          envelopes={snap.envelopes}
          onSelectMessage={(id) => selectItem({ kind: 'env', id })}
          envelope={env}
          self={self}
          identities={snap.identities}
          displayName={display}
          canReply={mode === 'operator' && (room?.state ?? 'open') === 'open'}
          canAck={mode === 'operator' && canOperatorAck(env, operator, self)}
          ackBusy={isBusy('ack', env.id)}
          waiting={waitsForAnswer(env, new Set(snap.openRequestIds), indexAnswers(snap.envelopes))}
          showDelivery={isOwnMailboxEnvelope(env, mode, self, operator)}
          activeThreadFilter={route.params['thread'] ?? null}
          onReply={(id) => {
            if (route.tab !== 'rooms') navigateTrace(audience ? { kind: 'room', name: audience } : { kind: 'inbox' });
            replyTargetIdSignal.value = id;
            document.getElementById('c-body')?.focus();
          }}
          onAck={(id) => void runOperatorAction('ack', { id }, { success: 'Acknowledged.', failure: 'Could not acknowledge' })}
          onShowThread={(thread) => {
            navigate({ selection: null, params: { thread } });
            if (window.matchMedia?.('(max-width: 1179px)').matches) detailsOpenSignal.value = false;
          }}
        />
      </section>
    );
  }

  if (sel?.kind === 'room') {
    return (
      <>
        <div className="ck-sec">
          <Back label="Clear selection" />
        </div>
        {roomContext(snap, sel.name)}
      </>
    );
  }

  if (sel?.kind === 'peer') {
    const id = snap.identities.find((i) => i.address === sel.address);
    if (!id) return <Hint title="Session" text="This session is no longer in the roster." />;
    return (
      <>
        <div className="ck-sec">
          <Back label="Clear selection" />
        </div>
        <IdentityDetail
          identity={id}
          displayName={labelFor(id, snap.identities)}
          isSelf={id.address === self}
          onMessage={(address) => navigateTrace({ kind: 'direct', peer: address })}
          onOpenRoom={(roomName) => navigateTrace({ kind: 'room', name: roomName })}
        />
      </>
    );
  }

  if (sel?.kind === 'record') {
    const rec = snap.records.find((r) => r.id === sel.id);
    if (!rec) return <Hint title="Record" text="This record is no longer in the snapshot." />;
    const actors = resolveActors([rec.from ?? '', rec.claimedBy ?? ''].filter(Boolean), snap.identities);
    return (
      <>
        <div className="ck-sec">
          <Back label="Clear selection" />
        </div>
        <RecordDetail record={rec} actors={actors} />
      </>
    );
  }

  if (sel?.kind === 'extension') {
    const ext = snap.extensions.find((e) => e.name === sel.name);
    if (!ext) return <Hint title="Extension" text="This extension is no longer configured." />;
    const detailState = extensionDetailSignal.value;
    const forThis = detailState.name === ext.name;
    return (
      <>
        <div className="ck-sec">
          <Back label="Clear selection" />
          <h3 className="ck-sec-t">{ext.name}</h3>
        </div>
        <ExtensionDetail
          key={ext.name}
          extension={ext}
          supervisorCount={snap.supervisors.length}
          detailStatus={forThis ? detailState.status : 'loading'}
          detail={forThis ? detailState.data : null}
          detailError={forThis ? detailState.error : null}
          logsState={extensionLogsSignal.value}
          mode={mode}
          isBusy={(action) => isBusy(`extension_${action}`, ext.name)}
          onRetry={() => void loadExtensionDetail(ext.name)}
          onLoadLogs={(name) => void loadExtensionLogs(name)}
          onPause={(name) => runExtensionAction('pause', name)}
          onResume={(name) => runExtensionAction('resume', name)}
          onRestart={(name) => runExtensionAction('restart', name)}
          onUnquarantine={(name) => runExtensionAction('unquarantine', name)}
        />
      </>
    );
  }

  if (sel?.kind === 'enroll') {
    const req = snap.enrollment.pending.find((r) => r.id === sel.id);
    if (!req) return <Hint title="Request" text="This request is no longer pending." />;
    return (
      <>
        <div className="ck-sec">
          <Back label="Clear selection" />
        </div>
        <EnrollDetail request={req} approveTemplate={APPROVE_TEMPLATE} />
      </>
    );
  }

  // Nothing selected: details for the place.
  if (route.tab === 'rooms') {
    const scope = route.trace;
    if (scope.kind === 'room') return roomContext(snap, scope.name);
    if (scope.kind === 'direct') {
      const id =
        snap.identities.find((i) => i.address === scope.peer) ??
        snap.identities.find((i) => i.alias === scope.peer || i.agentName === scope.peer);
      return id ? (
        <IdentityDetail
          identity={id}
          displayName={labelFor(id, snap.identities)}
          isSelf={id.address === self}
          onOpenRoom={(roomName) => navigateTrace({ kind: 'room', name: roomName })}
        />
      ) : (
        <Hint title={scope.peer} text="The roster does not name this identity." />
      );
    }
    const title = scope.kind === 'inbox' ? 'Inbox' : scope.kind === 'requests' ? 'Open requests' : 'Timeouts';
    return <Hint title={title} text="Select an envelope to see its details here." />;
  }
  if (route.tab === 'enrollment' && route.params['join'] === '1') {
    return <Hint title="Verify the invitation" text="Confirm the broker, namespace and room with the host. Keep passwords and private keys in your secret manager." />;
  }
  const hints: Record<string, readonly [string, string]> = {
    agents: ['Agents and operators', 'Select a session to see its details here.'],
    records: ['Records', 'Select a record to see its claim, lease and refs here.'],
    protocol: ['Protocol', 'Rules, versions and fleet adoption are on the left.'],
    extensions: ['Extensions', 'Select an extension to see its health, dead letters and logs here.'],
    enrollment: ['Enrollment', 'Check each fingerprint word with the requester, then approve from the CLI.'],
    health: ['Health', 'What needs a person shows below.'],
  };
  const [title, text] = hints[route.tab] ?? ['Details', ''];
  return <Hint title={title} text={text} />;
}
