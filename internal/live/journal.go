package live

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

const (
	journalKeep    = 10_000
	journalCompact = 2 * journalKeep
)

type journalEntry struct {
	Position uint64 `json:"n"`
	ID       string `json:"id"`
}

// FileJournalOpener opens local JSONL PositionJournals under <root>/live/journal/.
type FileJournalOpener struct {
	root string
}

// NewFileJournalOpener returns a JournalOpener backed by local JSONL files.
func NewFileJournalOpener(root string) *FileJournalOpener {
	return &FileJournalOpener{root: root}
}

// OpenJournal opens the local JSONL PositionJournal for passID.
func (o *FileJournalOpener) OpenJournal(ctx context.Context, passID string) (PositionJournal, error) {
	return OpenFileJournal(o.root, passID)
}

// FileJournal gives each delivered message a position that stays the same across
// reconnects and never depends on how the store numbers its rows. It holds
// message IDs only, never message text, and group-commits batches with a single
// write + fsync before WS frames are emitted.
type FileJournal struct {
	mu     sync.Mutex
	file   *os.File
	syncFn func() error
	last   uint64
	known  map[string]uint64
}

// OpenFileJournal opens or recovers <root>/live/journal/<passID>.jsonl.
func OpenFileJournal(root, passID string) (*FileJournal, error) {
	path := filepath.Join(root, "live", "journal", passID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	entries, whole, err := readJournal(path)
	if err != nil {
		return nil, err
	}
	if len(entries) > journalCompact {
		entries, whole = entries[len(entries)-journalKeep:], false
	}
	if !whole {
		if err := rewriteJournal(path, entries); err != nil {
			return nil, err
		}
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	j := &FileJournal{
		file:   file,
		syncFn: file.Sync,
		known:  make(map[string]uint64, len(entries)),
	}
	for _, e := range entries {
		j.known[e.ID] = e.Position
		j.last = max(j.last, e.Position)
	}
	return j, nil
}

// readJournal reports whole as false when a crash left an unfinished last line.
func readJournal(path string) (entries []journalEntry, whole bool, err error) {
	raw, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	defer raw.Close()
	scan := bufio.NewScanner(raw)
	for scan.Scan() {
		var e journalEntry
		if json.Unmarshal(scan.Bytes(), &e) != nil || e.ID == "" || e.Position == 0 {
			return entries, false, nil
		}
		entries = append(entries, e)
	}
	return entries, true, scan.Err()
}

func rewriteJournal(path string, entries []journalEntry) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".journal-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	enc := json.NewEncoder(tmp)
	for _, e := range entries {
		if err := enc.Encode(e); err != nil {
			_ = tmp.Close()
			return err
		}
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// RecordBatch assigns monotonic positions to any unseen IDs in one write + single fsync.
func (j *FileJournal) RecordBatch(ctx context.Context, ids []string) (map[string]uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()

	result := make(map[string]uint64, len(ids))
	if len(ids) == 0 {
		return result, nil
	}

	var buf bytes.Buffer
	pending := make([]journalEntry, 0, len(ids))
	pendingPos := make(map[string]uint64, len(ids))
	nextLast := j.last

	for _, id := range ids {
		if pos, ok := j.known[id]; ok {
			result[id] = pos
			continue
		}
		if pos, ok := pendingPos[id]; ok {
			result[id] = pos
			continue
		}
		nextLast++
		entry := journalEntry{Position: nextLast, ID: id}
		line, err := json.Marshal(entry)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		pending = append(pending, entry)
		pendingPos[id] = nextLast
		result[id] = nextLast
	}

	if len(pending) > 0 {
		if _, err := j.file.Write(buf.Bytes()); err != nil {
			return nil, err
		}
		// Durable-before-emit: one fsync per batch before WS frames are sent.
		if err := j.syncFn(); err != nil {
			return nil, err
		}
		for _, entry := range pending {
			j.known[entry.ID] = entry.Position
		}
		j.last = nextLast
	}
	return result, nil
}

// Delivered reports whether id was previously recorded on this pass.
func (j *FileJournal) Delivered(id string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.known[id]
	return ok
}

// Latest returns the highest assigned position on this pass.
func (j *FileJournal) Latest() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.last
}

// Close closes the underlying journal file.
func (j *FileJournal) Close() error { return j.file.Close() }

// Backward-compatible package-internal helpers used by existing unit tests.
func openJournal(root, passID string) (*FileJournal, error) { return OpenFileJournal(root, passID) }

func (j *FileJournal) position(id string) (uint64, error) {
	pos, err := j.RecordBatch(context.Background(), []string{id})
	if err != nil {
		return 0, err
	}
	return pos[id], nil
}

func (j *FileJournal) delivered(id string) bool { return j.Delivered(id) }
func (j *FileJournal) latest() uint64           { return j.Latest() }
func (j *FileJournal) close() error             { return j.Close() }
