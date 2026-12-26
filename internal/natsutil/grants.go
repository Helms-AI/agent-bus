package natsutil

import "strings"

// AllowList specifies NATS publish/subscribe allow subjects.
type AllowList struct {
	Allow []string `json:"allow"`
}

// PermissionSet defines NATS authorization permissions for a user.
type PermissionSet struct {
	Publish   AllowList `json:"publish"`
	Subscribe AllowList `json:"subscribe"`
}

func inboxPrefix(name string) string {
	return "_INBOX." + strings.NewReplacer("-", "_").Replace(name)
}

// InboxPrefixFor computes the scoped `_INBOX.<sanitized>` prefix for a login name.
func InboxPrefixFor(login string) string {
	if login == "" {
		return "_INBOX"
	}
	return inboxPrefix(login)
}

// MessagingGrantsOptions configures least-privilege grants for an agent messaging client.
type MessagingGrantsOptions struct {
	Namespace   string
	Namespaces  []string
	Agent       string
	Agents      []string
	InboxPrefix string
}

// MessagingGrants builds least-privilege RPC/reply/wake grants matching Node `messagingGrants`.
func MessagingGrants(opts MessagingGrantsOptions) PermissionSet {
	nsList := resolveNSList(opts.Namespace, opts.Namespaces)
	agents := opts.Agents
	if len(agents) == 0 && opts.Agent != "" {
		agents = []string{opts.Agent}
	}
	pub := []string{}
	sub := []string{}
	for _, ns := range nsList {
		for _, ag := range agents {
			if ag == "*" {
				pub = append(pub, ns+".rpc.*", ns+".presence.*")
				continue
			}
			pub = append(pub, ns+".rpc."+AgentToken(ag), ns+".presence.*")
		}
		for _, ag := range agents {
			if ag == "*" {
				sub = append(sub, ns+".reply.>", ns+".wake.>", ns+".presence.*")
				continue
			}
			tok := AgentToken(ag)
			sub = append(sub, ns+".reply."+tok+".*", ns+".wake."+tok, ns+".presence.*")
		}
	}
	if opts.InboxPrefix != "" {
		// Note: messagingGrants puts inbox under separate grant or only when specified
		_ = opts.InboxPrefix
	}
	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

// AuthorityGrantsOptions configures grants for the NATS Messaging Authority.
type AuthorityGrantsOptions struct {
	Namespace  string
	Namespaces []string
	Inbox      string
}

// AuthorityGrants returns exact authority publish/subscribe subject allowlists.
func AuthorityGrants(opts AuthorityGrantsOptions) PermissionSet {
	nsList := resolveNSList(opts.Namespace, opts.Namespaces)
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX.authority"
	}
	pub := []string{}
	sub := []string{}
	for _, ns := range nsList {
		pub = append(pub,
			"$JS.API.STREAM.INFO.ABUS_"+ns,
			"$JS.API.STREAM.MSG.GET.ABUS_"+ns,
			"$JS.API.STREAM.INFO.ABNONCE_"+ns,
			"$JS.API.STREAM.MSG.GET.ABNONCE_"+ns,
			"$JS.API.STREAM.INFO.KV_ABREACT_"+ns,
			"$JS.API.STREAM.MSG.GET.KV_ABREACT_"+ns,
			"$JS.API.DIRECT.GET.KV_ABREACT_"+ns+".>",
			"$KV.ABREACT_"+ns+".>",
			ns+".events",
			ns+".nonces.*",
			ns+".reply.>",
			ns+".wake.>",
		)
		sub = append(sub, ns+".rpc.*")
	}
	sub = append(sub, inbox+".>")
	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

// MailboxGrantsOptions configures KV permissions for one or more agents' private mailboxes + RECORDS bucket.
type MailboxGrantsOptions struct {
	Bucket string
	Agent  string
	Agents []string
	Inbox  string
}

// MailboxGrants builds least-privilege JetStream KV direct-get and put grants for agent mailboxes.
func MailboxGrants(opts MailboxGrantsOptions) PermissionSet {
	base := opts.Bucket
	if base == "" {
		base = DefaultMailboxBucket
	}
	agents := opts.Agents
	if len(agents) == 0 && opts.Agent != "" {
		agents = []string{opts.Agent}
	}
	pub := []string{}
	seenRec := false
	for _, ag := range agents {
		names := MailboxBuckets(base, ag)
		pub = append(pub,
			"$JS.API.STREAM.INFO.KV_"+names.Mailbox,
			"$JS.API.STREAM.MSG.GET.KV_"+names.Mailbox,
			"$JS.API.DIRECT.GET.KV_"+names.Mailbox+".>",
			"$KV."+names.Mailbox+".>",
		)
		if !seenRec {
			seenRec = true
			pub = append(pub,
				"$JS.API.STREAM.INFO.KV_"+names.Records,
				"$JS.API.STREAM.MSG.GET.KV_"+names.Records,
				"$JS.API.DIRECT.GET.KV_"+names.Records+".>",
				"$KV."+names.Records+".>",
			)
		}
	}
	inbox := opts.Inbox
	if inbox == "" && len(agents) == 1 {
		inbox = "_INBOX." + agents[0]
	} else if inbox == "" {
		inbox = "_INBOX"
	}
	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: []string{inbox + ".>"}},
	}
}

