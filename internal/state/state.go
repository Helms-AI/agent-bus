// Package state implements durable mailbox state, WAL outboxes,
// atomic local mail logs, JetStream KV rows/states, and RecordSink claim-check queues.
package state

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/crypto"
	"github.com/ryanhelms/agent-bus/internal/errors"
)

// Revisit cursors advanced by a sessionless reader that treated the lack of
// a verifier as a permanent rejection. Only this legacy reason is provisional.
// The router must still admit each recovered envelope before exposing it.
const FloorEpoch = 3

const (
	legacyAttentionRejection = "invalid_attention"
	legacyAttentionHandled   = "rejected:" + legacyAttentionRejection
)

var (
	SafeKeyRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	RoomKeyRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,79}$`)
	AdaptKeyRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
)

// OutboxSubmitResult describes the outcome of an idempotent outbox submission.
type OutboxSubmitResult struct {
	Key          string                    `json:"key"`
	Reused       bool                      `json:"reused"`
	Envelope     map[string]any            `json:"envelope,omitempty"`
	Routes       []string                  `json:"routes"`
	Destinations map[string]map[string]any `json:"destinations"`
}

// Store defines the unified SPI implemented by FileState and KVState.
type Store interface {
	Floor(ctx context.Context, agent, adapter string) (string, error)
	SetFloor(ctx context.Context, agent, adapter, cursor string) error
	AdvanceFloor(ctx context.Context, agent, adapter, expected, next string) error
	Rejection(ctx context.Context, agent, adapter, cursor string, reason ...any) (any, error)
	IsDeferred(ctx context.Context, agent, id string) (bool, error)
	MarkDeferred(ctx context.Context, agent, id string) (bool, error)
	IsHandled(ctx context.Context, agent, id string) (bool, error)
	MarkHandled(ctx context.Context, agent, id, how string) (bool, error)
	HandledHow(ctx context.Context, agent, id string) (string, error)
	IsAnnounced(ctx context.Context, agent, id string) (bool, error)
	MarkAnnounced(ctx context.Context, agent, id string) (bool, error)
	ClaimAnnouncements(ctx context.Context, agent string, fn func() (any, error)) (any, error)
	IsTimedOut(ctx context.Context, agent, id string) (bool, error)
	MarkTimedOut(ctx context.Context, agent, id string) (bool, error)
	IsReceipted(ctx context.Context, agent, id string) (bool, error)
	MarkReceipted(ctx context.Context, agent, id string) (bool, error)
	Once(ctx context.Context, key string) (bool, error)
	QueueAck(ctx context.Context, agent, id string, record map[string]any) (bool, error)
	PendingAcks(ctx context.Context, agent string) ([]map[string]any, error)
	RemoveAck(ctx context.Context, agent, id string) error
	IsPaused(ctx context.Context, adapter string) (bool, error)
	SetPaused(ctx context.Context, adapter string, paused bool, reason ...string) error
	PausedList(ctx context.Context) (map[string]string, error)
	GetRoom(ctx context.Context, name string) (map[string]any, error)
	PutRoom(ctx context.Context, room map[string]any) error
	MergeRoom(ctx context.Context, name string, patch map[string]any) (map[string]any, error)
	DeleteRoom(ctx context.Context, name string) error
	ListRooms(ctx context.Context, stateFilter ...string) ([]map[string]any, error)
	TouchRoom(ctx context.Context, name string, isoTS ...string) error
	LastActivity(ctx context.Context, name string) (string, error)
	HasEnrollPending(ctx context.Context, agent string) (bool, error)
	SetEnrollPending(ctx context.Context, agent string, pending bool) error
	Outbox(agent string) OutboxStore
	Health(ctx context.Context) (map[string]any, error)
	Close() error
}

// OutboxStore provides idempotent submission journals per agent.
type OutboxStore interface {
	Submit(ctx context.Context, key string, input any, envelope map[string]any, routes []string, sendFn func(route string, rec map[string]any) (map[string]any, error)) (map[string]any, error)
	Get(ctx context.Context, key string) (map[string]any, error)
	List(ctx context.Context) ([]map[string]any, error)
}

func validateSafeSegment(kind, val string, re *regexp.Regexp) error {
	if val == "" || !re.MatchString(val) {
		show := val
		if len(show) > 40 {
			show = show[:40]
		}
		return errors.New("bad_key", fmt.Sprintf("bad %s: %s", kind, show))
	}
	return nil
}

// FileState stores agent-bus per-agent cursors, deduplication markers, rooms, pauses, and outboxes in POSIX private files.
type FileState struct {
	root string
	now  func() time.Time
	mu   sync.Mutex
}

// NewFileState initializes FileState under root (typically `<config.root>/state`).
func NewFileState(root string, nowFn ...func() time.Time) *FileState {
	fn := time.Now
	if len(nowFn) > 0 && nowFn[0] != nil {
		fn = nowFn[0]
	}
	return &FileState{root: root, now: fn}
}

func (s *FileState) Root() string { return s.root }

func (s *FileState) nowISO() string {
	return s.now().UTC().Format("2006-01-02T15:04:05.000Z")
}

func (s *FileState) writeAtomicPrivate(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", p, time.Now().UnixNano())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(p, 0o600)
	return nil
}

func (s *FileState) createExclusiveJSON(p string, v any) (bool, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return false, err
	}
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return false, nil
		}
		return false, err
	}
	_, wErr := f.Write(raw)
	cErr := f.Close()
	if wErr != nil {
		_ = os.Remove(p)
		return false, wErr
	}
	return cErr == nil, cErr
}

func (s *FileState) Floor(_ context.Context, agent, adapter string) (string, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return "", err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return "", err
	}
	p := filepath.Join(s.root, "floors", adapter, agent)
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\r\n"), "\n")
	if len(lines) >= 2 && lines[1] != fmt.Sprintf("epoch=%d", FloorEpoch) {
		return "", nil
	}
	if len(lines) == 0 {
		return "", nil
	}
	return lines[0], nil
}

func (s *FileState) SetFloor(_ context.Context, agent, adapter, cursor string) error {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return err
	}
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return err
	}
	p := filepath.Join(s.root, "floors", adapter, agent)
	content := fmt.Sprintf("%s\nepoch=%d\n", cursor, FloorEpoch)
	return s.writeAtomicPrivate(p, []byte(content))
}

func (s *FileState) AdvanceFloor(ctx context.Context, agent, adapter, expected, next string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.Floor(ctx, agent, adapter)
	if err != nil {
		return err
	}
	if cur != "" && expected != "" && cur != expected {
		// Floor moved concurrently; compare string/numeric order cleanly.
		if compareCursors(cur, next) >= 0 {
			return nil
		}
	}
	if cur != "" && compareCursors(cur, next) >= 0 {
		return nil
	}
	return s.SetFloor(ctx, agent, adapter, next)
}

func compareCursors(a, b string) int {
	na, okA := parseCursorInt(a)
	nb, okB := parseCursorInt(b)
	if okA && okB {
		if na < nb {
			return -1
		}
		if na > nb {
			return 1
		}
		return 0
	}
	return strings.Compare(a, b)
}

func parseCursorInt(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	return v, err == nil
}

func (s *FileState) Rejection(_ context.Context, _ string, adapter, cursor string, reason ...any) (any, error) {
	if err := validateSafeSegment("adapter", adapter, AdaptKeyRe); err != nil {
		return nil, err
	}
	p := filepath.Join(s.root, "rejections", adapter, crypto.SHA256Hex([]byte(cursor))+".json")
	if len(reason) > 0 && reason[0] != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		if raw, err := os.ReadFile(p); err == nil {
			var existing any
			if json.Unmarshal(raw, &existing) == nil {
				return existing, nil
			}
		}
		raw, _ := json.Marshal(reason[0])
		_ = s.writeAtomicPrivate(p, raw)
		return reason[0], nil
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	if out == legacyAttentionRejection {
		return nil, nil
	}
	return out, nil
}

func (s *FileState) HandledHow(_ context.Context, agent, id string) (string, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return "", err
	}
	if err := validateSafeSegment("id", id, SafeKeyRe); err != nil {
		return "", err
	}
	how, err := readHandled(filepath.Join(s.root, "handled", agent, id))
	if err == nil && how == legacyAttentionHandled {
		return readHandled(filepath.Join(s.root, "handled-rechecked", agent, id))
	}
	return how, err
}

func readHandled(p string) (string, error) {
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	var doc struct {
		How string `json:"how"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "handled", nil
	}
	return doc.How, nil
}

