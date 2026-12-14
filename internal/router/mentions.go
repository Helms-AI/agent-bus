package router

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

// All lookups use one verified directory snapshot intersected with the same
// membership snapshot as fan-out. A lease expiring does not delete a mailbox.
type mentionDirectory struct {
	byName     map[string][]string
	humans     map[string][]string
	mailboxes  map[string]bool // eligible mailbox addresses, for typed mentions
	supervisor string
}

func indexAddress(index map[string][]string, name, address string) {
	key := strings.ToLower(name)
	if key != "" && !slices.Contains(index[key], address) {
		index[key] = append(index[key], address)
	}
}

func (r *Router) mentionDirectory(ctx context.Context, recipients []string) (mentionDirectory, error) {
	d := mentionDirectory{byName: make(map[string][]string), humans: make(map[string][]string), mailboxes: make(map[string]bool)}
	if r.Identity == nil {
		return d, errors.New("identity", "mentions require a verified session")
	}
	sessions, err := r.Identity.VisibleSessions(ctx)
	if err != nil {
		return d, err
	}
	eligible := make(map[string]bool, len(recipients))
	for _, address := range recipients {
		eligible[address] = true
	}
	d.supervisor = r.Identity.SupervisingHandle()
	for _, s := range sessions {
		address := s.Mailbox
		if s.Legacy && s.Principal != nil && *s.Principal != "" {
			address = *s.Principal
		}
		if !eligible[address] || s.MixedOwners || s.Presence == identity.PresenceViewing || s.ViewingRoom != "" || s.NeedsName {
			continue
		}
		d.mailboxes[address] = true
		indexAddress(d.byName, address, address)
		indexAddress(d.byName, s.Address, address)
		if s.ActorKind == identity.ActorKindOperator {
			if s.Operator != nil {
				indexAddress(d.humans, s.Operator.Handle, address)
				indexAddress(d.byName, s.Operator.Handle, address)
			}
		} else {
			indexAddress(d.byName, s.Alias, address)
			if s.Principal != nil {
				indexAddress(d.byName, *s.Principal, address)
			}
		}
	}
	return d, nil
}

func (d mentionDirectory) resolve(raw string) (string, error) {
	name := strings.ToLower(strings.TrimPrefix(raw, "@"))
	if !envelope.AgentRe.MatchString(name) {
		return "", errors.New("usage", "invalid mention target")
	}
	matches := d.byName[name]
	switch name {
	case "all", "everyone", "here", "room", "channel":
		return "", errors.New("usage", "group mentions are not supported")
	case "operator":
		matches = d.humans[d.supervisor]
	}
	switch len(matches) {
	case 0:
		return "", errors.New("unknown_recipient", fmt.Sprintf("@%s does not identify an eligible room member", name))
	case 1:
		return matches[0], nil
	default:
		slices.Sort(matches)
		return "", errors.New("ambiguous_address", fmt.Sprintf("@%s is ambiguous, use a mailbox address: %s", name, strings.Join(matches, ", ")))
	}
}

// bindAddresses adds typed mentions. Each one must be the exact mailbox
// address of an eligible room member: no alias, handle or @operator lookup.
func (d mentionDirectory) bindAddresses(result envelope.Attention, addresses []string) (envelope.Attention, error) {
	for _, address := range addresses {
		if !d.mailboxes[address] {
			return result, errors.New("unknown_recipient", fmt.Sprintf("%s is not the mailbox address of an eligible room member", address))
		}
		if !slices.Contains(result.Mentions, address) {
			result.Mentions = append(result.Mentions, address)
			if len(result.Mentions) > envelope.MaxAttention {
				return result, errors.New("usage", fmt.Sprintf("mention at most %d mailboxes", envelope.MaxAttention))
			}
		}
	}
	slices.Sort(result.Mentions)
	return result, nil
}

func (d mentionDirectory) bind(names, responders []string) (envelope.Attention, error) {
	var result envelope.Attention
	for _, list := range []struct {
		names    []string
		expected bool
	}{{names, false}, {responders, true}} {
		for _, name := range list.names {
			address, err := d.resolve(name)
			if err != nil {
				return result, err
			}
			if !slices.Contains(result.Mentions, address) {
				result.Mentions = append(result.Mentions, address)
				if len(result.Mentions) > envelope.MaxAttention {
					return result, errors.New("usage", fmt.Sprintf("mention at most %d mailboxes", envelope.MaxAttention))
				}
			}
			if list.expected && !slices.Contains(result.Responders, address) {
				result.Responders = append(result.Responders, address)
			}
		}
	}
	slices.Sort(result.Mentions)
	slices.Sort(result.Responders)
	return result, nil
}

func (r *Router) prepareAttention(ctx context.Context, req SendRequest, e *envelope.Envelope, recipients []string, original *envelope.Envelope) error {
	if slices.ContainsFunc(req.Refs, envelope.IsAttentionRef) {
		return errors.New("bad_metadata", "reserved attention reference")
	}
	explicit := len(req.Mentions)+len(req.Responders)+len(req.MentionAddresses) > 0
	if !e.IsBroadcast() || req.System || req.Enroll || e.Marker == "TIMEOUT" || e.Marker == "ACK" {
		if explicit {
			return errors.New("usage", "mentions require a room post")
		}
		return nil
	}
	if len(req.Mentions) > envelope.MaxAttention || len(req.Responders) > envelope.MaxAttention ||
		len(req.MentionAddresses) > envelope.MaxAttention {
		return errors.New("usage", "too many mention targets")
	}
	names := append(mentionTokens(req.Body), req.Mentions...)
	if len(names) == 0 && !explicit {
		return nil
	}
	if len(req.Responders) > 0 {
		if req.Needs != "" && req.Needs != "answer" {
			return errors.New("usage", "responders require needs=answer")
		}
		e.Needs = "answer"
	} else if e.Needs != "none" {
		return errors.New("usage", "name the expected responders for a mentioned request")
	}
	var a envelope.Attention
	if original != nil {
		// The outbox compares caller intent below. Never rebind a previous
		// submission to a different mailbox after a rename or reconnect.
		a = envelope.AttentionFor(original)
	} else {
		d, err := r.mentionDirectory(ctx, recipients)
		if err != nil {
			return err
		}
		a, err = d.bind(names, req.Responders)
		if err != nil {
			return err
		}
		a, err = d.bindAddresses(a, req.MentionAddresses)
		if err != nil {
			return err
		}
	}
	if len(a.Mentions) > 0 {
		e.Refs = append(e.Refs, a.Reference())
	}
	_, err := envelope.ParseAttention(e)
	return err
}
