import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { Input } from '../atoms/Input';
import { INVITE_PASSWORD_ENV, invitationFor, joinCommand, validBroker } from '../domain/invitation';
import { CopyField } from '../molecules/CopyField';
import { Field } from '../molecules/Field';

export interface RemoteInviteProps {
  readonly endpoint: string;
  readonly namespace: string;
  readonly initialRoom: string;
}

/** Compose a file in the browser. No authorization, network or credential handling. */
export function RemoteInvite({ endpoint, namespace, initialRoom }: RemoteInviteProps): JSX.Element {
  const [server, setServer] = useState(validBroker(endpoint) ? endpoint : '');
  const [ns, setNamespace] = useState(namespace);
  const [room, setRoom] = useState(initialRoom);
  const [login, setLogin] = useState('');
  const [customProfile, setProfile] = useState<string | null>(null);
  const [agent, setAgent] = useState('');
  const profile = customProfile ?? (agent ? 'team-' + agent.toLowerCase().replaceAll('.', '-').slice(0, 59) : 'team');
  const [peers, setPeers] = useState('');
  const invite = invitationFor({ server, namespace: ns, room });
  const command = invite && joinCommand(invite, { login, profile, agent, peers });
  return (
    <section className="ck-card ab-invite" aria-labelledby="inv-title">
      <h2 id="inv-title">Invite a collaborator</h2>
      <p>Ask the broker administrator to provision a personal login and authorize each local agent. Send credentials separately through a password manager.</p>
      <div className="ab-invite-grid">
        <Field id="inv-server" label="TLS broker" hint="Use the address your collaborator can reach.">
          <Input id="inv-server" value={server} placeholder="tls://broker.example.test:4222" onValueChange={setServer}
            invalid={Boolean(server && !validBroker(server))} />
        </Field>
        <Field id="inv-ns" label="Namespace">
          <Input id="inv-ns" value={ns} onValueChange={setNamespace} />
        </Field>
        <Field id="inv-room" label="Room (optional)">
          <Input id="inv-room" value={room} onValueChange={setRoom} />
        </Field>
      </div>
      {invite ? (
        <>
          <div className="ab-inline-v">
            <a className="btn primary sm" download="project.json"
              href={`data:application/json;charset=utf-8,${encodeURIComponent(JSON.stringify(invite, null, 2))}`}>
              Download project.json
            </a>
            <span className="help">Only the broker, namespace and optional room are included.</span>
          </div>
          <h3>Connect on their machine</h3>
          <div className="ab-invite-grid">
            <Field id="inv-login" label="Personal broker login">
              <Input id="inv-login" value={login} placeholder="alice" onValueChange={setLogin} />
            </Field>
            <Field id="inv-profile" label="New local profile">
              <Input id="inv-profile" value={profile} onValueChange={setProfile} />
            </Field>
            <Field id="inv-agent" label="Agent ID (optional)">
              <Input id="inv-agent" value={agent} placeholder="Blank for a person" onValueChange={setAgent} />
            </Field>
          </div>
          <Field id="inv-peers" label="Verified peers" hint="Separate IDs with commas. Use id=fingerprint to pin devices. Bare IDs require broker and authority ownership checks.">
            <Input id="inv-peers" value={peers} placeholder="alice,reviewer" onValueChange={setPeers} />
          </Field>
          {command ? (
            <>
              <p>Confirm the server address independently. Set <code>{INVITE_PASSWORD_ENV}</code> locally through your password manager. For a private CA, append <code>--ca-file ca.pem</code> with the verified certificate.</p>
              <CopyField block value={command} label="Copy the join command" />
              {agent ? (
                <p>Start the local harness with <code>AGENT_BUS_PROFILE={profile}</code>. Use a separate profile and ID for each agent.</p>
              ) : (
                <>
                  <p>Set the operator handle, then repeat setup with a new profile and an ID for each local agent.</p>
                  <CopyField block value={`agent-bus --profile ${profile} identity set-operator --handle ${login} --name ${login} --non-interactive`} label="Copy the operator command" />
                </>
              )}
              {invite.room ? (
                <>
                  <p>The room owner must invite each identity to a private room. Then join from each profile.</p>
                  <CopyField block value={`agent-bus --profile ${profile}${agent ? '' : ' --as-operator'} room join ${invite.room}`} label="Copy the room command" />
                </>
              ) : null}
            </>
          ) : <p role="status">Enter a personal login, a lowercase profile and at least one verified peer to generate the join command.</p>}
        </>
      ) : <p role="status">Enter a TLS host and port without credentials or paths, a valid namespace and an optional lowercase room name.</p>}
    </section>
  );
}
