package live

import (
	"bufio"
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

// journal gives each delivered message a position that stays the same across
// reconnects and never depends on how the store numbers its rows. It holds
// message IDs only, never message text.
type journal struct {
	mu    sync.Mutex
	file  *os.File
	last  uint64
	known map[string]uint64
}

func openJournal(root, passID string) (*journal, error) {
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
	j := &journal{file: file, known: make(map[string]uint64, len(entries))}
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

// position returns the message's number and records it on first sight.
func (j *journal) position(id string) (uint64, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if n, ok := j.known[id]; ok {
		return n, nil
	}
	e := journalEntry{Position: j.last + 1, ID: id}
	line, err := json.Marshal(e)
	if err != nil {
		return 0, err
	}
	if _, err := j.file.Write(append(line, '\n')); err != nil {
		return 0, err
	}
	// Record the number before the client can store it as a checkpoint.
	if err := j.file.Sync(); err != nil {
		return 0, err
	}
	j.last, j.known[id] = e.Position, e.Position
	return e.Position, nil
}

func (j *journal) delivered(id string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, ok := j.known[id]
	return ok
}

func (j *journal) latest() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.last
}

func (j *journal) close() error { return j.file.Close() }