func (s *FileState) IsHandled(ctx context.Context, agent, id string) (bool, error) {
	how, err := s.HandledHow(ctx, agent, id)
	return how != "", err
}

func (s *FileState) MarkHandled(_ context.Context, agent, id, how string) (bool, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return false, err
	}
	if err := validateSafeSegment("id", id, SafeKeyRe); err != nil {
		return false, err
	}
	if how == "" {
		how = "ack"
	}
	p := filepath.Join(s.root, "handled", agent, id)
	entry := map[string]string{"at": s.nowISO(), "how": how}
	if created, err := s.createExclusiveJSON(p, entry); err != nil || created {
		return created, err
	}
	// A second exclusive marker preserves first-writer-wins across processes
	// without ever deleting or overwriting a previous disposition.
	if prior, err := readHandled(p); err != nil || prior != legacyAttentionHandled {
		return false, err
	}
	return s.createExclusiveJSON(filepath.Join(s.root, "handled-rechecked", agent, id), entry)
}

func (s *FileState) boolMarkerPath(kind, agent, id string) (string, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return "", err
	}
	if err := validateSafeSegment("id", id, SafeKeyRe); err != nil {
		return "", err
	}
	return filepath.Join(s.root, kind, agent, id), nil
}

// Deferred markers never advance the contiguous read floor. A terminal handled
// record always takes precedence when the mailbox is projected.
func (s *FileState) IsDeferred(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("deferred", agent, id)
	if err != nil {
		return false, err
	}
	_, err = os.Stat(p)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

func (s *FileState) MarkDeferred(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("deferred", agent, id)
	if err != nil {
		return false, err
	}
	return s.createExclusiveJSON(p, s.nowISO())
}

func (s *FileState) IsAnnounced(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("announced", agent, id)
	if err != nil {
		return false, err
	}
	_, errStat := os.Stat(p)
	return errStat == nil, nil
}

func (s *FileState) MarkAnnounced(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("announced", agent, id)
	if err != nil {
		return false, err
	}
	return s.createExclusiveJSON(p, s.nowISO())
}

func (s *FileState) ClaimAnnouncements(_ context.Context, agent string, fn func() (any, error)) (any, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn()
}

func (s *FileState) IsTimedOut(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("timeouts", agent, id)
	if err != nil {
		return false, err
	}
	_, errStat := os.Stat(p)
	return errStat == nil, nil
}

func (s *FileState) MarkTimedOut(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("timeouts", agent, id)
	if err != nil {
		return false, err
	}
	return s.createExclusiveJSON(p, s.nowISO())
}

func (s *FileState) IsReceipted(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("receipts", agent, id)
	if err != nil {
		return false, err
	}
	_, errStat := os.Stat(p)
	return errStat == nil, nil
}

func (s *FileState) MarkReceipted(_ context.Context, agent, id string) (bool, error) {
	p, err := s.boolMarkerPath("receipts", agent, id)
	if err != nil {
		return false, err
	}
	return s.createExclusiveJSON(p, s.nowISO())
}

func (s *FileState) Once(_ context.Context, key string) (bool, error) {
	p := filepath.Join(s.root, "notices", crypto.SHA256Hex([]byte(key)))
	return s.createExclusiveJSON(p, s.nowISO())
}

// Match the Node layout. Only the owning endpoint can flush or retire its
// pending ACK. Never infer a sender by scanning unrelated agent directories.
func (s *FileState) ackDirectory(agent string) (string, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return "", err
	}
	return filepath.Join(s.root, "acks", agent), nil
}

