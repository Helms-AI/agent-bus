// Package adapters defines the Channel Adapter SPI and implements local filesystem,
// NATS JetStream, Slack Web API/Socket Mode, and in-memory fake transports.
package adapters

import (
	"context"

	"github.com/Helms-AI/agent-bus/internal/envelope"
)

// Capabilities declares feature support for an Adapter implementation.
type Capabilities struct {
	Send         bool `json:"send"`
	Receive      bool `json:"receive"`
	Threads      bool `json:"threads"`
	Attachments  bool `json:"attachments"`
	History      bool `json:"history"`
	Rooms        bool `json:"rooms"`
	PrivateRooms bool `json:"private_rooms"`
	Invite       bool `json:"invite"`
	Archive      bool `json:"archive"`
	Wake         bool `json:"wake"`
	MaxSize      int  `json:"max_size"`
}

// CredentialSpec describes a single credential required/used by an adapter.
type CredentialSpec struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"` // token | password | tls | other
	Env         string `json:"env,omitempty"`
	Required    bool   `json:"required"`
	Scope       string `json:"scope"` // shared | per-agent
	Description string `json:"description,omitempty"`
}

// InboundMessage is a normalized message retrieved from an adapter inbox/history.
type InboundMessage struct {
	Adapter  string             `json:"adapter"`
	Cursor   string             `json:"cursor"`
	Envelope *envelope.Envelope `json:"envelope"`
	Raw      map[string]any     `json:"raw,omitempty"`
	Kind     string             `json:"kind,omitempty"`
}

// SendOptions parameterizes Adapter.Send.
type SendOptions struct {
	Recipients []string
	System     bool
}

// SendReceipt is returned by Adapter.Send.
type SendReceipt struct {
	Adapter   string   `json:"adapter"`
	ID        string   `json:"id"`
	Ref       string   `json:"ref,omitempty"`
	Duplicate bool     `json:"duplicate"`
	Delivered []string `json:"delivered"`
}

// HistoryFilter parameterizes Adapter.History and Adapter.Subscribe.
type HistoryFilter struct {
	Address string
	Box     string // inbox | outbox
	Thread  string
	Room    *string
	Since   string
	Limit   int
	DryRun  bool
	OnError func(error) `json:"-"`
}

// Room describes an adapter room/channel record.
type Room struct {
	ID           string   `json:"id,omitempty"`
	Name         string   `json:"name"`
	Purpose      string   `json:"purpose"`
	Subject      *string  `json:"subject"`
	Private      bool     `json:"private"`
	Owner        string   `json:"owner"`
	State        string   `json:"state"`
	CreatedAt    string   `json:"created_at"`
	ArchivedAt   *string  `json:"archived_at"`
	Address      string   `json:"address,omitempty"`
	Refs         []string `json:"refs"`
	ReplayOnJoin int      `json:"replay_on_join,omitempty"`
}

// CreateRoomInput configures Adapter.CreateRoom.
type CreateRoomInput struct {
	Name         string   `json:"name"`
	Purpose      string   `json:"purpose"`
	Subject      *string  `json:"subject"`
	Private      bool     `json:"private"`
	Refs         []string `json:"refs"`
	ReplayOnJoin *int     `json:"replay_on_join,omitempty"`
}

// UpdateRoomInput configures Adapter.UpdateRoom.
type UpdateRoomInput struct {
	Name         string   `json:"name"`
	Purpose      *string  `json:"purpose,omitempty"`
	Subject      *string  `json:"subject,omitempty"`
	Refs         []string `json:"refs,omitempty"`
	ReplayOnJoin *int     `json:"replay_on_join,omitempty"`
}

// CreateRoomResult captures the room record and whether creation happened newly.
type CreateRoomResult struct {
	Room    Room `json:"room"`
	Created bool `json:"created"`
}

// IssuerProof records the issuing actor and their Ed25519 device key SHA-256 hex fingerprint
// on room invite records so join-time redemption can double-check issuer authority.
type IssuerProof struct {
	Actor       string `json:"actor"`
	DeviceKeyFP string `json:"device_key_fp"`
}

// RoomMember represents a participant or invitee in a room.
type RoomMember struct {
	Address         string       `json:"address"`
	Status          string       `json:"status"` // member | invited | left
	At              string       `json:"at,omitempty"`
	InvitedBy       *string      `json:"invited_by,omitempty"`
	IssuedBy        *IssuerProof `json:"issued_by,omitempty"`
	InviterWasAdmin bool         `json:"inviter_was_admin,omitempty"`
}

// InviteOutcome reports the result of inviting one address into a room.
type InviteOutcome struct {
	Address string `json:"address"`
	Status  string `json:"status"`
}

// IssueResult holds credentials and adapter config minted during enrollment.
type IssueResult struct {
	Credentials map[string]string `json:"credentials"`
	Config      map[string]any    `json:"config"`
}

// RevokeGuidance explains post-revocation cleanup steps for shared or per-agent creds.
type RevokeGuidance struct {
	Rotate []string `json:"rotate"`
	Notes  []string `json:"notes"`
}

