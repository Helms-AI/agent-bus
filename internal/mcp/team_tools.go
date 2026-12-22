package mcp

import (
	"context"

	"github.com/Helms-AI/agent-bus/internal/bus"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/router"
)

// URITeamActivity is the subscribable team activity snapshot (contract 1.4.0).
const URITeamActivity = "agent-bus://operator/team-activity"

type roomRosterInput struct {
	Room string `json:"room"`
}

type inviteCandidatesInput struct {
	Room  string `json:"room"`
	Query string `json:"query,omitempty"`
}

type setActivityInput struct {
	State     string `json:"state"`
	Label     string `json:"label,omitempty"`
	ActorKind string `json:"actor_kind,omitempty"`
}

// ActivityResult is the caller's own activity after identity_set_activity.
type ActivityResult struct {
	Address  string                `json:"address"`
	Activity identity.ActivityView `json:"activity"`
}

type messageOperatorInput struct {
	To           string `json:"to"`
	Marker       string `json:"marker"`
	Subject      string `json:"subject"`
	Body         string `json:"body,omitempty"`
	Needs        string `json:"needs,omitempty"`
	Thread       string `json:"thread,omitempty"`
	SubmissionID string `json:"submission_id,omitempty"`
}

// MessageOperatorResult is the send receipt for message_operator.
type MessageOperatorResult map[string]any

// busOpener opens a bus context for one tool call.
type busOpener func(context.Context, map[string]string, ...func(*bus.OpenOptions)) (*bus.Context, error)

func withBus[T any](ctx context.Context, open busOpener, env map[string]string, configure func(*bus.OpenOptions), run func(*bus.Context) (T, error)) (T, error) {
	var zero T
	var opts []func(*bus.OpenOptions)
	if configure != nil {
		opts = append(opts, configure)
	}
	bc, err := open(ctx, env, opts...)
	if err != nil {
		return zero, err
	}
	defer func() { _ = bc.Close() }()
	return run(bc)
}

func readTeamActivity(ctx context.Context, bc *bus.Context) (router.TeamActivity, error) {
	if bc.Identity == nil {
		return router.NewTeamActivity(identity.Team{})
	}
	team, err := bc.Identity.Team(ctx)
	if err != nil {
		return router.TeamActivity{}, err
	}
	return router.NewTeamActivity(team)
}

func teamActivityRevision(ctx context.Context, bc *bus.Context) (string, error) {
	snapshot, err := readTeamActivity(ctx, bc)
	return snapshot.Revision, err
}

