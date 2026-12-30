package invitation

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	bolt "go.etcd.io/bbolt"
)

var errClaimUnspent = errors.New("the reviewed invitation is still pending")

var errClaimStorage = errors.New("private invitation storage unavailable")

// ClaimPolicy returns a stable scope for an authorized offer and an empty
// string on revocation. It runs again before the offer can be consumed.
type ClaimPolicy func(context.Context, StoredClaim) string

// GatewayClaims holds one broker's pending invitations and spent receipts.
// No operator credential, device attestation or message body is persisted.
type GatewayClaims struct {
	db     *bolt.DB
	broker string
	trust  ClaimPolicy
}
type savedOffer struct {
	Claim   StoredClaim
	Trust   string
	Receipt *grantReceipt `json:",omitempty"`
}

func openClaimFile(root *os.Root, name string) (*os.File, error) {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		f, e := reserveCredential(root, name)
		if e != nil {
			return nil, errClaimStorage
		}
		if f.Close() != nil {
			return nil, errClaimStorage
		}
		info, err = root.Lstat(name)
	}
	if err != nil || !privateCredential(info, false) {
		return nil, errClaimStorage
	}
	file, err := root.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return nil, errClaimStorage
	}
	actual, err := file.Stat()
	if err != nil || !os.SameFile(info, actual) || !privateCredential(actual, false) || !privateHandle(file, false) {
		file.Close()
		return nil, errClaimStorage
	}
	return file, nil
}

// OpenGatewayClaims uses the account's private configuration directory. A second
// gateway must not assume ownership while another process holds the database.
func OpenGatewayClaims(env map[string]string, broker string, trust ClaimPolicy) (*GatewayClaims, error) {
	base, err := config.TargetUserConfigPath(env, "")
	if err != nil || !natsutil.ValidTLSServer(broker) || trust == nil || os.MkdirAll(filepath.Dir(base), 0700) != nil {
		return nil, errClaimStorage
	}
	dir, err := openCredentials(env, true)
	if err != nil {
		return nil, errClaimStorage
	}
	defer dir.Close()
	digest := sha256.Sum256([]byte(broker))
	name := "claims-" + hex.EncodeToString(digest[:]) + ".db"
	db, err := bolt.Open(filepath.Join(dir.Name(), name), 0600, &bolt.Options{
		Timeout:  time.Second,
		OpenFile: func(_ string, _ int, _ os.FileMode) (*os.File, error) { return openClaimFile(dir, name) },
	})
	if err != nil {
		return nil, errClaimStorage
	}
	return &GatewayClaims{db: db, broker: broker, trust: trust}, nil
}
func (s *GatewayClaims) Close() error { return s.db.Close() }

const gatewayCapacity = 4096
const maxOfferBytes = 8192
const claimsBucket = "invitations"
const expiryBucket = "expiry"

// Prune in expiry order. Bucket sequence records the live size so admission
// never requires counting all pending invitations or scanning another broker.
func pruneClaims(claims, expiry *bolt.Bucket, now time.Time) (uint64, error) {
	count := claims.Sequence()
	for range 64 {
		key, id := expiry.Cursor().First()
		if key == nil {
			break
		}
		if len(key) < 9 || count == 0 {
			return 0, errClaimStorage
		}
		if binary.BigEndian.Uint64(key) > uint64(now.UnixNano()) {
			break
		}
		if claims.Get(id) == nil || claims.Delete(id) != nil || expiry.Delete(key) != nil {
			return 0, errClaimStorage
		}
		count--
	}
	return count, nil
}

func (s *GatewayClaims) Put(ctx context.Context, claim StoredClaim) error {
	id := []byte(claim.Descriptor.ClaimID)
	if len(id) == 0 || len(id) > 128 || claim.Redeemed || claim.Descriptor.Endpoint != s.broker || !claim.Recipient.Valid() || !claim.ExpiresAt.After(time.Now()) {
		return errClaimStorage
	}
	claim.Descriptor.ScopeMetadata = nil
	claim.Recipient.DisplayHandle = ""
	scope := s.trust(ctx, claim)
	if scope == "" {
		return ErrClaimRecipientDenied
	}
	data, err := json.Marshal(savedOffer{Claim: claim, Trust: scope})
	if err != nil || len(data) > maxOfferBytes {
		return errClaimStorage
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		claims, err := tx.CreateBucketIfNotExists([]byte(claimsBucket))
		if err != nil {
			return errClaimStorage
		}
		expiry, err := tx.CreateBucketIfNotExists([]byte(expiryBucket))
		if err != nil {
			return errClaimStorage
		}
		count, err := pruneClaims(claims, expiry, time.Now())
		if err != nil || count >= gatewayCapacity || claims.Get(id) != nil {
			return errClaimStorage
		}
		index := append(binary.BigEndian.AppendUint64(nil, uint64(claim.ExpiresAt.UnixNano())), id...)
		if claims.Put(id, data) != nil || expiry.Put(index, id) != nil || claims.SetSequence(count+1) != nil {
			return errClaimStorage
		}
		return nil
	})
}

