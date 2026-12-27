package enroll

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/nats-io/nats.go"
)

// SpendState represents the lifecycle phase of a one-time spend token.
type SpendState string

const (
	SpendStateClaimed SpendState = "claimed"
	SpendStateSpent   SpendState = "spent"
)

// SpendClaim is the durable record persisted for a claimed or finalized one-time token.
type SpendClaim struct {
	TokenID   string     `json:"token_id"`
	ClaimID   string     `json:"claim_id"`
	ClaimedBy string     `json:"claimed_by"`
	ClaimedAt string     `json:"claimed_at"`
	SpentAt   string     `json:"spent_at,omitempty"`
	State     SpendState `json:"state"`
	Revision  uint64     `json:"revision,omitempty"`
}

// SpendReceipt is the handle returned by ClaimOnce and passed to Finalize or Abort.
type SpendReceipt struct {
	TokenID   string    `json:"token_id"`
	ClaimID   string    `json:"claim_id"`
	ClaimedBy string    `json:"claimed_by"`
	ClaimedAt time.Time `json:"claimed_at"`
	Revision  uint64    `json:"revision"`
}

// SpendStore coordinates atomic two-phase one-time token spending (unused -> claimed -> spent).
// Under N concurrent ClaimOnce calls for the same tokenID, strictly 1 succeeds and N-1 fail
// deterministically with `already_spent`.
type SpendStore interface {
	ClaimOnce(ctx context.Context, tokenID string, claimant string) (SpendReceipt, error)
	Finalize(ctx context.Context, receipt SpendReceipt) error
	Abort(ctx context.Context, receipt SpendReceipt) error
}

func tokenHash(tokenID string) string {
	sum := sha256.Sum256([]byte(tokenID))
	return hex.EncodeToString(sum[:])
}

func newClaimID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

func validateSpendArgs(tokenID, claimant string) error {
	if strings.TrimSpace(tokenID) == "" {
		return buserr.New("bad_id", "spend tokenID must not be empty")
	}
	if strings.TrimSpace(claimant) == "" {
		return buserr.New("bad_agent", "spend claimant must not be empty")
	}
	return nil
}

// FileSpendStore implements SpendStore using POSIX O_EXCL atomic files.
// It supports either an OS directory path or a confined *os.Root.
type FileSpendStore struct {
	dir    string
	root   *os.Root
	subDir string
	now    func() time.Time
}

// NewFileSpendStore constructs a POSIX O_EXCL SpendStore rooted at dir.
func NewFileSpendStore(dir string, nowFn func() time.Time) *FileSpendStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &FileSpendStore{dir: dir, now: nowFn}
}

// NewRootFileSpendStore constructs a POSIX O_EXCL SpendStore confined to root/subDir.
func NewRootFileSpendStore(root *os.Root, subDir string, nowFn func() time.Time) *FileSpendStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &FileSpendStore{root: root, subDir: subDir, now: nowFn}
}

func (s *FileSpendStore) claimRel(tokenID string) string {
	name := tokenHash(tokenID) + ".claim"
	if s.root != nil {
		if s.subDir != "" {
			return filepath.Join(s.subDir, name)
		}
		return name
	}
	return filepath.Join(s.dir, name)
}

func (s *FileSpendStore) spentRel(tokenID string) string {
	name := tokenHash(tokenID) + ".spent"
	if s.root != nil {
		if s.subDir != "" {
			return filepath.Join(s.subDir, name)
		}
		return name
	}
	return filepath.Join(s.dir, name)
}

func (s *FileSpendStore) ensureDir() error {
	if s.root != nil {
		if s.subDir != "" {
			return s.root.MkdirAll(s.subDir, 0o700)
		}
		return nil
	}
	return os.MkdirAll(s.dir, 0o700)
}

func (s *FileSpendStore) exists(p string) bool {
	if s.root != nil {
		_, err := s.root.Lstat(p)
		return err == nil
	}
	_, err := os.Lstat(p)
	return err == nil
}

func (s *FileSpendStore) readClaim(p string) (*SpendClaim, error) {
	var data []byte
	var err error
	if s.root != nil {
		data, err = s.root.ReadFile(p)
	} else {
		data, err = os.ReadFile(p)
	}
	if err != nil {
		return nil, err
	}
	var c SpendClaim
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	return &c, nil
}

