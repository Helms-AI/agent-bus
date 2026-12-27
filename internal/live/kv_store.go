package live

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// KVPassStore stores live passes in JetStream KV (`ABLIVE_PASSES_<ns>`) and
// streams sub-second revocation/renewal events via `nats.KeyWatcher`.
type KVPassStore struct {
	js     *natsutil.JSClient
	kv     nats.KeyValue
	bucket string
	now    func() time.Time
}

// OpenKVPassStore opens (and optionally provisions) `ABLIVE_PASSES_<ns>`.
func OpenKVPassStore(ctx context.Context, js *natsutil.JSClient, namespace string, provision bool, now func() time.Time) (*KVPassStore, error) {
	if js == nil {
		return nil, buserr.New("bad_config", "NATS JetStream client is required for KVPassStore")
	}
	if now == nil {
		now = time.Now
	}
	buckets, err := natsutil.LiveBuckets(namespace)
	if err != nil {
		return nil, err
	}
	if provision {
		if _, err := js.ProvisionLiveBuckets(namespace); err != nil {
			return nil, err
		}
	}
	kv, err := js.KV(buckets.Passes, false)
	if err != nil {
		return nil, err
	}
	return &KVPassStore{
		js:     js,
		kv:     kv,
		bucket: buckets.Passes,
		now:    now,
	}, nil
}

