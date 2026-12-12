import type { JSX } from 'preact';
import { useState } from 'preact/hooks';
import { Input } from '../atoms/Input';
import { joinCommand, parseInvitation } from '../domain/invitation';
import { CopyField } from '../molecules/CopyField';
import { Field } from '../molecules/Field';

export interface JoinNamespaceProps {
  readonly profiles: readonly string[];
}

/** Nothing in this form is transmitted. Profile creation and broker trust
 * remain with the operator running the CLI on the console host. */
export function JoinNamespace({ profiles }: JoinNamespaceProps): JSX.Element {
  const [text, setText] = useState('');
  const [confirmed, setConfirmed] = useState(false);
  const [login, setLogin] = useState('');
  const [profile, setProfile] = useState('');
  const [peers, setPeers] = useState('');
  const invite = parseInvitation(text);
  const taken = profiles.includes(profile);
  const command = invite && confirmed && !taken && joinCommand(invite, { login, profile, agent: '', peers }, true);
  return (
    <section className="ck-card ab-invite" aria-labelledby="join-title">
      <h2 id="join-title">Join a namespace</h2>
      <Field label="Invitation JSON" id="join-invitation" hint="Paste only the public project.json from your host. This preview stays in your browser."
        error={text && !invite ? 'Use a valid invitation up to 4 KiB with no credentials or extra fields.' : null}>
        <textarea className="input" id="join-invitation" rows={4} maxLength={4097} spellcheck={false} autoComplete="off"
          value={text} onInput={(event) => { setText(event.currentTarget.value); setConfirmed(false); }} />
      </Field>
      {invite && (
        <>
          <p role="status">Broker <b>{invite.server}</b> · Namespace <b>{invite.namespace}</b>{invite.room && <> · Room <b>#{invite.room}</b></>}</p>
          <label>
            <input type="checkbox" checked={confirmed} onChange={(event) => setConfirmed(event.currentTarget.checked)} />{' '}
            I verified these details independently with the host.
          </label>
          {confirmed && (
            <>
              <div className="ab-invite-grid">
                <Field id="join-login" label="Personal broker login">
                  <Input id="join-login" value={login} onValueChange={setLogin} />
                </Field>
                <Field id="join-alias" label="New profile" error={taken ? 'Choose a new profile name.' : null}>
                  <Input id="join-alias" value={profile} onValueChange={setProfile} />
                </Field>
                <Field id="join-peers" label="Verified peer IDs" hint="Separate IDs with commas.">
                  <Input id="join-peers" value={peers} onValueChange={setPeers} />
                </Field>
              </div>
              {command ? (
                <>
                  <p>On the console host, run this beside the verified project.json. For a private CA, append <code>--ca-file ca.pem</code> with the verified certificate.</p>
                  <CopyField block value={command} label="Copy the profile command" />
                  <p>Supply this profile’s password variable through your secret manager. Set the operator handle to match the console.</p>
                  <CopyField block value={`agent-bus --profile ${profile} identity set-operator --handle ${login} --name ${login} --non-interactive`} label="Copy the operator command" />
                  {invite.room && <CopyField block value={`agent-bus --profile ${profile} --as-operator room join ${invite.room}`} label="Copy the room command" />}
                  <p>Add <b>{profile}</b> to the console’s <code>AGENT_BUS_UI_PROFILES</code> list and restart the console. Every named profile needs its own state root.</p>
                </>
              ) : <p className="help">Use a lowercase login and profile name and at least one verified peer.</p>}
            </>
          )}
        </>
      )}
    </section>
  );
}