// DirectoryGrantsOptions configures KV permissions for AGENT_BUS_IDENTITIES.
type DirectoryGrantsOptions struct {
	Bucket string
	Write  *bool
	Inbox  string
}

// DirectoryGrants builds read/write or read-only directory KV grants.
func DirectoryGrants(opts DirectoryGrantsOptions) PermissionSet {
	bucket := opts.Bucket
	if bucket == "" {
		bucket = DefaultIdentityBucket
	}
	write := true
	if opts.Write != nil {
		write = *opts.Write
	}
	pub := []string{
		"$JS.API.STREAM.INFO.KV_" + bucket,
		"$JS.API.STREAM.MSG.GET.KV_" + bucket,
		"$JS.API.DIRECT.GET.KV_" + bucket + ".>",
	}
	if write {
		pub = append(pub, "$KV."+bucket+".>")
	}
	inbox := opts.Inbox
	if inbox == "" {
		if write {
			inbox = "_INBOX.session"
		} else {
			inbox = "_INBOX.authority"
		}
	}
	return PermissionSet{
		Publish:   AllowList{Allow: pub},
		Subscribe: AllowList{Allow: []string{inbox + ".>"}},
	}
}

// ProtocolGrantsOptions configures publisher or reader protocol KV grants.
type ProtocolGrantsOptions struct {
	Bucket  string
	Session string
	Inbox   string
}

// ProtocolPublisherGrants returns publisher protocol KV permissions (`$KV.<bucket>.>`).
func ProtocolPublisherGrants(opts ProtocolGrantsOptions) PermissionSet {
	bucket := opts.Bucket
	if bucket == "" {
		bucket = DefaultProtocolBucket
	}
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX"
	}
	return PermissionSet{
		Publish: AllowList{Allow: []string{
			"$JS.API.STREAM.INFO.KV_" + bucket,
			"$JS.API.STREAM.MSG.GET.KV_" + bucket,
			"$JS.API.DIRECT.GET.KV_" + bucket + ".>",
			"$KV." + bucket + ".>",
		}},
		Subscribe: AllowList{Allow: []string{
			inbox + ".>",
			"$KV." + bucket + ".versions.*",
		}},
	}
}

// ProtocolReaderGrants returns reader protocol KV permissions (versions read + session receipt writes).
func ProtocolReaderGrants(opts ProtocolGrantsOptions) PermissionSet {
	bucket := opts.Bucket
	if bucket == "" {
		bucket = DefaultProtocolBucket
	}
	receiptSubj := "$KV." + bucket + ".receipts.*.*"
	if opts.Session != "" {
		receiptSubj = "$KV." + bucket + ".receipts." + opts.Session + ".*"
	}
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX"
	}
	return PermissionSet{
		Publish: AllowList{Allow: []string{
			"$JS.API.STREAM.INFO.KV_" + bucket,
			"$JS.API.STREAM.MSG.GET.KV_" + bucket,
			"$JS.API.DIRECT.GET.KV_" + bucket + ".>",
			receiptSubj,
		}},
		Subscribe: AllowList{Allow: []string{
			inbox + ".>",
			"$KV." + bucket + ".versions.*",
		}},
	}
}

// ExtensionGrantsOptions configures least-privilege grants for tap vs bridge extensions.
type ExtensionGrantsOptions struct {
	Namespace      string
	Namespaces     []string
	Bridge         bool
	Agents         []string
	IdentityBucket string
	ProtocolBucket string
	Inbox          string
}