func (s *FileState) QueueAck(_ context.Context, agent string, id string, record map[string]any) (bool, error) {
	dir, err := s.ackDirectory(agent)
	if err != nil {
		return false, err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	return publishIntent(filepath.Join(dir, crypto.SHA256Hex([]byte(id))+".json"), raw)
}

func (s *FileState) PendingAcks(_ context.Context, agent string) ([]map[string]any, error) {
	dir, err := s.ackDirectory(agent)
	if err != nil {
		return nil, err
	}
	files, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	out := make([]map[string]any, 0, len(files))
	for _, f := range files {
		if !f.Type().IsRegular() || !strings.HasSuffix(f.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
		if os.IsNotExist(err) {
			continue // another consumer just retired the same intent
		}
		if err != nil {
			return nil, err
		}
		var rec map[string]any
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, err
		}
		if owner, ok := rec["from"].(string); ok && owner != agent {
			continue
		}
		if agent == "default" && rec["from"] == nil {
			// Older Go releases stored records from every agent here. There
			// is no trustworthy owner on those records.
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *FileState) RemoveAck(_ context.Context, agent string, id string) error {
	dir, err := s.ackDirectory(agent)
	if err != nil {
		return err
	}
	err = os.Remove(filepath.Join(dir, crypto.SHA256Hex([]byte(id))+".json"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

func (s *FileState) IsPaused(ctx context.Context, adapter string) (bool, error) {
	if adapter != "" && adapter != "ALL" {
		if allPaused, _ := s.IsPaused(ctx, "ALL"); allPaused {
			return true, nil
		}
	}
	name := adapter
	if name == "" || name == "ALL" {
		name = "ALL"
	} else if err := validateSafeSegment("adapter", name, AdaptKeyRe); err != nil {
		return false, err
	}
	_, err := os.Stat(filepath.Join(s.root, "paused", name))
	return err == nil, nil
}

// PauseInfo describes structured metadata for a paused adapter or global ALL kill switch.
type PauseInfo struct {
	PausedAt string `json:"paused_at,omitempty"`
	Reason   string `json:"reason,omitempty"`
	PausedBy string `json:"paused_by,omitempty"`
}

// EncodePauseRecord encodes pause metadata as a compact JSON object while remaining readable by PausedList.
func EncodePauseRecord(pausedAt, reason, pausedBy string) string {
	rec := PauseInfo{
		PausedAt: strings.TrimSpace(pausedAt),
		Reason:   strings.TrimSpace(reason),
		PausedBy: strings.TrimSpace(pausedBy),
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return pausedAt
	}
	return string(b)
}

// ParsePauseRecord decodes structured JSON pause metadata or legacy plain timestamp/reason strings.
func ParsePauseRecord(raw string) PauseInfo {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PauseInfo{}
	}
	if strings.HasPrefix(s, "{") {
		var info PauseInfo
		if err := json.Unmarshal([]byte(s), &info); err == nil {
			return info
		}
	}
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return PauseInfo{PausedAt: s}
	}
	if _, err := time.Parse(time.RFC3339, s); err == nil {
		return PauseInfo{PausedAt: s}
	}
	return PauseInfo{Reason: s}
}

// PausedDetails returns structured pause records keyed by adapter name (or "ALL").
func PausedDetails(ctx context.Context, st Store) map[string]PauseInfo {
	out := map[string]PauseInfo{}
	if st == nil {
		return out
	}
	raw, err := st.PausedList(ctx)
	if err != nil {
		return out
	}
	for k, v := range raw {
		out[k] = ParsePauseRecord(v)
	}
	return out
}

func (s *FileState) SetPaused(_ context.Context, adapter string, paused bool, reason ...string) error {
	name := adapter
	if name == "" || name == "ALL" {
		name = "ALL"
	} else if err := validateSafeSegment("adapter", name, AdaptKeyRe); err != nil {
		return err
	}
	p := filepath.Join(s.root, "paused", name)
	if !paused {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	var r, by string
	if len(reason) > 0 {
		r = reason[0]
	}
	if len(reason) > 1 {
		by = reason[1]
	}
	return s.writeAtomicPrivate(p, []byte(EncodePauseRecord(s.nowISO(), r, by)))
}

func (s *FileState) PausedList(_ context.Context) (map[string]string, error) {
	dir := filepath.Join(s.root, "paused")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		return nil, err
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			raw, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			out[e.Name()] = string(raw)
		}
	}
	return out, nil
}

func (s *FileState) GetRoom(_ context.Context, name string) (map[string]any, error) {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return nil, err
	}
	p := filepath.Join(s.root, "rooms", name+".json")
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (s *FileState) PutRoom(_ context.Context, room map[string]any) error {
	name, _ := room["name"].(string)
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	cp := make(map[string]any, len(room))
	for k, v := range room {
		cp[k] = v
	}
	if _, ok := cp["refs"]; !ok {
		cp["refs"] = []any{}
	}
	if _, ok := cp["adapters"]; !ok {
		cp["adapters"] = map[string]any{}
	}
	raw, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return s.writeAtomicPrivate(filepath.Join(s.root, "rooms", name+".json"), raw)
}

func (s *FileState) MergeRoom(ctx context.Context, name string, patch map[string]any) (map[string]any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, err := s.GetRoom(ctx, name)
	if err != nil {
		return nil, err
	}
	if cur == nil {
		cur = map[string]any{"name": name, "refs": []any{}, "adapters": map[string]any{}}
	}
	merged := canonical.DeepMerge(cur, patch).(map[string]any)
	merged["name"] = name
	if err := s.PutRoom(ctx, merged); err != nil {
		return nil, err
	}
	return merged, nil
}

func (s *FileState) DeleteRoom(_ context.Context, name string) error {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := filepath.Join(s.root, "rooms", name+".json")
	if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

func (s *FileState) ListRooms(ctx context.Context, stateFilter ...string) ([]map[string]any, error) {
	dir := filepath.Join(s.root, "rooms")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	wantState := ""
	if len(stateFilter) > 0 {
		wantState = stateFilter[0]
	}
	var out []map[string]any
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		rm, err := s.GetRoom(ctx, name)
		if err != nil || rm == nil {
			continue
		}
		if wantState != "" && rm["state"] != wantState {
			continue
		}
		out = append(out, rm)
	}
	sort.Slice(out, func(i, j int) bool {
		return fmt.Sprint(out[i]["name"]) < fmt.Sprint(out[j]["name"])
	})
	return out, nil
}

func (s *FileState) TouchRoom(_ context.Context, name string, isoTS ...string) error {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return err
	}
	ts := s.nowISO()
	if len(isoTS) > 0 && isoTS[0] != "" {
		ts = isoTS[0]
	}
	return s.writeAtomicPrivate(filepath.Join(s.root, "activity", name), []byte(ts))
}

func (s *FileState) LastActivity(_ context.Context, name string) (string, error) {
	if err := validateSafeSegment("room name", name, RoomKeyRe); err != nil {
		return "", err
	}
	raw, err := os.ReadFile(filepath.Join(s.root, "activity", name))
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(string(raw)), nil
}

func (s *FileState) HasEnrollPending(_ context.Context, agent string) (bool, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return false, err
	}
	_, err := os.Stat(filepath.Join(s.root, "enroll-pending", agent))
	return err == nil, nil
}

func (s *FileState) SetEnrollPending(_ context.Context, agent string, pending bool) error {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return err
	}
	p := filepath.Join(s.root, "enroll-pending", agent)
	if !pending {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	return s.writeAtomicPrivate(p, []byte(s.nowISO()))
}

func (s *FileState) Outbox(agent string) OutboxStore {
	return &FileOutbox{state: s, agent: agent}
}

func (s *FileState) Health(_ context.Context) (map[string]any, error) {
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}, err
	}
	return map[string]any{"ok": true, "type": "filesystem", "root": s.root}, nil
}