func (s *FileSpendStore) removeFile(p string) error {
	var err error
	if s.root != nil {
		err = s.root.Remove(p)
	} else {
		err = os.Remove(p)
	}
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *FileSpendStore) writeExclusive(p string, payload []byte) error {
	var f *os.File
	var err error
	if s.root != nil {
		f, err = s.root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	} else {
		f, err = os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return buserr.New("already_spent", "this one-time token has already been claimed or spent")
		}
		return err
	}
	_, writeErr := f.Write(payload)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		_ = s.removeFile(p)
		return err
	}
	return nil
}

// ClaimOnce atomically claims tokenID via POSIX O_EXCL.
func (s *FileSpendStore) ClaimOnce(ctx context.Context, tokenID string, claimant string) (SpendReceipt, error) {
	if err := ctx.Err(); err != nil {
		return SpendReceipt{}, err
	}
	if err := validateSpendArgs(tokenID, claimant); err != nil {
		return SpendReceipt{}, err
	}
	if err := s.ensureDir(); err != nil {
		return SpendReceipt{}, err
	}
	spentPath := s.spentRel(tokenID)
	if s.exists(spentPath) {
		return SpendReceipt{}, buserr.New("already_spent", "this one-time token has already been spent")
	}

	now := s.now().UTC()
	claimID := newClaimID()
	claim := SpendClaim{
		TokenID:   tokenID,
		ClaimID:   claimID,
		ClaimedBy: claimant,
		ClaimedAt: now.Format(time.RFC3339Nano),
		State:     SpendStateClaimed,
		Revision:  1,
	}
	raw, err := json.Marshal(claim)
	if err != nil {
		return SpendReceipt{}, err
	}
	raw = append(raw, '\n')

	claimPath := s.claimRel(tokenID)
	if err := s.writeExclusive(claimPath, raw); err != nil {
		return SpendReceipt{}, err
	}
	// Guard against a concurrent Finalize that committed .spent and removed its .claim
	// immediately before our O_EXCL succeeded.
	if s.exists(spentPath) {
		_ = s.removeFile(claimPath)
		return SpendReceipt{}, buserr.New("already_spent", "this one-time token has already been spent")
	}
	return SpendReceipt{
		TokenID:   tokenID,
		ClaimID:   claimID,
		ClaimedBy: claimant,
		ClaimedAt: now,
		Revision:  1,
	}, nil
}

// Finalize atomically transitions a claimed token to spent via O_EXCL on the permanent .spent record.
func (s *FileSpendStore) Finalize(ctx context.Context, receipt SpendReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSpendArgs(receipt.TokenID, receipt.ClaimedBy); err != nil {
		return err
	}
	claimPath := s.claimRel(receipt.TokenID)
	existing, err := s.readClaim(claimPath)
	if err != nil {
		if s.exists(s.spentRel(receipt.TokenID)) {
			return buserr.New("already_spent", "this one-time token has already been spent")
		}
		return buserr.New("not_claimed", "spend receipt is not active")
	}
	if existing.ClaimID != receipt.ClaimID || existing.ClaimedBy != receipt.ClaimedBy {
		return buserr.New("already_spent", "spend receipt does not match active claim")
	}

	now := s.now().UTC()
	spent := SpendClaim{
		TokenID:   receipt.TokenID,
		ClaimID:   receipt.ClaimID,
		ClaimedBy: receipt.ClaimedBy,
		ClaimedAt: existing.ClaimedAt,
		SpentAt:   now.Format(time.RFC3339Nano),
		State:     SpendStateSpent,
		Revision:  receipt.Revision + 1,
	}
	raw, err := json.Marshal(spent)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')

	spentPath := s.spentRel(receipt.TokenID)
	if err := s.writeExclusive(spentPath, raw); err != nil {
		return err
	}
	return s.removeFile(claimPath)
}