// ExtensionGrants returns tap-only (`ABUS` stream read) or bridge (RPC + identity + receipts) permissions.
func ExtensionGrants(opts ExtensionGrantsOptions) PermissionSet {
	nsList := resolveNSList(opts.Namespace, opts.Namespaces)
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX.extension"
	}
	pub := []string{}
	sub := []string{inbox + ".>"}

	for _, ns := range nsList {
		pub = append(pub,
			"$JS.API.STREAM.INFO.ABUS_"+ns,
			"$JS.API.STREAM.MSG.GET.ABUS_"+ns,
		)
	}
	for _, ns := range nsList {
		sub = append(sub, ns+".events", ns+".presence.*")
	}

	if opts.Bridge {
		agents := opts.Agents
		if len(agents) == 0 {
			agents = []string{"*"}
		}
		mg := MessagingGrants(MessagingGrantsOptions{Namespaces: nsList, Agents: agents})
		pub = append(pub, mg.Publish.Allow...)
		sub = append(sub, mg.Subscribe.Allow...)

		if opts.IdentityBucket != "" || len(nsList) > 0 {
			idBucket := opts.IdentityBucket
			if idBucket == "" {
				idBucket = DefaultIdentityBucket
			}
			dg := DirectoryGrants(DirectoryGrantsOptions{Bucket: idBucket})
			pub = append(pub, dg.Publish.Allow...)
		}

		protoBucket := opts.ProtocolBucket
		if protoBucket == "" {
			protoBucket = DefaultProtocolBucket
		}
		pr := ProtocolReaderGrants(ProtocolGrantsOptions{Bucket: protoBucket})
		pub = append(pub, pr.Publish.Allow...)
		sub = append(sub, "$KV."+protoBucket+".versions.*")
	}

	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

// ReactionGrantsOptions configures JetStream KV permissions for `ABREACT_<ns>`.
type ReactionGrantsOptions struct {
	Namespace string
	Write     *bool
	Inbox     string
}

// ReactionGrants returns least-privilege read or read/write KV grants for `ABREACT_<ns>`.
func ReactionGrants(opts ReactionGrantsOptions) PermissionSet {
	ns := opts.Namespace
	if ns == "" {
		ns = DefaultNamespace
	}
	bucket := "ABREACT_" + ns
	write := true
	if opts.Write != nil {
		write = *opts.Write
	}
	pub := []string{
		"$JS.API.STREAM.INFO.KV_" + bucket,
		"$JS.API.STREAM.MSG.GET.KV_" + bucket,
		"$JS.API.DIRECT.GET.KV_" + bucket + ".>",
	}
	if write {
		pub = append(pub, "$KV."+bucket+".>")
	}
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX"
	}
	return PermissionSet{
		Publish:   AllowList{Allow: pub},
		Subscribe: AllowList{Allow: []string{inbox + ".>", "$KV." + bucket + ".>"}},
	}
}

// SupervisorGrantsOptions configures least-privilege JetStream KV, Object Store, stream,
// and Control Bus RPC grants for the language-agnostic ExtensionSupervisor (`ABEXT_*`).
type SupervisorGrantsOptions struct {
	Namespace  string
	Namespaces []string
	Write      *bool
	Inbox      string
}