func registerTeamTools(reg *ToolRegistry, openBus busOpener) {
	room := strProp("Room name.", map[string]any{"minLength": 1, "maxLength": 80})
	readOnly := map[string]any{"readOnlyHint": true, "openWorldHint": false}

	registerTypedTool(reg, ToolDef{
		Name:        "room_roster",
		Description: "List a visible room's members and invitees with kind, display name, verified owning operator (agents only, null when unknown, unverified or ambiguous) and activity. Ownership is display data and grants nothing.",
		InputSchema: objSchema(map[string]any{"room": room}, "room"),
		Annotations: readOnly,
	}, func(ctx context.Context, env map[string]string, in roomRosterInput) (router.Roster, error) {
		return withBus(ctx, openBus, env, nil, func(bc *bus.Context) (router.Roster, error) {
			return bc.Router.Rooms.Roster(ctx, in.Room)
		})
	})

	registerTypedTool(reg, ToolDef{
		Name:        "room_invite_candidates",
		Description: "List operators who have not joined a visible room, each with the agents they own, for invite autocomplete. The optional query matches operator or agent address, alias, name or handle. Listing grants nothing; invite with room_invite.",
		InputSchema: objSchema(map[string]any{
			"room":  room,
			"query": strProp("Optional case-insensitive text to match.", map[string]any{"minLength": 1, "maxLength": 64}),
		}, "room"),
		Annotations: readOnly,
	}, func(ctx context.Context, env map[string]string, in inviteCandidatesInput) (router.InviteCandidates, error) {
		return withBus(ctx, openBus, env, nil, func(bc *bus.Context) (router.InviteCandidates, error) {
			return bc.Router.Rooms.InviteCandidates(ctx, in.Room, in.Query)
		})
	})

	registerTypedTool(reg, ToolDef{
		Name:        "identity_set_activity",
		Description: "Report this session's own activity: active, typing, working (with an optional short label such as \"running tests\") or idle. Typing decays to idle after 30 seconds and working after 15 minutes unless reported again. Peers see offline when the lease expires.",
		InputSchema: objSchema(map[string]any{
			"state":      map[string]any{"type": "string", "enum": []string{"active", "typing", "working", "idle"}},
			"label":      strProp("Short label for the working state.", map[string]any{"minLength": 1, "maxLength": identity.MaxActivityLabelRunes * 4}),
			"actor_kind": map[string]any{"type": "string", "enum": []string{"agent", "operator"}},
		}, "state"),
		Annotations: map[string]any{"idempotentHint": true, "openWorldHint": false},
	}, func(ctx context.Context, env map[string]string, in setActivityInput) (ActivityResult, error) {
		configure := func(o *bus.OpenOptions) {
			o.ActorKind = in.ActorKind
			o.NeedProtocol = false
		}
		return withBus(ctx, openBus, env, configure, func(bc *bus.Context) (ActivityResult, error) {
			if bc.Identity == nil {
				return ActivityResult{}, buserr.New("no_agent", "no agent configured")
			}
			view, err := bc.Identity.SetActivity(ctx, in.State, in.Label)
			if err != nil {
				return ActivityResult{}, err
			}
			return ActivityResult{Address: bc.Identity.Mailbox, Activity: view}, nil
		})
	})

	registerTypedTool(reg, ToolDef{
		Name:        "message_operator",
		Description: "Send a direct message to a human operator by exact mailbox address. The target must be a verified operator. Delivery uses the same authorization as send; a room invite or shared membership grants nothing extra.",
		InputSchema: objSchema(map[string]any{
			"to":            strProp("Exact mailbox address of the operator.", map[string]any{"minLength": 1, "maxLength": 256}),
			"marker":        strProp("Uppercase message marker (e.g. QUESTION, PROGRESS)."),
			"subject":       strProp("Short ISO 24495-1 Plain English subject line."),
			"body":          strProp("Message body in ISO 24495-1:2023 Plain English."),
			"needs":         needsProp("Whether the sender requests ack, answer, or none."),
			"thread":        strProp("Optional explicit thread identifier."),
			"submission_id": strProp("Optional idempotency key reused across retries."),
		}, "to", "marker", "subject"),
		Annotations: map[string]any{"openWorldHint": false},
	}, func(ctx context.Context, env map[string]string, in messageOperatorInput) (MessageOperatorResult, error) {
		return withBus(ctx, openBus, env, nil, func(bc *bus.Context) (MessageOperatorResult, error) {
			if bc.Identity == nil {
				return nil, buserr.New("no_agent", "no agent configured")
			}
			team, err := bc.Identity.Team(ctx)
			if err != nil {
				return nil, err
			}
			member, ok := team.Member(in.To)
			if !ok || member.Kind != identity.ActorKindOperator || member.Address != in.To {
				return nil, buserr.New("unknown_recipient", "to is not the mailbox address of a verified operator")
			}
			res, err := bc.Send(ctx, bus.SendOptions{
				To: in.To, Marker: in.Marker, Subject: in.Subject, Body: in.Body,
				Needs: in.Needs, Thread: in.Thread, SubmissionID: in.SubmissionID,
			})
			if err != nil {
				return nil, err
			}
			if failed, _ := res["failed"].([]router.RouteFailure); len(failed) > 0 {
				return res, buserr.New("delivery_failed", "the operator message was not delivered on every route")
			}
			return res, nil
		})
	})
}