// Adapter defines the unified Channel Adapter contract.
type Adapter interface {
	Name() string
	Type() string
	Agent() string
	Principal() string
	Capabilities() Capabilities

	Send(ctx context.Context, env *envelope.Envelope, opts SendOptions) (*SendReceipt, error)
	History(ctx context.Context, filter HistoryFilter) ([]InboundMessage, error)
	Subscribe(ctx context.Context, filter HistoryFilter, onMsg func(InboundMessage)) (func(), error)
	Health(ctx context.Context) (map[string]any, error)
	Close() error

	// Enrollment contract
	CredentialSpec() []CredentialSpec
	Issue(agent, role string, credLookup func(name string) string) (*IssueResult, error)
	OnEnroll(agent string, cfg map[string]any) (map[string]any, error)
	Revoke(agent string) (*RevokeGuidance, error)
}

// WakeSubscriber lets inbox readers own reconciliation and lease renewal.
// A wake is only a hint to read through the usual admission pipeline.
type WakeSubscriber interface {
	SubscribeWake(ctx context.Context, wake func()) (func(), error)
}

// SubscribeInboxWake prefers a lightweight signal where the transport
// supplies one, preserving the message subscription fallback elsewhere.
func SubscribeInboxWake(ctx context.Context, ad Adapter, filter HistoryFilter, wake func()) (func(), error) {
	if source, ok := ad.(WakeSubscriber); ok {
		return source.SubscribeWake(ctx, wake)
	}
	return ad.Subscribe(ctx, filter, func(InboundMessage) { wake() })
}

// RoomCapable is optionally implemented by adapters supporting room lifecycle & ACLs.
type RoomCapable interface {
	CreateRoom(ctx context.Context, in CreateRoomInput) (*CreateRoomResult, error)
	UpdateRoom(ctx context.Context, in UpdateRoomInput) (*Room, error)
	Invite(ctx context.Context, room string, addresses []string) ([]InviteOutcome, error)
	Join(ctx context.Context, room string) (*Room, error)
	Leave(ctx context.Context, room string) (*Room, error)
	ArchiveRoom(ctx context.Context, room string) (*Room, error)
	Members(ctx context.Context, room string) ([]RoomMember, error)
	VisibleRoom(ctx context.Context, room string) (*Room, error)
	ListRooms(ctx context.Context, stateFilter ...string) ([]Room, error)
}

const (
	// MaxRoomHistoryLimit is the hard upper bound on messages returned per room history page or join replay.
	MaxRoomHistoryLimit = 100
	// MaxRoomHistoryBytes is the hard cumulative serialized payload cap (1 MiB) per room history page or join replay.
	MaxRoomHistoryBytes = 1 << 20
	// DefaultPublicReplayOnJoin is the default pre-join replay ceiling on public rooms.
	DefaultPublicReplayOnJoin = 25
	// DefaultPrivateReplayOnJoin is the default pre-join replay ceiling on private rooms (explicit opt-in only).
	DefaultPrivateReplayOnJoin = 0
)

// HistoryRow pairs a canonical transport sequence/cursor with its Envelope.
type HistoryRow struct {
	Seq      uint64             `json:"seq"`
	Cursor   string             `json:"cursor"`
	Envelope *envelope.Envelope `json:"envelope"`
}

// RoomHistoryQuery specifies a bounded cursor query over a room's canonical log.
type RoomHistoryQuery struct {
	Room      string `json:"room"`
	BeforeSeq uint64 `json:"before_seq,omitempty"` // exclusive upper bound (backward pagination)
	AfterSeq  uint64 `json:"after_seq,omitempty"`  // exclusive lower bound (forward catch-up)
	Limit     int    `json:"limit,omitempty"`      // clamped to [1, MaxRoomHistoryLimit]
}

// RoomHistoryPage is one bounded, chronologically ordered page of room history.
type RoomHistoryPage struct {
	Room           string       `json:"room"`
	Rows           []HistoryRow `json:"rows"`
	NextBefore     uint64       `json:"next_before,omitempty"`
	NextAfter      uint64       `json:"next_after,omitempty"`
	HasMore        bool         `json:"has_more"`
	ArchivedBefore uint64       `json:"archived_before,omitempty"`
}

// JoinRoomOptions configures optional pre-join history replay.
type JoinRoomOptions struct {
	ReplayLast int `json:"replay_last,omitempty"`
}

// JoinRoomResult pairs the joined room record with any opt-in pre-join replayed messages.
type JoinRoomResult struct {
	Room     Room         `json:"room"`
	Replayed []HistoryRow `json:"replayed,omitempty"`
}

// RoomHistoryCapable is optionally implemented by adapters supporting bounded cursor room history
// and opt-in pre-join replay.
type RoomHistoryCapable interface {
	RoomHistory(ctx context.Context, q RoomHistoryQuery) (*RoomHistoryPage, error)
	JoinWithOptions(ctx context.Context, room string, opts JoinRoomOptions) (*JoinRoomResult, error)
}

// ArchivedRoomHistoryQuery specifies a bounded cursor query over an archived room's record via the authority.
type ArchivedRoomHistoryQuery struct {
	Room      string `json:"room"`
	Log       string `json:"log,omitempty"`
	BeforeSeq uint64 `json:"before_seq,omitempty"` // exclusive upper bound (backward pagination)
	AfterSeq  uint64 `json:"after_seq,omitempty"`  // exclusive lower bound (forward catch-up)
	Limit     int    `json:"limit,omitempty"`      // clamped to [1, MaxRoomHistoryLimit]
}

// ArchivedRoomHistoryCapable is optionally implemented by adapters supporting authority-gated
// read-only archived room history fetch without client-side storage credentials.
type ArchivedRoomHistoryCapable interface {
	ArchivedRoomHistory(ctx context.Context, q ArchivedRoomHistoryQuery) (*RoomHistoryPage, error)
}