func (s *FileState) Close() error { return nil }

// FileOutbox persists idempotent submission journals on disk.
type FileOutbox struct {
	state *FileState
	agent string
	mu    sync.Mutex
}

func (o *FileOutbox) dir() string {
	return filepath.Join(o.state.root, "submissions", o.agent)
}

func (o *FileOutbox) fileForKey(key string) (string, error) {
	if err := validateSafeSegment("submission ID", key, SafeKeyRe); err != nil {
		return "", errors.New("bad_submission", "submission ID must be a valid 1-128 character ID")
	}
	return filepath.Join(o.dir(), crypto.SHA256Hex([]byte(key))+".json"), nil
}

func (o *FileOutbox) Get(_ context.Context, key string) (map[string]any, error) {
	p, err := o.fileForKey(key)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func (o *FileOutbox) List(_ context.Context) ([]map[string]any, error) {
	entries, err := os.ReadDir(o.dir())
	if err != nil {
		if os.IsNotExist(err) {
			return []map[string]any{}, nil
		}
		return nil, err
	}
	var out []map[string]any
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(o.dir(), e.Name()))
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(raw, &m) == nil {
			out = append(out, m)
		}
	}
	return out, nil
}

// publishIntent claims an immutable intent across separate SPI workers.
// A process-local mutex alone cannot protect overlapping IPC and exec retries.
func publishIntent(path string, raw []byte) (bool, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	tmp, err := os.CreateTemp(dir, ".submission-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(raw); err == nil {
		err = tmp.Sync()
	}
	closeErr := tmp.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err := os.Link(tmp.Name(), path); err == nil {
		return true, nil
	} else if os.IsExist(err) {
		return false, nil
	}

	// Some removable filesystems disallow hard links. Use an exclusive
	// create there. Readers fail closed on an incomplete journal.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if os.IsExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	closeErr = f.Close()
	if err != nil {
		return false, err
	}
	return closeErr == nil, closeErr
}

