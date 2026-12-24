// Package storage keeps files in a place that the operator chooses: a local folder, Cloudflare R2 or
// another service with the S3 interface. Room archives and backups share it.
package storage

import (
	"bytes"
	"context"
	"fmt"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// ErrNotFound reports that a store holds nothing under a key.
var ErrNotFound = errors.New("storage_not_found", "the storage holds no file with this name")

// Store keeps files that never change. Every provider must pass the shared tests in storage_test.go.
type Store interface {
	// Save stores data under key. Saving the same data again works.
	// It returns a storage_conflict error when the key already holds other data.
	Save(ctx context.Context, key string, data []byte) error
	// Read returns ErrNotFound when the key holds nothing.
	Read(ctx context.Context, key string) ([]byte, error)
	// List returns every key inside a folder, such as "v1/city/", in alphabetical order.
	List(ctx context.Context, folder string) ([]string, error)
}

// Provider builds a store from its settings. Secrets come from env, never from the settings.
type Provider func(settings map[string]any, env map[string]string) (Store, error)

// Providers lists the kinds of store that an operator can name in the storage settings.
var Providers = map[string]Provider{"local": newLocal, "r2": newR2, "s3": newS3}

// FromConfig builds every store in the top-level storage settings.
func FromConfig(raw map[string]any, env map[string]string) (map[string]Store, error) {
	stores := map[string]Store{}
	value, present := raw["storage"]
	if !present {
		return stores, nil
	}
	cfg, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("bad_config", "storage: must be an object")
	}
	for name, v := range cfg {
		settings, _ := v.(map[string]any)
		kind, _ := settings["provider"].(string)
		build := Providers[kind]
		if build == nil {
			return nil, errors.New("bad_config", fmt.Sprintf("storage: %q has an unknown provider %q", name, kind))
		}
		s, err := build(settings, env)
		if err != nil {
			return nil, errors.New("bad_config", fmt.Sprintf("storage: %q: %v", name, err))
		}
		stores[name] = s
	}
	return stores, nil
}

func sameOrConflict(ctx context.Context, s Store, key string, data []byte) error {
	held, err := s.Read(ctx, key)
	if err != nil {
		return err
	}
	if !bytes.Equal(held, data) {
		return errors.New("storage_conflict", "the storage already holds other data under this name")
	}
	return nil
}