// Abort releases an unfinalized claim so a transient failure does not permanently burn the token.
// Abort never removes an already finalized spend.
func (s *FileSpendStore) Abort(ctx context.Context, receipt SpendReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateSpendArgs(receipt.TokenID, receipt.ClaimedBy); err != nil {
		return err
	}
	if s.exists(s.spentRel(receipt.TokenID)) {
		return nil
	}
	claimPath := s.claimRel(receipt.TokenID)
	existing, err := s.readClaim(claimPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if existing.ClaimID != receipt.ClaimID || existing.ClaimedBy != receipt.ClaimedBy {
		return nil
	}
	return s.removeFile(claimPath)
}

// KVSpendStore implements SpendStore using NATS JetStream KV atomic Create and CAS revision Update/Delete.
type KVSpendStore struct {
	kv     nats.KeyValue
	prefix string
	now    func() time.Time
}

// NewKVSpendStore constructs a JetStream KV-backed SpendStore.
func NewKVSpendStore(kv nats.KeyValue, prefix string, nowFn func() time.Time) *KVSpendStore {
	if nowFn == nil {
		nowFn = time.Now
	}
	if prefix == "" {
		prefix = "spend."
	}
	return &KVSpendStore{kv: kv, prefix: prefix, now: nowFn}
}

func (s *KVSpendStore) keyFor(tokenID string) string {
	return s.prefix + tokenHash(tokenID)
}

// ClaimOnce atomically inserts a claimed record using JetStream KV Create (strictly once per key).
func (s *KVSpendStore) ClaimOnce(ctx context.Context, tokenID string, claimant string) (SpendReceipt, error) {
	if err := ctx.Err(); err != nil {
		return SpendReceipt{}, err
	}
	if s.kv == nil {
		return SpendReceipt{}, buserr.New("bad_store", "KVSpendStore requires a JetStream KeyValue bucket")
	}
	if err := validateSpendArgs(tokenID, claimant); err != nil {
		return SpendReceipt{}, err
	}

	now := s.now().UTC()
	claimID := newClaimID()
	claim := SpendClaim{
		TokenID:   tokenID,
		ClaimID:   claimID,
		ClaimedBy: claimant,
		ClaimedAt: now.Format(time.RFC3339Nano),
		State:     SpendStateClaimed,
	}
	raw, err := json.Marshal(claim)
	if err != nil {
		return SpendReceipt{}, err
	}
	rev, err := s.kv.Create(s.keyFor(tokenID), raw)
	if err != nil {
		if errors.Is(err, nats.ErrKeyExists) || strings.Contains(strings.ToLower(err.Error()), "wrong last sequence") {
			return SpendReceipt{}, buserr.New("already_spent", "this one-time token has already been claimed or spent")
		}
		return SpendReceipt{}, err
	}
	return SpendReceipt{
		TokenID:   tokenID,
		ClaimID:   claimID,
		ClaimedBy: claimant,
		ClaimedAt: now,
		Revision:  rev,
	}, nil
}

// Finalize atomically updates the KV entry from claimed -> spent using the exact CAS revision.
func (s *KVSpendStore) Finalize(ctx context.Context, receipt SpendReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.kv == nil {
		return buserr.New("bad_store", "KVSpendStore requires a JetStream KeyValue bucket")
	}
	if err := validateSpendArgs(receipt.TokenID, receipt.ClaimedBy); err != nil {
		return err
	}

	now := s.now().UTC()
	spent := SpendClaim{
		TokenID:   receipt.TokenID,
		ClaimID:   receipt.ClaimID,
		ClaimedBy: receipt.ClaimedBy,
		ClaimedAt: receipt.ClaimedAt.UTC().Format(time.RFC3339Nano),
		SpentAt:   now.Format(time.RFC3339Nano),
		State:     SpendStateSpent,
		Revision:  receipt.Revision,
	}
	raw, err := json.Marshal(spent)
	if err != nil {
		return err
	}
	if _, err := s.kv.Update(s.keyFor(receipt.TokenID), raw, receipt.Revision); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "wrong last sequence") || errors.Is(err, nats.ErrKeyNotFound) {
			return buserr.New("already_spent", "spend receipt is no longer active or was already spent")
		}
		return err
	}
	return nil
}

// Abort deletes the KV claim entry only if it still sits at receipt.Revision (CAS-guarded).
func (s *KVSpendStore) Abort(ctx context.Context, receipt SpendReceipt) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.kv == nil {
		return buserr.New("bad_store", "KVSpendStore requires a JetStream KeyValue bucket")
	}
	if err := validateSpendArgs(receipt.TokenID, receipt.ClaimedBy); err != nil {
		return err
	}
	err := s.kv.Delete(s.keyFor(receipt.TokenID), nats.LastRevision(receipt.Revision))
	if err == nil || errors.Is(err, nats.ErrKeyNotFound) || strings.Contains(strings.ToLower(err.Error()), "wrong last sequence") {
		return nil
	}
	return err
}