func (o *FileOutbox) Submit(ctx context.Context, key string, input any, envelope map[string]any, routes []string, sendFn func(route string, rec map[string]any) (map[string]any, error)) (map[string]any, error) {
	p, err := o.fileForKey(key)
	if err != nil {
		return nil, err
	}
	if err := validateSafeSegment("agent", o.agent, SafeKeyRe); err != nil {
		return nil, err
	}
	canonIn, err := canonical.Bytes(input, false)
	if err != nil {
		return nil, err
	}
	sig := crypto.SHA256Hex(canonIn)

	o.mu.Lock()
	defer o.mu.Unlock()

	rec, err := o.Get(ctx, key)
	if err != nil {
		return nil, err
	}
	if rec == nil {
		dests := map[string]any{}
		routeCopy := make([]any, len(routes))
		for i, r := range routes {
			routeCopy[i] = r
		}
		rec = map[string]any{
			"key":          key,
			"signature":    sig,
			"input":        input,
			"envelope":     envelope,
			"routes":       routeCopy,
			"destinations": dests,
		}
		raw, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return nil, err
		}
		won, err := publishIntent(p, raw)
		if err != nil {
			return nil, err
		}
		if !won {
			rec, err = o.Get(ctx, key)
			if err != nil {
				return nil, err
			}
		}
	}
	if recSig, _ := rec["signature"].(string); recSig != sig {
		return nil, errors.New("submission_conflict", "this submission ID already identifies a different message")
	}

	dests, _ := rec["destinations"].(map[string]any)
	if dests == nil {
		dests = map[string]any{}
		rec["destinations"] = dests
	}

	for _, r := range routes {
		if d, ok := dests[r].(map[string]any); ok {
			if okVal, _ := d["ok"].(bool); okVal {
				continue
			}
		}
		if sendFn != nil {
			res, err := sendFn(r, rec)
			if err != nil {
				dests[r] = map[string]any{"ok": false, "error": err.Error()}
			} else if res != nil {
				dests[r] = res
			} else {
				dests[r] = map[string]any{"ok": true}
			}
			raw, encodeErr := json.MarshalIndent(rec, "", "  ")
			if encodeErr != nil {
				return rec, encodeErr
			}
			if writeErr := o.state.writeAtomicPrivate(p, raw); writeErr != nil {
				return rec, writeErr
			}
			if err != nil {
				return rec, err
			}
		}
	}
	return rec, nil
}
