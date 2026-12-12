package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CompactOptions parameterizes retention compaction over a local Agent Bus root.
type CompactOptions struct {
	Root   string
	Days   float64
	DryRun bool
	Now    func() time.Time
}

// CompactResult reports counts of expired records pruned (or eligible under DryRun).
type CompactResult struct {
	Cutoff          string  `json:"cutoff"`
	Days            float64 `json:"days"`
	DryRun          bool    `json:"dry_run"`
	Mailboxes       int     `json:"mailboxes"`
	MessagesDeleted int     `json:"messages_deleted"`
	StateDeleted    int     `json:"state_deleted"`
}

func messageTimestamp(raw []byte, fallback time.Time) time.Time {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) == nil {
		if env, _ := doc["envelope"].(map[string]any); env != nil {
			if ts, _ := env["ts"].(string); ts != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					return parsed
				}
			}
		}
		if tr, _ := doc["transport"].(map[string]any); tr != nil {
			if ts, _ := tr["sent_at"].(string); ts != "" {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					return parsed
				}
			}
		}
	}
	return fallback
}

// CompactRoot removes local mail files and terminal state artifacts older than opts.Days.
func CompactRoot(opts CompactOptions) (*CompactResult, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	days := opts.Days
	if days <= 0 {
		days = 30
	}
	cutoff := nowFn().UTC().Add(-time.Duration(days * float64(24*time.Hour)))
	res := &CompactResult{
		Cutoff: cutoff.Format(time.RFC3339Nano),
		Days:   days,
		DryRun: opts.DryRun,
	}

	mailLogMu.Lock()
	defer mailLogMu.Unlock()

	for _, agentsDir := range []string{filepath.Join(opts.Root, "agents"), filepath.Join(opts.Root, "local", "agents")} {
		agentDirs, err := os.ReadDir(agentsDir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, ag := range agentDirs {
			if !ag.IsDir() || strings.HasPrefix(ag.Name(), ".") {
				continue
			}
			for _, box := range []string{"inbox", "outbox"} {
				boxDir := filepath.Join(agentsDir, ag.Name(), box)
				entries, rErr := os.ReadDir(boxDir)
				if rErr != nil {
					continue
				}
				res.Mailboxes++
				removedIDs := map[string]bool{}
				for _, e := range entries {
					if e.IsDir() {
						continue
					}
					if _, ok := parseSeqFilename(e.Name()); !ok {
						continue
					}
					fullPath := filepath.Join(boxDir, e.Name())
					info, sErr := e.Info()
					if sErr != nil {
						continue
					}
					raw, fErr := os.ReadFile(fullPath)
					if fErr != nil {
						continue
					}
					ts := messageTimestamp(raw, info.ModTime().UTC())
					if !ts.Before(cutoff) {
						continue
					}
					var doc map[string]any
					if json.Unmarshal(raw, &doc) == nil {
						if env, _ := doc["envelope"].(map[string]any); env != nil {
							if id, _ := env["id"].(string); id != "" {
								removedIDs[id] = true
							}
						}
					}
					res.MessagesDeleted++
					if !opts.DryRun {
						_ = os.Remove(fullPath)
					}
				}
				if !opts.DryRun && len(removedIDs) > 0 {
					idsDir := filepath.Join(boxDir, ".ids")
					for id := range removedIDs {
						_ = os.Remove(filepath.Join(idsDir, id))
					}
					bounds := SnapshotBounds(boxDir)
					_ = writeMailIndex(boxDir, bounds)
				}
			}
		}
	}

	// Prune terminal state files older than cutoff.
	statePruneDirs := []string{
		filepath.Join(opts.Root, "state", "handled"),
		filepath.Join(opts.Root, "state", "outbox"),
		filepath.Join(opts.Root, "state", "acks"),
		filepath.Join(opts.Root, "state", "claims"),
		filepath.Join(opts.Root, "state", "announced"),
		filepath.Join(opts.Root, "state", "deferred"),
		filepath.Join(opts.Root, "state", "timedout"),
		filepath.Join(opts.Root, "state", "receipted"),
		filepath.Join(opts.Root, "state", "rejections"),
		filepath.Join(opts.Root, "records", "done"),
		filepath.Join(opts.Root, "records", "failed"),
	}
	for _, rootDir := range statePruneDirs {
		if _, err := os.Stat(rootDir); err != nil {
			continue
		}
		_ = filepath.WalkDir(rootDir, func(p string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || strings.HasPrefix(d.Name(), ".") {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			if info.ModTime().UTC().Before(cutoff) {
				res.StateDeleted++
				if !opts.DryRun {
					_ = os.Remove(p)
				}
			}
			return nil
		})
	}
	return res, nil
}
