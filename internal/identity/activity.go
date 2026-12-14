package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/secrets"
)

// ActivityState is the closed set of participant activity states.
//
// A session reports active, typing, working or idle about itself. Readers
// derive offline from an expired lease. Nothing here reads message text.
type ActivityState string

const (
	ActivityActive  ActivityState = "active"
	ActivityTyping  ActivityState = "typing"
	ActivityWorking ActivityState = "working"
	ActivityIdle    ActivityState = "idle"
	ActivityOffline ActivityState = "offline"

	// ActivityTag domain-separates signed activity records from directory rows.
	ActivityTag = "agent-bus-activity-v1"
	// ActivityKeyPrefix keeps activity out of the signed session row. Older
	// readers list only "sessions." keys, so they never see these records.
	ActivityKeyPrefix = "activity."

	// MaxActivityLabelRunes bounds the short label a working session may show.
	MaxActivityLabelRunes = 48

	// TypingTTLMS and WorkingTTLMS make a silent session decay to idle.
	TypingTTLMS  = int64(30_000)
	WorkingTTLMS = int64(15 * 60_000)
)

// ActivitySource says whether a view came from a signed report or was derived.
type ActivitySource string

const (
	ActivityReported ActivitySource = "reported"
	ActivityDerived  ActivitySource = "derived"
)

// ActivityRecord is the signed body stored at activity.<session id>.
type ActivityRecord struct {
	Session string        `json:"session"`
	State   ActivityState `json:"state"`
	Label   string        `json:"label,omitempty"`
	Since   int64         `json:"since"`
	At      int64         `json:"at"`
}

// ActivityView is the public, typed activity of one participant.
type ActivityView struct {
	State  ActivityState  `json:"state"`
	Label  *string        `json:"label"`
	Since  *string        `json:"since"`
	Source ActivitySource `json:"source"`
}

// NormalizeActivityState validates a state a session may report about itself.
func NormalizeActivityState(raw string) (ActivityState, error) {
	switch ActivityState(strings.ToLower(strings.TrimSpace(raw))) {
	case ActivityActive:
		return ActivityActive, nil
	case ActivityTyping:
		return ActivityTyping, nil
	case ActivityWorking:
		return ActivityWorking, nil
	case ActivityIdle:
		return ActivityIdle, nil
	default:
		return "", errors.New("usage", fmt.Sprintf("invalid activity state %q (expected active, typing, working or idle)", raw))
	}
}

// NormalizeActivityLabel validates the optional working label.
func NormalizeActivityLabel(state ActivityState, raw string) (string, error) {
	label := strings.Join(strings.Fields(raw), " ")
	if label == "" {
		return "", nil
	}
	if state != ActivityWorking {
		return "", errors.New("usage", "only the working state takes a label")
	}
	if utf8.RuneCountInString(label) > MaxActivityLabelRunes {
		return "", errors.New("usage", fmt.Sprintf("activity label is longer than %d characters", MaxActivityLabelRunes))
	}
	for _, r := range label {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			return "", errors.New("usage", "activity label contains control characters")
		}
	}
	if len(secrets.Default.Scan(label)) > 0 {
		return "", errors.New("secret_detected", "activity label looks like it contains a secret")
	}
	return label, nil
}

// SetActivity signs and publishes this session's own activity. Since is kept
// while the state and label stay the same, so "idle for 12m" stays accurate.
func (s *Session) SetActivity(ctx context.Context, rawState, rawLabel string) (ActivityView, error) {
	if s == nil {
		return ActivityView{}, errors.New("no_agent", "no agent configured")
	}
	state, err := NormalizeActivityState(rawState)
	if err != nil {
		return ActivityView{}, err
	}
	label, err := NormalizeActivityLabel(state, rawLabel)
	if err != nil {
		return ActivityView{}, err
	}
	if s.existingOnly {
		return ActivityView{}, errors.New("read_only", "resume the session through an active client before reporting activity")
	}
	if s.dir == nil {
		return ActivityView{}, errors.New("directory_offline", "activity needs the session directory")
	}
	now := s.now()
	key := ActivityKeyPrefix + s.ID
	var written ActivityRecord
	_, err = s.dir.Change(ctx, key, func(cur map[string]any) (map[string]any, any, error) {
		record := ActivityRecord{Session: s.ID, State: state, Label: label, Since: now, At: now}
		if previous, ok := s.verifyActivity(cur); ok && previous.State == state && previous.Label == label {
			record.Since = previous.Since
		}
		sig, err := signTuple(s.sessionKey, []any{ActivityTag, record})
		if err != nil {
			return nil, nil, err
		}
		written = record
		return map[string]any{"data": record, "sig": sig}, nil, nil
	})
	if err != nil {
		return ActivityView{}, err
	}
	return ResolveActivity(true, &written, now), nil
}

