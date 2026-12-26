package live

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PassEpoch is a monotonic per-pass generation counter incremented on Renew.
// Legacy pass files without an epoch field unmarshal with Epoch 0.
type PassEpoch uint64

// RevocationEvent notifies a gateway that a pass has been revoked, renewed, or expired.
type RevocationEvent struct {
	PassID string
	Epoch  PassEpoch
	Reason string // "revoked" | "renewed" | "expired"
}

// PassRepository is the storage and reactive observation strategy for live passes.
type PassRepository interface {
	Create(ctx context.Context, req PassRequest) (Pass, string, error)
	Renew(ctx context.Context, id string, lifetime time.Duration) (Pass, string, error)
	Revoke(ctx context.Context, id string) error
	List(ctx context.Context) ([]Pass, error)
	Verify(ctx context.Context, secret string) (Pass, PassEpoch, error)
	Watch(ctx context.Context) (<-chan RevocationEvent, error)
}

// PositionJournal persists monotonic per-pass message positions before WS delivery.
type PositionJournal interface {
	RecordBatch(ctx context.Context, ids []string) (map[string]uint64, error)
	Delivered(id string) bool
	Latest() uint64
	Close() error
}

// JournalOpener opens a PositionJournal for one pass ID.
type JournalOpener interface {
	OpenJournal(ctx context.Context, passID string) (PositionJournal, error)
}

// MigrateResult summarizes a local-to-NATS live store migration.
type MigrateResult struct {
	Target           string `json:"target"`
	PassesMigrated   int    `json:"passes_migrated"`
	PassesSkipped    int    `json:"passes_skipped"`
	JournalsMigrated int    `json:"journals_migrated"`
	JournalsSkipped  int    `json:"journals_skipped"`
}

// MigrateLocalToKV copies existing local pass files (<root>/live/passes/*.json)
// and position journals (<root>/live/journal/*.jsonl) into NATS KV buckets idempotently.
// Existing pass secrets keep working because the stored SHA-256 digest and epoch are preserved.
func MigrateLocalToKV(ctx context.Context, root string, passes *KVPassStore, journals *KVJournalOpener) (MigrateResult, error) {
	res := MigrateResult{Target: "nats"}

	passDir := filepath.Join(root, "live", "passes")
	passEntries, err := os.ReadDir(passDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, err
	}
	for _, entry := range passEntries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !validPassID(id) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(passDir, entry.Name()))
		if err != nil {
			return res, err
		}
		var sp storedPass
		if err := json.Unmarshal(raw, &sp); err != nil || sp.ID != id || sp.Digest == "" {
			continue
		}
		created, err := passes.ImportStoredPass(ctx, sp)
		if err != nil {
			return res, err
		}
		if created {
			res.PassesMigrated++
		} else {
			res.PassesSkipped++
		}
	}

	journalDir := filepath.Join(root, "live", "journal")
	journalEntries, err := os.ReadDir(journalDir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return res, err
	}
	for _, entry := range journalEntries {
		passID, ok := strings.CutSuffix(entry.Name(), ".jsonl")
		if !ok || passID == "" {
			continue
		}
		rows, _, err := readJournal(filepath.Join(journalDir, entry.Name()))
		if err != nil {
			return res, err
		}
		if len(rows) > journalCompact {
			rows = rows[len(rows)-journalKeep:]
		}
		state := kvJournalState{Known: make(map[string]uint64, len(rows))}
		for _, r := range rows {
			state.Known[r.ID] = r.Position
			state.Last = max(state.Last, r.Position)
		}
		created, err := journals.ImportJournalState(ctx, passID, state)
		if err != nil {
			return res, err
		}
		if created {
			res.JournalsMigrated++
		} else {
			res.JournalsSkipped++
		}
	}

	return res, nil
}
