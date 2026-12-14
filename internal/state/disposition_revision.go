package state

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
)

type DispositionRevisionSource interface {
	DispositionRevision(context.Context, string) (string, error)
}

func dispositionRevision(markers []string) string {
	sort.Strings(markers)
	digest := sha256.New()
	for _, marker := range markers {
		_, _ = io.WriteString(digest, marker)
		_, _ = digest.Write([]byte{0})
	}
	return hex.EncodeToString(digest.Sum(nil))
}

func (s *FileState) DispositionRevision(ctx context.Context, agent string) (string, error) {
	if err := validateSafeSegment("agent", agent, SafeKeyRe); err != nil {
		return "", err
	}
	var markers []string
	for _, kind := range []string{"handled", "handled-rechecked", "deferred"} {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		files, err := os.ReadDir(filepath.Join(s.root, kind, agent))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return "", err
		}
		for _, file := range files {
			if SafeKeyRe.MatchString(file.Name()) && !file.IsDir() {
				markers = append(markers, kind+"."+file.Name())
			}
		}
	}
	return dispositionRevision(markers), nil
}

func (k *KVState) DispositionRevision(ctx context.Context, agent string) (string, error) {
	if err := k.checkAgent(agent); err != nil {
		return "", err
	}
	var markers []string
	for _, prefix := range []string{"handled.", "deferred."} {
		keys, err := k.rows.List(ctx, prefix)
		if err != nil {
			return "", err
		}
		for _, key := range keys {
			if prefix == "handled." {
				how, err := k.HandledHow(ctx, agent, key[len(prefix):])
				if err != nil {
					return "", err
				}
				if how == "" {
					continue
				}
			}
			markers = append(markers, key)
		}
	}
	return dispositionRevision(markers), nil
}