func (s *GatewayClaims) Consume(ctx context.Context, presented TargetClaimDescriptor, recipient PrincipalRef, now time.Time) (StoredClaim, error) {
	return s.deliver(ctx, presented, recipient, now, nil)
}

// A receipt is useless without the device secret and a fresh account proof.
// The MAC binds even credential rotation without storing a password verifier.
type grantReceipt struct {
	ConnectionID string
	MAC          []byte
}

type mailboxReader interface {
	LookupOperatorCredential(context.Context, CredentialGrantRequest, string) (CredentialGrantResult, error)
}

type mailboxDelivery struct {
	reader     mailboxReader
	request    CredentialGrantRequest
	key        []byte
	recovering bool
	result     CredentialGrantResult
}

func (d *mailboxDelivery) resolve(ctx context.Context, saved *savedOffer) error {
	var id string
	if d.recovering {
		if !saved.Claim.Redeemed && saved.Receipt == nil {
			return errClaimUnspent
		}
		if !saved.Claim.Redeemed || saved.Receipt == nil || saved.Receipt.ConnectionID == "" {
			return ErrClaimRecipientDenied
		}
		id = saved.Receipt.ConnectionID
	} else {
		id = "conn-" + rand.Text()
	}
	grant, err := d.reader.LookupOperatorCredential(ctx, d.request, id)
	if err != nil || grant.ConnectionID != id {
		return ErrClaimRecipientDenied
	}
	mac := hmac.New(sha256.New, d.key)
	if json.NewEncoder(mac).Encode([5]string{saved.Claim.Descriptor.ClaimID, d.request.ProjectScope, id, grant.OperatorAddress, grant.CredentialRef}) != nil {
		return errClaimStorage
	}
	if d.recovering {
		if !hmac.Equal(mac.Sum(nil), saved.Receipt.MAC) {
			return ErrClaimRecipientDenied
		}
	} else {
		saved.Receipt = &grantReceipt{ConnectionID: id, MAC: mac.Sum(nil)}
	}
	d.result = grant
	return nil
}

func newMailboxDelivery(issuer CredentialIssuer, req CredentialGrantRequest, p deliveryParams, recovering bool) (*mailboxDelivery, error) {
	reader, ok := issuer.(mailboxReader)
	value := p.RecoveryDigest
	if recovering {
		value = p.RecoveryToken
	}
	key, err := hex.DecodeString(value)
	if !ok || req.DevicePublicKey == "" || err != nil || len(key) != sha256.Size || strings.ToLower(value) != value || (recovering && p.RecoveryDigest != "") || (!recovering && p.RecoveryToken != "") {
		return nil, ErrClaimRecipientDenied
	}
	if recovering {
		digest := sha256.Sum256([]byte(value))
		key = digest[:]
	}
	return &mailboxDelivery{reader: reader, request: req, key: key, recovering: recovering}, nil
}

func (s *GatewayClaims) deliver(ctx context.Context, presented TargetClaimDescriptor, recipient PrincipalRef, now time.Time, delivery *mailboxDelivery) (StoredClaim, error) {
	var saved savedOffer
	err := s.db.Update(func(tx *bolt.Tx) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		b := tx.Bucket([]byte(claimsBucket))
		if b == nil {
			return ErrClaimNotFound
		}
		id := []byte(presented.ClaimID)
		raw := b.Get(id)
		if raw == nil {
			return ErrClaimNotFound
		}
		if json.Unmarshal(raw, &saved) != nil || saved.Claim.Descriptor.ClaimID != presented.ClaimID || saved.Claim.Descriptor.Endpoint != s.broker {
			return errClaimStorage
		}
		if saved.Trust == "" || saved.Trust != s.trust(ctx, saved.Claim) {
			return ErrClaimNotFound
		}
		if !now.Before(saved.Claim.ExpiresAt) {
			return ErrClaimExpired
		}
		if !saved.Claim.matches(presented, recipient) {
			return ErrClaimRecipientDenied
		}
		if delivery != nil && delivery.recovering {
			return delivery.resolve(ctx, &saved)
		}
		if saved.Claim.Redeemed {
			return ErrClaimAlreadyRedeemed
		}
		if delivery != nil {
			if err := delivery.resolve(ctx, &saved); err != nil {
				return err
			}
		}
		saved.Claim.Redeemed = true
		data, err := json.Marshal(saved)
		if err != nil || b.Put(id, data) != nil {
			return errClaimStorage
		}
		return nil
	})
	if err != nil {
		return StoredClaim{}, err
	}
	return saved.Claim, nil
}
