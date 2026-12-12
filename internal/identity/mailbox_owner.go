package identity

import "github.com/ryanhelms/agent-bus/internal/errors"

// An operator's handle belongs to the human session only. An attributed agent
// can still share a mailbox with other agents under the configured policy.
type mailboxActor struct {
	kind   string
	handle string
}

func actorForMailbox(kind string, operator *OperatorInfo) mailboxActor {
	switch kind {
	case "", ActorKindAgent:
		return mailboxActor{kind: ActorKindAgent}
	case ActorKindOperator:
		if operator != nil && OperatorHandleRe.MatchString(operator.Handle) {
			return mailboxActor{kind: ActorKindOperator, handle: operator.Handle}
		}
	}
	return mailboxActor{}
}

// Keep offline and viewing members in this ownership check. Changing presence
// or allowing a lease to expire cannot transfer a human's pending alerts.
type mailboxOwners map[string]mailboxActor

func verifiedMailboxOwners(rows map[string]*DirRow) mailboxOwners {
	owners := make(mailboxOwners)
	for key, row := range rows {
		if key != row.Data.ID {
			continue // rows are also indexed by address
		}
		actor := actorForMailbox(row.Data.ActorKind, row.Data.Operator)
		owners.include(row.Data.Mailbox, actor)
		if row.Data.Legacy && row.Cert.Principal != nil {
			owners.include(*row.Cert.Principal, actor)
		}
	}
	return owners
}

func (owners mailboxOwners) include(address string, actor mailboxActor) {
	if address == "" {
		return
	}
	if previous, ok := owners[address]; ok && previous != actor {
		actor = mailboxActor{} // incompatible historical owners
	}
	owners[address] = actor
}

func (owners mailboxOwners) allows(address string, actor mailboxActor) bool {
	owner, exists := owners[address]
	return actor.kind != "" && (!exists || owner == actor)
}

// Validate the final mailbox after policy resolution and after merging any
// existing shared join. A reused session token must keep its original owner.
func (owners mailboxOwners) check(s *Session, previous *DirRow, mailbox string, legacy bool) error {
	actor := actorForMailbox(s.ActorKind, s.Operator)
	if previous != nil && actor != actorForMailbox(previous.Data.ActorKind, previous.Data.Operator) {
		return errors.New("shared_forbidden", "this session belongs to another actor, use a distinct session")
	}
	if !owners.allows(mailbox, actor) || (legacy && !owners.allows(s.Principal, actor)) {
		return errors.New("shared_forbidden", "a human mailbox cannot be shared with an agent or another operator")
	}
	return nil
}