func (s *KVPassStore) Create(ctx context.Context, req PassRequest) (Pass, string, error) {
	pass, err := newPassFromRequest(req, s.now().UTC())
	if err != nil {
		return Pass{}, "", err
	}
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return Pass{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(secretBytes)
	raw, err := json.Marshal(storedPass{Pass: pass, Digest: digest(token)})
	if err != nil {
		return Pass{}, "", err
	}
	if _, err := s.kv.Create(pass.ID, raw); err != nil {
		return Pass{}, "", buserr.Wrap("network", "store live pass in NATS KV", err)
	}
	return pass, passPrefix + "_" + pass.ID + "_" + token, nil
}

func (s *KVPassStore) Renew(ctx context.Context, id string, lifetime time.Duration) (Pass, string, error) {
	if !validPassID(id) {
		if lifetime <= 0 || lifetime > MaxPassLifetime {
			return Pass{}, "", checkLifetimeForRole(PassRoleAgent, lifetime)
		}
		return Pass{}, "", errDenied
	}
	entry, err := s.kv.Get(id)
	if errors.Is(err, nats.ErrKeyNotFound) {
		if lifetime <= 0 || lifetime > MaxPassLifetime {
			return Pass{}, "", checkLifetimeForRole(PassRoleAgent, lifetime)
		}
		return Pass{}, "", errDenied
	}
	if err != nil {
		return Pass{}, "", buserr.Wrap("network", "read live pass from NATS KV", err)
	}
	var sp storedPass
	if err := json.Unmarshal(entry.Value(), &sp); err != nil || sp.ID != id {
		return Pass{}, "", errDenied
	}
	if err := checkLifetimeForRole(sp.EffectiveRole(), lifetime); err != nil {
		return Pass{}, "", err
	}
	sp.Epoch++
	sp.ExpiresAt = s.now().UTC().Add(lifetime)
	secretBytes := make([]byte, 32)
	if _, err := rand.Read(secretBytes); err != nil {
		return Pass{}, "", err
	}
	token := base64.RawURLEncoding.EncodeToString(secretBytes)
	sp.Digest = digest(token)
	raw, err := json.Marshal(sp)
	if err != nil {
		return Pass{}, "", err
	}
	if _, err := s.kv.Update(id, raw, entry.Revision()); err != nil {
		return Pass{}, "", buserr.Wrap("network", "update live pass in NATS KV", err)
	}
	return sp.Pass, passPrefix + "_" + sp.ID + "_" + token, nil
}

func (s *KVPassStore) Revoke(ctx context.Context, id string) error {
	if !validPassID(id) {
		return errDenied
	}
	if _, err := s.kv.Get(id); errors.Is(err, nats.ErrKeyNotFound) {
		return errDenied
	} else if err != nil {
		return buserr.Wrap("network", "check live pass in NATS KV", err)
	}
	if err := s.kv.Delete(id); err != nil {
		return buserr.Wrap("network", "delete live pass in NATS KV", err)
	}
	return nil
}

func (s *KVPassStore) List(ctx context.Context) ([]Pass, error) {
	keys, err := s.js.ListKVKeys(ctx, s.bucket, "")
	if err != nil {
		return nil, err
	}
	out := make([]Pass, 0, len(keys))
	for _, key := range keys {
		if !validPassID(key) {
			continue
		}
		entry, err := s.kv.Get(key)
		if errors.Is(err, nats.ErrKeyNotFound) {
			continue
		}
		if err != nil {
			return nil, buserr.Wrap("network", "read live pass from NATS KV", err)
		}
		var sp storedPass
		if err := json.Unmarshal(entry.Value(), &sp); err != nil || sp.ID != key {
			continue
		}
		out = append(out, sp.Pass)
	}
	slices.SortFunc(out, func(a, b Pass) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

func (s *KVPassStore) Verify(ctx context.Context, text string) (Pass, PassEpoch, error) {
	parts := strings.SplitN(text, "_", 3)
	if len(parts) != 3 || parts[0] != passPrefix || !validPassID(parts[1]) {
		return Pass{}, 0, errDenied
	}
	entry, err := s.kv.Get(parts[1])
	if errors.Is(err, nats.ErrKeyNotFound) {
		return Pass{}, 0, errDenied
	}
	if err != nil {
		return Pass{}, 0, buserr.Wrap("network", "verify live pass in NATS KV", err)
	}
	var sp storedPass
	if err := json.Unmarshal(entry.Value(), &sp); err != nil || sp.ID != parts[1] {
		return Pass{}, 0, errDenied
	}
	if subtle.ConstantTimeCompare([]byte(digest(parts[2])), []byte(sp.Digest)) != 1 || !s.now().Before(sp.ExpiresAt) {
		return Pass{}, 0, errDenied
	}
	return sp.Pass, sp.Epoch, nil
}

func (s *KVPassStore) Watch(ctx context.Context) (<-chan RevocationEvent, error) {
	watcher, err := s.kv.WatchAll(nats.UpdatesOnly())
	if err != nil {
		return nil, buserr.Wrap("network", "watch live passes KV", err)
	}
	ch := make(chan RevocationEvent, 64)
	go func() {
		defer close(ch)
		defer func() { _ = watcher.Stop() }()
		for {
			select {
			case <-ctx.Done():
				return
			case entry, ok := <-watcher.Updates():
				if !ok {
					return
				}
				if entry == nil {
					continue
				}
				switch entry.Operation() {
				case nats.KeyValueDelete, nats.KeyValuePurge:
					ev := RevocationEvent{PassID: entry.Key(), Reason: "revoked"}
					select {
					case ch <- ev:
					case <-ctx.Done():
						return
					}
				case nats.KeyValuePut:
					var sp storedPass
					if json.Unmarshal(entry.Value(), &sp) == nil && sp.Epoch > 0 {
						ev := RevocationEvent{PassID: entry.Key(), Epoch: sp.Epoch, Reason: "renewed"}
						select {
						case ch <- ev:
						case <-ctx.Done():
							return
						}
					}
				}
			}
		}
	}()
	return ch, nil
}

// ImportStoredPass inserts a pre-existing storedPass (digest + epoch preserved) if absent.
// Returns true if created, false if the key already existed.
func (s *KVPassStore) ImportStoredPass(ctx context.Context, sp storedPass) (bool, error) {
	if !validPassID(sp.ID) {
		return false, errDenied
	}
	raw, err := json.Marshal(sp)
	if err != nil {
		return false, err
	}
	_, err = s.kv.Create(sp.ID, raw)
	if errors.Is(err, nats.ErrKeyExists) {
		return false, nil
	}
	if err != nil {
		return false, buserr.Wrap("network", "import live pass to NATS KV", err)
	}
	return true, nil
}

// newPassFromRequest validates req and builds a fresh Pass with a random ID and Epoch 0.
func newPassFromRequest(req PassRequest, now time.Time) (Pass, error) {
	if !validAgentAndRooms(req) {
		return Pass{}, validatePassRequest(req)
	}
	role, err := NormalizePassRole(string(req.Role))
	if err != nil {
		return Pass{}, err
	}
	rooms := slices.Compact(slices.Sorted(slices.Values(req.Rooms)))
	if rooms == nil {
		rooms = []string{}
	}
	id := make([]byte, passIDBytes)
	if _, err := rand.Read(id); err != nil {
		return Pass{}, err
	}
	return Pass{
		ID:           hex.EncodeToString(id),
		Role:         role,
		Agent:        req.Agent,
		Rooms:        rooms,
		Direct:       req.Direct,
		ProxySubject: strings.TrimSpace(req.ProxySubject),
		CreatedAt:    now,
		ExpiresAt:    now.Add(req.Lifetime),
		Epoch:        0,
	}, nil
}