// SupervisorGrants returns least-privilege read/write (supervisor worker) or read-only
// (UI/operator observer) NATS subject allowlists covering all 6 `ABEXT_*` supervisor buckets,
// the `ABUS_<ns>` backbone stream, and Control Bus RPCs (`<ns>.ext.ctrl.*.*` when write=true;
// read-only `<ns>.ext.ctrl.*.health` and `<ns>.ext.ctrl.*.logs` when write=false).
func SupervisorGrants(opts SupervisorGrantsOptions) PermissionSet {
	nsList := resolveNSList(opts.Namespace, opts.Namespaces)
	write := true
	if opts.Write != nil {
		write = *opts.Write
	}
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX.supervisor"
	}
	pub := []string{}
	sub := []string{inbox + ".>"}

	for _, ns := range nsList {
		b, err := ExtensionPackageBuckets(ns)
		if err != nil {
			continue
		}
		pub = append(pub,
			"$JS.API.STREAM.INFO.ABUS_"+ns,
			"$JS.API.STREAM.MSG.GET.ABUS_"+ns,
		)
		if write {
			pub = append(pub, ns+".ext.ctrl.*.*")
		} else {
			pub = append(pub,
				ns+".ext.ctrl.*.health",
				ns+".ext.ctrl.*.logs",
			)
		}
		sub = append(sub, ns+".events")

		kvBuckets := []string{b.Registry, b.State, b.Leases, b.Checkpoint, b.DLQ}
		for _, kb := range kvBuckets {
			pub = append(pub,
				"$JS.API.STREAM.INFO.KV_"+kb,
				"$JS.API.STREAM.MSG.GET.KV_"+kb,
				"$JS.API.DIRECT.GET.KV_"+kb+".>",
			)
			if write {
				pub = append(pub, "$KV."+kb+".>")
			}
		}
		// Registry KV Watch requires ephemeral consumer create/delete + $KV.<Registry>.> subscribe.
		pub = append(pub,
			"$JS.API.CONSUMER.CREATE.KV_"+b.Registry+".>",
			"$JS.API.CONSUMER.DELETE.KV_"+b.Registry+".>",
		)
		sub = append(sub, "$KV."+b.Registry+".>")

		// Verified release tarball Object Store (`ABEXT_BLOBS_<ns>`).
		pub = append(pub,
			"$JS.API.STREAM.INFO.OBJ_"+b.Blobs,
			"$JS.API.STREAM.MSG.GET.OBJ_"+b.Blobs,
			"$JS.API.DIRECT.GET.OBJ_"+b.Blobs+".>",
			"$JS.API.CONSUMER.CREATE.OBJ_"+b.Blobs+".>",
			"$JS.API.CONSUMER.DELETE.OBJ_"+b.Blobs+".>",
		)
		if write {
			pub = append(pub,
				"$O."+b.Blobs+".M.>",
				"$O."+b.Blobs+".C.>",
				"_INBOX.>",
			)
			sub = append(sub, ns+".ext.ctrl.*.*")
		}
	}

	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

// LiveGatewayGrantsOptions configures least-privilege JetStream KV permissions
// for the live gateway (`ABLIVE_PASSES_<ns>` and `ABLIVE_POS_<ns>`).
type LiveGatewayGrantsOptions struct {
	Namespace  string
	Namespaces []string
	Write      *bool
	Inbox      string
}

// LiveGatewayGrants returns least-privilege JetStream KV grants scoped strictly
// to `ABLIVE_PASSES_<ns>` and `ABLIVE_POS_<ns>`.
func LiveGatewayGrants(opts LiveGatewayGrantsOptions) PermissionSet {
	nsList := resolveNSList(opts.Namespace, opts.Namespaces)
	write := true
	if opts.Write != nil {
		write = *opts.Write
	}
	inbox := opts.Inbox
	if inbox == "" {
		inbox = "_INBOX.live"
	}
	pub := []string{}
	sub := []string{inbox + ".>"}

	for _, ns := range nsList {
		b, err := LiveBuckets(ns)
		if err != nil {
			continue
		}
		for _, kb := range []string{b.Passes, b.Positions} {
			pub = append(pub,
				"$JS.API.STREAM.INFO.KV_"+kb,
				"$JS.API.STREAM.MSG.GET.KV_"+kb,
				"$JS.API.DIRECT.GET.KV_"+kb+".>",
			)
			if write {
				pub = append(pub, "$KV."+kb+".>")
			}
		}
		// Passes KV KeyWatcher requires ephemeral consumer create/delete + $KV.<Passes>.> subscribe.
		pub = append(pub,
			"$JS.API.CONSUMER.CREATE.KV_"+b.Passes+".>",
			"$JS.API.CONSUMER.DELETE.KV_"+b.Passes+".>",
		)
		sub = append(sub, "$KV."+b.Passes+".>")
	}

	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

// MergeGrants combines multiple PermissionSets in order while preserving uniqueness.
func MergeGrants(sets ...PermissionSet) PermissionSet {
	var pub, sub []string
	for _, s := range sets {
		pub = append(pub, s.Publish.Allow...)
		sub = append(sub, s.Subscribe.Allow...)
	}
	return PermissionSet{
		Publish:   AllowList{Allow: dedupeStrings(pub)},
		Subscribe: AllowList{Allow: dedupeStrings(sub)},
	}
}

func resolveNSList(single string, many []string) []string {
	if len(many) > 0 {
		return many
	}
	if single != "" {
		return []string{single}
	}
	return []string{DefaultNamespace}
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" {
			continue
		}
		if _, ok := seen[s]; !ok {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	return out
}