func (s *Session) verifyActivity(raw map[string]any) (ActivityRecord, bool) {
	if raw == nil {
		return ActivityRecord{}, false
	}
	return verifyActivityRecord(raw, s.ID, s.cert.Session)
}

// verifyActivityRecord checks the record is signed by the session key named in
// that session's verified directory row. A record any other key signed, or one
// that names another session, is ignored.
func verifyActivityRecord(raw map[string]any, sessionID, sessionPub string) (ActivityRecord, bool) {
	b, err := json.Marshal(raw)
	if err != nil {
		return ActivityRecord{}, false
	}
	var signed struct {
		Data ActivityRecord `json:"data"`
		Sig  string         `json:"sig"`
	}
	if json.Unmarshal(b, &signed) != nil || signed.Data.Session != sessionID {
		return ActivityRecord{}, false
	}
	if _, err := NormalizeActivityState(string(signed.Data.State)); err != nil {
		return ActivityRecord{}, false
	}
	if _, err := NormalizeActivityLabel(signed.Data.State, signed.Data.Label); err != nil {
		return ActivityRecord{}, false
	}
	pub, err := parseSPKIB64(sessionPub)
	if err != nil {
		return ActivityRecord{}, false
	}
	if !crypto.VerifyTuple([]any{ActivityTag, signed.Data}, signed.Sig, pub) {
		return ActivityRecord{}, false
	}
	return signed.Data, true
}

// loadActivities reads every activity record and keeps those whose signature
// matches the verified session row they name.
func loadActivities(ctx context.Context, dir Directory, rows map[string]*DirRow) map[string]ActivityRecord {
	out := map[string]ActivityRecord{}
	raw, err := dir.List(ctx, ActivityKeyPrefix)
	if err != nil {
		return out // Activity is advisory. A failed read degrades to derived views.
	}
	for key, value := range raw {
		id := strings.TrimPrefix(key, ActivityKeyPrefix)
		row := rows[id]
		if row == nil || row.Data.ID != id {
			continue
		}
		if record, ok := verifyActivityRecord(value, id, row.Cert.Session); ok {
			out[id] = record
		}
	}
	return out
}

func isoMillis(ms int64) *string {
	if ms <= 0 {
		return nil
	}
	v := time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	return &v
}

// ResolveActivity turns a lease state and an optional signed record into the
// public view. Typing and working decay to idle when not refreshed in time.
func ResolveActivity(leaseActive bool, record *ActivityRecord, nowMS int64) ActivityView {
	if !leaseActive {
		view := ActivityView{State: ActivityOffline, Source: ActivityDerived}
		if record != nil {
			view.Since = isoMillis(record.At)
		}
		return view
	}
	if record == nil {
		return ActivityView{State: ActivityActive, Source: ActivityDerived}
	}
	ttl := int64(0)
	switch record.State {
	case ActivityTyping:
		ttl = TypingTTLMS
	case ActivityWorking:
		ttl = WorkingTTLMS
	}
	if ttl > 0 && nowMS-record.At > ttl {
		return ActivityView{State: ActivityIdle, Since: isoMillis(record.At), Source: ActivityDerived}
	}
	view := ActivityView{State: record.State, Since: isoMillis(record.Since), Source: ActivityReported}
	if record.Label != "" {
		label := record.Label
		view.Label = &label
	}
	return view
}
