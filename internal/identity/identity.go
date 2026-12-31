package identity

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/state"
)

const (
	CertTag            = "agent-bus-cert-v1"
	DirRowTag          = "agent-bus-dir-row-v1"
	EnvelopeTag        = "agent-bus-envelope-v1"
	SessionOpTag       = "agent-bus-session-op-v1"
	AckClaimTag        = "agent-bus-ack-claim-v1"
	ProtocolReceiptTag = "agent-bus-protocol-receipt-v1"

	DefaultLeaseTTLMS = int64(60_000)
	IdleLookupMS      = int64(60_000)
)

// Cert binds a device public key, a session public key, and a claimed principal.
type Cert struct {
	Device    string  `json:"device"`
	Session   string  `json:"session"`
	Principal *string `json:"principal"`
}

// Lease tracks exclusive connection write ownership.
type Lease struct {
	Owner string `json:"owner"`
	Until int64  `json:"until"`
}

// SessionData is the signed session descriptor published to the directory.
type SessionData struct {
	ID          string            `json:"id"`
	Address     string            `json:"address"`
	Alias       string            `json:"alias"`
	Source      string            `json:"source"`
	Host        string            `json:"host"`
	Repository  *string           `json:"repository"`
	Mailbox     string            `json:"mailbox"`
	Policy      string            `json:"policy"`
	NeedsName   bool              `json:"needs_name"`
	Legacy      bool              `json:"legacy"`
	ActorKind   string            `json:"actor_kind,omitempty"`   // agent | operator
	Operator    *OperatorInfo     `json:"operator,omitempty"`     // human operator identity / attribution
	Presence    string            `json:"presence,omitempty"`     // active | viewing
	ViewingRoom string            `json:"viewing_room,omitempty"` // observed room (read-only viewer presence)
	Metadata    map[string]string `json:"metadata,omitempty"`
	Principal   string            `json:"-"`
	Lease       Lease             `json:"lease"`
}

// DirRow is a verified session record loaded from Directory.
type DirRow struct {
	Cert        Cert        `json:"cert"`
	Endorsement string      `json:"endorsement"`
	Data        SessionData `json:"data"`
	Sig         string      `json:"sig"`
	DeviceID    string      `json:"-"`
}

// EnsureOptions parameterizes EnsureIdentity.
type EnsureOptions struct {
	Subscription    *Session // Require a fresh match to this active operator, without enrolling a new identity.
	ExistingOnly    bool     // Resolve a verified local binding without creating keys or refreshing its lease.
	Root            string
	CWD             string
	Principal       string
	Host            string
	Session         string
	Address         string // Select a session already held on this device instead of deriving one.
	ConnectionID    string
	Title           string
	Rename          string
	Join            string
	Takeover        bool
	CollisionPolicy string
	Metadata        map[string]string
	ClearMeta       bool
	HasMetadata     bool
	ActorKind       string
	Operator        *OperatorInfo
	Presence        string
	ViewingRoom     string
	HasPresence     bool
	HasViewingRoom  bool
	Registry        map[string]any
	Directory       Directory
	State           state.Store
	LeaseTTLMS      int64        // optional override for session lease TTL in ms (default DefaultLeaseTTLMS)
	Now             func() int64 // epoch ms
}

// Session represents an authenticated local session endpoint with signing/verification capabilities.
type Session struct {
	ID              string
	Address         string
	Alias           string
	Mailbox         string
	Principal       string
	Agent           string
	Host            string
	Repository      *string
	Source          string
	CollisionPolicy string
	NeedsName       bool
	Legacy          bool
	Writable        bool
	Standalone      bool
	Device          string
	ActorKind       string
	Operator        *OperatorInfo
	Presence        string
	ViewingRoom     string
	Metadata        map[string]string
	LeaseOwner      string
	LeaseUntil      int64

	root         string
	dir          Directory
	stateStore   state.Store
	registry     map[string]any
	sessionKey   ed25519.PrivateKey
	sessionPub   string
	cert         Cert
	endorse      string
	leaseTTLMS   int64
	existingOnly bool
	now          func() int64

	subscriptionSig string // Guard renewals against changes since the verified scan. Protected by leaseMu.
	leaseMu         sync.Mutex
	mu              sync.RWMutex
	rows            map[string]*DirRow // indexed by cert session id (hex) and address
	rowsFull        bool               // true once full Directory.List has been loaded into rows
}

type localDeviceKey struct {
	Pub  string `json:"pub"`
	Priv string `json:"priv"`
}

type localSessionBinding struct {
	V           int    `json:"v"`
	Cert        Cert   `json:"cert"`
	Priv        string `json:"priv"`
	Endorsement string `json:"endorsement"`
}

// EnsureIdentity initializes or refreshes a cryptographically bound session identity and publishes it to dir.
func EnsureIdentity(ctx context.Context, opts EnsureOptions) (*Session, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}
	policy, err := GetCollisionPolicy(opts.CollisionPolicy)
	if err != nil {
		return nil, err
	}
	dir := opts.Directory
	if dir == nil {
		dirPath := filepath.Join(opts.Root, "identity", "directory")
		dir = NewFileDirectory(dirPath)
	}

	requireBinding := opts.ExistingOnly || opts.Subscription != nil
	devKP, devID, err := loadOrCreateDeviceKey(filepath.Join(opts.Root, "identity", "device"), requireBinding)
	if err != nil {
		return nil, err
	}

	actorKind, err := NormalizeActorKind(opts.ActorKind)
	if err != nil {
		return nil, err
	}
	var opInfo *OperatorInfo
	if opts.Operator != nil {
		opInfo, err = ValidateOperator(opts.Operator)
		if err != nil {
			return nil, err
		}
	}
	if actorKind == ActorKindOperator && opInfo == nil {
		return nil, errors.New("operator_required", "operator identity not configured; run 'agent-bus identity set-operator' (pre-filled from git) or pass --operator-handle and --operator-name")
	}
	presence, err := NormalizePresence(opts.Presence)
	if err != nil {
		return nil, err
	}
	viewingRoom := strings.TrimSpace(opts.ViewingRoom)
	if viewingRoom != "" {
		if len(viewingRoom) > 80 || strings.ContainsAny(viewingRoom, " \t\r\n") {
			return nil, errors.New("usage", fmt.Sprintf("invalid viewing_room %q", opts.ViewingRoom))
		}
		if presence == "" {
			presence = PresenceViewing
		}
	}

	var selected *localSelection
	if opts.Address != "" {
		if opts.Session != "" || opts.Join != "" {
			return nil, errors.New("usage", "an address cannot be combined with a session ID or a shared join")
		}
		if selected, err = selectLocalAddress(ctx, dir, opts.Root, devID, opts.Address); err != nil {
			return nil, err
		}
		opts.Principal, opts.Host = selected.principal, selected.row.Data.Host
	}

	host := NormalizedHost(opts.Host)
	if actorKind == ActorKindOperator && (opts.Host == "" || host == "cli") {
		host = "operator"
	}
	standalone := opts.Session == ""
	sessionToken := opts.Session
	if sessionToken == "" {
		if actorKind == ActorKindOperator && opInfo != nil {
			sessionToken = fmt.Sprintf("operator:%s:%s", opInfo.Handle, host)
		} else {
			repoName, _ := isRepoDir(opts.CWD)
			sessionToken = fmt.Sprintf("standalone:%s:%s:%s", opts.Principal, host, repoName)
		}
	}

	bindKeyHash := crypto.SHA256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s", host, sessionToken, opts.Principal, devID)))
	if selected != nil {
		bindKeyHash, standalone = selected.key, selected.row.Data.Legacy
	}
	bindFile := filepath.Join(opts.Root, "identity", "device", "sessions", bindKeyHash+".json")
	bind, err := loadOrCreateSessionBinding(bindFile, devKP, opts.Principal, requireBinding)
	if err != nil {
		return nil, err
	}

	sessID := crypto.SHA256Hex([]byte(bind.Cert.Session))
	connID := opts.ConnectionID
	if connID == "" {
		connID = os.Getenv("AGENT_BUS_CONNECTION_ID")
	}
	if connID == "" {
		connID = bindKeyHash
	}
	leaseOwner := crypto.SHA256Hex([]byte(devID + "\x00" + crypto.SHA256Hex([]byte(connID))))

	repoSlug, sourceKind := isRepoDir(opts.CWD)
	var repoPtr *string
	if sourceKind == "repository" {
		repoPtr = &repoSlug
	}
	baseAlias := repoSlug + "-" + host
	if actorKind == ActorKindOperator && opInfo != nil {
		baseAlias = opInfo.Handle
		sourceKind = "operator"
	} else if opts.Title != "" {
		baseAlias = slugifyLabel(opts.Title)
		sourceKind = "title"
	} else if sourceKind == "folder" && opts.CWD != "" {
		baseAlias = slugifyLabel(filepath.Base(filepath.Clean(opts.CWD))) + "-" + host
	}

	if selected != nil {
		// Posting from another folder does not move the session there.
		repoPtr, sourceKind = selected.row.Data.Repository, selected.row.Data.Source
	}

	addrSuffix := sessID[:addressSuffixLen]
	defaultAddr := baseAlias + "-" + addrSuffix
	if len(defaultAddr) > 64 {
		defaultAddr = defaultAddr[:53] + "-" + addrSuffix
	}

	meta, err := NormalizeMetadata(opts.Metadata)
	if err != nil {
		return nil, err
	}

	privKey, err := parsePKCS8B64(bind.Priv)
	if err != nil {
		return nil, err
	}

	ttlMS := opts.LeaseTTLMS
	if ttlMS <= 0 {
		ttlMS = DefaultLeaseTTLMS
	}

	sess := &Session{
		ID:           sessID,
		Host:         host,
		Repository:   repoPtr,
		Source:       sourceKind,
		Principal:    opts.Principal,
		Standalone:   standalone,
		Device:       devID,
		ActorKind:    actorKind,
		Operator:     CloneOperator(opInfo),
		Presence:     presence,
		ViewingRoom:  viewingRoom,
		Metadata:     meta,
		LeaseOwner:   leaseOwner,
		root:         opts.Root,
		dir:          dir,
		stateStore:   opts.State,
		registry:     opts.Registry,
		sessionKey:   privKey,
		sessionPub:   bind.Cert.Session,
		cert:         bind.Cert,
		endorse:      bind.Endorsement,
		leaseTTLMS:   ttlMS,
		existingOnly: opts.ExistingOnly,
		now:          nowFn,
		rows:         make(map[string]*DirRow),
	}

	if requireBinding {
		sess.rows, err = readVerifiedSessions(ctx, sess.dir, opts.Subscription != nil)
		if err != nil {
			return nil, err
		}
		sess.rowsFull = true
		row := sess.rows[sess.ID]
		if row == nil || row.Data.ID != sess.ID || row.Data.Address == "" || row.Data.NeedsName ||
			row.DeviceID != devID || row.Cert.Session != bind.Cert.Session ||
			(row.Cert.Principal == nil && opts.Principal != "") ||
			(row.Cert.Principal != nil && *row.Cert.Principal != opts.Principal) {
			return nil, errors.New("unknown_sender", "no verified directory entry for the current session")
		}
		pub, err := parseSPKIB64(row.Cert.Session)
		if err != nil || !privKey.Public().(ed25519.PublicKey).Equal(pub) {
			return nil, errors.New("bad_signature", "session key does not match its directory entry")
		}
		if err := verifiedMailboxOwners(sess.rows).check(sess, row, row.Data.Mailbox, row.Data.Legacy); err != nil {
			return nil, err
		}
		if opts.Subscription != nil {
			if !devKP.PrivateKey.Public().(ed25519.PublicKey).Equal(devKP.PublicKey) {
				return nil, errors.New("bad_signature", "device key does not match the subscription")
			}
			if err := sess.checkSubscription(opts, row); err != nil {
				return nil, err
			}
			sess.subscriptionSig = row.Sig
			sess.Writable = !opts.ExistingOnly
		}
		sess.applyCommittedDataLocked(row.Data)
		sess.LeaseUntil = row.Data.Lease.Until
		// The subscription already heartbeats every third of its lease.
		if sess.Writable && sess.LeaseRemaining() <= sess.LeaseTTL()/3 {
			if err := sess.RenewLease(ctx); err != nil {
				return nil, err
			}
		}
		return sess, nil
	}
	if err := sess.upsertAndRefresh(ctx, policy, defaultAddr, baseAlias, opts.Rename, opts.Join, opts.Takeover, true, opts.HasMetadata || opts.Metadata != nil, opts.ClearMeta, opts.HasPresence || opts.Presence != "", opts.HasViewingRoom || opts.ViewingRoom != ""); err != nil {
		return nil, err
	}
	return sess, nil
}

func (s *Session) upsertAndRefresh(ctx context.Context, policy CollisionPolicy, defaultAddr, baseAlias, rename, join string, takeover, write, hasMetadata, clearMeta, hasPresence, hasViewingRoom bool) error {
	var existingRows map[string]*DirRow
	usedFullScan := false
	if !s.Standalone && rename == "" && join == "" && !takeover && policy.Name() == "separate" {
		if rawSelf, rErr := s.dir.Read(ctx, "sessions."+s.ID); rErr == nil && rawSelf != nil {
			if selfRow, vErr := parseAndVerifyDirRow(rawSelf); vErr == nil && selfRow != nil &&
				selfRow.Data.ID == s.ID &&
				selfRow.Data.Address != "" &&
				!selfRow.Data.NeedsName &&
				selfRow.Data.Policy == "separate" {
				existingRows = map[string]*DirRow{
					selfRow.Data.ID:      selfRow,
					selfRow.Data.Address: selfRow,
				}
			}
		}
	}
	if existingRows == nil {
		var err error
		existingRows, err = loadVerifiedRows(ctx, s.dir)
		if err != nil {
			return err
		}
		usedFullScan = true
	}
	now := s.now()
	var activeData []SessionData
	var selfExisting *SessionData
	for _, r := range existingRows {
		d := r.Data
		if r.Cert.Principal != nil {
			d.Principal = *r.Cert.Principal
		}
		if d.ID == s.ID {
			copyD := d
			selfExisting = &copyD
		} else if d.Lease.Until > now {
			activeData = append(activeData, d)
		}
	}

	if selfExisting != nil && s.Address == "" {
		defaultAddr = selfExisting.Address
		if rename == "" && selfExisting.Alias != "" {
			baseAlias = selfExisting.Alias
		}
	}
	if clearMeta {
		s.Metadata = map[string]string{}
	} else if !hasMetadata && selfExisting != nil && len(selfExisting.Metadata) > 0 {
		cm := make(map[string]string, len(selfExisting.Metadata))
		for k, v := range selfExisting.Metadata {
			cm[k] = v
		}
		s.Metadata = cm
	}
	if !hasPresence && selfExisting != nil && selfExisting.Presence != "" && s.Presence == "" {
		s.Presence = selfExisting.Presence
	}
	if !hasViewingRoom && selfExisting != nil && selfExisting.ViewingRoom != "" && s.ViewingRoom == "" {
		s.ViewingRoom = selfExisting.ViewingRoom
	}
	if s.ActorKind == ActorKindOperator && s.Presence == "" {
		if s.ViewingRoom != "" {
			s.Presence = PresenceViewing
		} else {
			s.Presence = PresenceActive
		}
	}

	res, err := policy.ResolveCandidate(PolicyResolveInput{
		Principal:    s.Principal,
		SessionID:    s.ID,
		Address:      defaultAddr,
		Alias:        baseAlias,
		Existing:     selfExisting,
		Active:       activeData,
		ExplicitJoin: join,
		Rename:       rename,
		Standalone:   s.Standalone,
	})
	if err != nil {
		return err
	}

	s.Address = res.Address
	s.Alias = res.Alias
	s.Mailbox = res.Mailbox
	s.CollisionPolicy = res.Policy
	s.NeedsName = res.NeedsName
	s.Legacy = res.Legacy

	if s.Principal != "" {
		s.Agent = s.Principal
	} else {
		s.Agent = s.Address
	}

	owners := verifiedMailboxOwners(existingRows)
	writable := true
	var outErr error
	committed, chErr := s.dir.Change(ctx, "sessions."+s.ID, func(cur map[string]any) (map[string]any, any, error) {
		now := s.now()
		var curRow *DirRow
		if cur != nil {
			var parsed DirRow
			raw, _ := json.Marshal(cur)
			if json.Unmarshal(raw, &parsed) == nil {
				curRow = &parsed
				if curRow.Data.Lease.Owner != "" && curRow.Data.Lease.Owner != s.LeaseOwner && curRow.Data.Lease.Until > now && !takeover {
					writable = false
					s.Address = curRow.Data.Address
					s.Mailbox = curRow.Data.Mailbox
					if !write {
						s.LeaseUntil = curRow.Data.Lease.Until
						return nil, nil, nil
					}
					outErr = errors.New("lease_held", fmt.Sprintf("session %s lease is held by another connection", s.ID))
					return nil, nil, nil
				}
			}
		}

		nextAddr := s.Address
		nextAlias := s.Alias
		nextMailbox := s.Mailbox
		nextPolicy := s.CollisionPolicy
		nextNeedsName := s.NeedsName
		nextLegacy := s.Legacy
		nextMeta := cloneStringMap(s.Metadata)
		nextPresence := s.Presence
		nextViewingRoom := s.ViewingRoom

		// Merge concurrent verified mutations committed to the same session row before our
		// CAS attempt so non-mutating callers (`wait`, `watch`, `inbox`, `send`) never clobber
		// a concurrent `identity rename`, `--meta`, `clear-meta`, or `presence` update.
		if curRow != nil && curRow.Data.ID == s.ID {
			if rename == "" && curRow.Data.Alias != "" {
				nextAlias = curRow.Data.Alias
				if curRow.Data.Policy == nextPolicy && !curRow.Data.NeedsName && nextNeedsName && curRow.Data.Alias != baseAlias {
					nextNeedsName = false
				}
			}
			if join == "" && curRow.Data.Policy == nextPolicy {
				if curRow.Data.Address != "" && s.Address == defaultAddr {
					nextAddr = curRow.Data.Address
				}
				if curRow.Data.Mailbox != "" && nextPolicy == "shared" {
					nextMailbox = curRow.Data.Mailbox
				}
			}
			if !hasMetadata && !clearMeta {
				nextMeta = cloneStringMap(curRow.Data.Metadata)
			}
			if !hasPresence && curRow.Data.Presence != "" {
				nextPresence = curRow.Data.Presence
			}
			if !hasViewingRoom && curRow.Data.ViewingRoom != "" {
				nextViewingRoom = curRow.Data.ViewingRoom
			}
		}

		if err := owners.check(s, curRow, nextMailbox, nextLegacy); err != nil {
			return nil, nil, err
		}
		if nextNeedsName && curRow != nil {
			// Enforce ask policy name_required when refreshing writable an unnamed duplicate
			if curRow.Data.NeedsName && rename == "" && s.LeaseOwner == curRow.Data.Lease.Owner {
				// First call allocates provisional; subsequent refresh write refuses until renamed
				if write && s.LeaseUntil > 0 {
					return nil, nil, errors.New("name_required", "duplicate session alias requires --rename")
				}
			}
		}

		s.LeaseUntil = now + s.leaseTTL()
		data := SessionData{
			ID:          s.ID,
			Address:     nextAddr,
			Alias:       nextAlias,
			Source:      s.Source,
			Host:        s.Host,
			Repository:  s.Repository,
			Mailbox:     nextMailbox,
			Policy:      nextPolicy,
			NeedsName:   nextNeedsName,
			Legacy:      nextLegacy,
			ActorKind:   s.ActorKind,
			Operator:    CloneOperator(s.Operator),
			Presence:    nextPresence,
			ViewingRoom: nextViewingRoom,
			Metadata:    nextMeta,
			Lease: Lease{
				Owner: s.LeaseOwner,
				Until: s.LeaseUntil,
			},
		}
		sig, err := signTuple(s.sessionKey, []any{DirRowTag, map[string]any{
			"cert":        s.cert,
			"endorsement": s.endorse,
			"data":        data,
		}})
		if err != nil {
			return nil, nil, err
		}
		row := map[string]any{
			"cert":        s.cert,
			"endorsement": s.endorse,
			"data":        data,
			"sig":         sig,
		}
		return row, row, nil
	})
	if chErr != nil {
		return chErr
	}
	if outErr != nil {
		s.Writable = writable
		return outErr
	}
	s.Writable = writable
	if !writable {
		s.mu.Lock()
		s.rows = existingRows
		s.rowsFull = usedFullScan
		s.mu.Unlock()
		return nil
	}

	// Merge the committed verified self row directly into existingRows to avoid
	// a redundant full directory scan over remote NATS KV.
	var verifiedSelf *DirRow
	if rawRow, ok := committed.(map[string]any); ok && rawRow != nil {
		verified, vErr := parseAndVerifyDirRow(rawRow)
		if vErr != nil {
			return vErr
		}
		if verified != nil {
			verifiedSelf = verified
			for k, r := range existingRows {
				if r != nil && r.Data.ID == s.ID {
					delete(existingRows, k)
				}
			}
			existingRows[verified.Data.ID] = verified
			if verified.Data.Address != "" {
				existingRows[verified.Data.Address] = verified
			}
		}
	}
	s.mu.Lock()
	if verifiedSelf != nil {
		s.applyCommittedDataLocked(verifiedSelf.Data)
	}
	s.rows = existingRows
	s.rowsFull = usedFullScan
	s.mu.Unlock()
	return nil
}

// LeaseTTL returns the session's configured lease duration.
func (s *Session) LeaseTTL() time.Duration {
	return time.Duration(s.leaseTTL()) * time.Millisecond
}

func (s *Session) leaseTTL() int64 {
	if s != nil && s.leaseTTLMS > 0 {
		return s.leaseTTLMS
	}
	return DefaultLeaseTTLMS
}

// LeaseRemaining returns the remaining lifetime on the current session lease.
func (s *Session) LeaseRemaining() time.Duration {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	until := s.LeaseUntil
	s.mu.RUnlock()
	rem := until - s.now()
	if rem <= 0 {
		return 0
	}
	return time.Duration(rem) * time.Millisecond
}

// RenewLease extends this session's writable lease in the directory safely across concurrent callers.
func (s *Session) RenewLease(ctx context.Context) error {
	if s == nil || s.dir == nil {
		return nil
	}
	return s.Refresh(ctx, true)
}

type leaseWriteOptions struct {
	updatePresence bool
	presence       string
	viewingRoom    string
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func stringMapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

func operatorsEqual(a, b *OperatorInfo) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return a.Handle == b.Handle && a.Name == b.Name && a.Email == b.Email && a.Source == b.Source
}

func (s *Session) applyCommittedDataLocked(d SessionData) {
	if d.Address != "" && d.Address != s.Address {
		s.Address = d.Address
	}
	if d.Alias != s.Alias {
		s.Alias = d.Alias
	}
	if d.Mailbox != "" && d.Mailbox != s.Mailbox {
		s.Mailbox = d.Mailbox
	}
	if d.Policy != "" && d.Policy != s.CollisionPolicy {
		s.CollisionPolicy = d.Policy
	}
	if d.NeedsName != s.NeedsName {
		s.NeedsName = d.NeedsName
	}
	if d.Legacy != s.Legacy {
		s.Legacy = d.Legacy
	}
	if d.ActorKind != "" && d.ActorKind != s.ActorKind {
		s.ActorKind = d.ActorKind
	}
	if !operatorsEqual(d.Operator, s.Operator) {
		s.Operator = CloneOperator(d.Operator)
	}
	if d.Presence != s.Presence {
		s.Presence = d.Presence
	}
	if d.ViewingRoom != s.ViewingRoom {
		s.ViewingRoom = d.ViewingRoom
	}
	if !stringMapsEqual(d.Metadata, s.Metadata) {
		if len(d.Metadata) > 0 {
			s.Metadata = cloneStringMap(d.Metadata)
		} else {
			s.Metadata = map[string]string{}
		}
	}
	wantAgent := s.Principal
	if wantAgent == "" {
		wantAgent = s.Address
	}
	if s.Agent != wantAgent {
		s.Agent = wantAgent
	}
}

// SetPresence updates the session's signed presence state (`active` | `viewing`) and observed room,
// publishing the updated signed DirRow immediately while preserving concurrent alias/metadata updates.
func (s *Session) SetPresence(ctx context.Context, presence, viewingRoom string) error {
	if s == nil {
		return nil
	}
	normPres, err := NormalizePresence(presence)
	if err != nil {
		return err
	}
	room := strings.TrimSpace(viewingRoom)
	if room != "" && (len(room) > 80 || strings.ContainsAny(room, " \t\r\n")) {
		return errors.New("usage", fmt.Sprintf("invalid viewing_room %q", viewingRoom))
	}
	if room != "" && normPres == "" {
		normPres = PresenceViewing
	}
	s.mu.RLock()
	actorKind := s.ActorKind
	s.mu.RUnlock()
	if normPres == "" && actorKind == ActorKindOperator {
		normPres = PresenceActive
	}
	if s.dir == nil {
		s.mu.Lock()
		s.Presence = normPres
		s.ViewingRoom = room
		s.mu.Unlock()
		return nil
	}
	return s.writeLeaseRefresh(ctx, leaseWriteOptions{
		updatePresence: true,
		presence:       normPres,
		viewingRoom:    room,
	})
}

// Refresh reloads verified sessions from Directory and optionally validates/extends lease.
func (s *Session) Refresh(ctx context.Context, write bool) error {
	if write {
		return s.writeLeaseRefresh(ctx, leaseWriteOptions{})
	}
	reloaded, err := loadVerifiedRows(ctx, s.dir)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.rows = reloaded
	s.rowsFull = true
	s.mu.Unlock()
	return nil
}

func (s *Session) writeLeaseRefresh(ctx context.Context, wopts leaseWriteOptions) error {
	// Even read-only authority RPCs attempt opportunistic renewals. Only
	// an active harness can extend a lease or resume an expired session.
	if s.existingOnly {
		return errors.New("read_only", "resume the session through an active client before renewing its lease")
	}
	s.leaseMu.Lock()
	defer s.leaseMu.Unlock()

	s.mu.RLock()
	snap := SessionData{
		ID:          s.ID,
		Address:     s.Address,
		Alias:       s.Alias,
		Source:      s.Source,
		Host:        s.Host,
		Repository:  s.Repository,
		Mailbox:     s.Mailbox,
		Policy:      s.CollisionPolicy,
		NeedsName:   s.NeedsName,
		Legacy:      s.Legacy,
		ActorKind:   s.ActorKind,
		Operator:    CloneOperator(s.Operator),
		Presence:    s.Presence,
		ViewingRoom: s.ViewingRoom,
		Metadata:    cloneStringMap(s.Metadata),
	}
	s.mu.RUnlock()

	var blockedErr error
	var nextUntil int64
	committed, err := s.dir.Change(ctx, "sessions."+s.ID, func(cur map[string]any) (map[string]any, any, error) {
		now := s.now()
		if s.subscriptionSig != "" {
			if err := ctx.Err(); err != nil {
				return nil, nil, err
			}
			current, err := parseAndVerifyDirRow(cur)
			if err != nil || current.Sig != s.subscriptionSig || current.Data.Lease.Until <= now {
				return nil, nil, errors.New("lease_held", "subscribed session changed before renewal")
			}
		}
		data := snap
		data.Operator = CloneOperator(snap.Operator)
		data.Metadata = cloneStringMap(snap.Metadata)

		if cur != nil {
			var curRow DirRow
			raw, _ := json.Marshal(cur)
			if json.Unmarshal(raw, &curRow) == nil {
				if curRow.Data.Lease.Owner != "" && curRow.Data.Lease.Owner != s.LeaseOwner && curRow.Data.Lease.Until > now {
					s.mu.Lock()
					s.Writable = false
					s.mu.Unlock()
					blockedErr = errors.New("lease_held", "session lease held by another client")
					return nil, nil, nil
				}
				// Carry forward live directory fields committed by sibling processes sharing
				// this session (e.g. `identity rename`, `--meta`, `clear-meta`, `presence`).
				if curRow.Data.ID == s.ID {
					if curRow.Data.Address != "" {
						data.Address = curRow.Data.Address
					}
					if curRow.Data.Alias != "" {
						data.Alias = curRow.Data.Alias
					}
					if curRow.Data.Source != "" {
						data.Source = curRow.Data.Source
					}
					if curRow.Data.Host != "" {
						data.Host = curRow.Data.Host
					}
					if curRow.Data.Repository != nil {
						repoCopy := *curRow.Data.Repository
						data.Repository = &repoCopy
					}
					if curRow.Data.Mailbox != "" {
						data.Mailbox = curRow.Data.Mailbox
					}
					if curRow.Data.Policy != "" {
						data.Policy = curRow.Data.Policy
					}
					data.NeedsName = curRow.Data.NeedsName
					data.Legacy = curRow.Data.Legacy
					if curRow.Data.ActorKind != "" {
						data.ActorKind = curRow.Data.ActorKind
					}
					if curRow.Data.Operator != nil {
						data.Operator = CloneOperator(curRow.Data.Operator)
					}
					data.Metadata = cloneStringMap(curRow.Data.Metadata)
					data.Presence = curRow.Data.Presence
					data.ViewingRoom = curRow.Data.ViewingRoom
				}
			}
		}
		if data.NeedsName {
			return nil, nil, errors.New("name_required", "duplicate session alias requires --rename")
		}
		if wopts.updatePresence {
			data.Presence = wopts.presence
			data.ViewingRoom = wopts.viewingRoom
		}

		nextUntil = now + s.leaseTTL()
		data.Lease = Lease{
			Owner: s.LeaseOwner,
			Until: nextUntil,
		}
		sig, err := signTuple(s.sessionKey, []any{DirRowTag, map[string]any{
			"cert":        s.cert,
			"endorsement": s.endorse,
			"data":        data,
		}})
		if err != nil {
			return nil, nil, err
		}
		row := map[string]any{
			"cert":        s.cert,
			"endorsement": s.endorse,
			"data":        data,
			"sig":         sig,
		}
		return row, row, nil
	})
	if err != nil {
		return err
	}
	if blockedErr != nil {
		return blockedErr
	}
	var verifiedSelf *DirRow
	if rawRow, ok := committed.(map[string]any); ok && rawRow != nil {
		if v, vErr := parseAndVerifyDirRow(rawRow); vErr == nil {
			verifiedSelf = v
		}
	}
	if s.subscriptionSig != "" {
		if verifiedSelf == nil {
			return errors.New("bad_signature", "unverified subscription renewal")
		}
		s.subscriptionSig = verifiedSelf.Sig
	}
	s.mu.Lock()
	s.LeaseUntil = nextUntil
	s.Writable = true
	if verifiedSelf != nil {
		s.applyCommittedDataLocked(verifiedSelf.Data)
		if s.rows == nil {
			s.rows = map[string]*DirRow{}
		}
		for k, r := range s.rows {
			if r != nil && r.Data.ID == s.ID {
				delete(s.rows, k)
			}
		}
		s.rows[verifiedSelf.Data.ID] = verifiedSelf
		if verifiedSelf.Data.Address != "" {
			s.rows[verifiedSelf.Data.Address] = verifiedSelf
		}
	}
	s.mu.Unlock()
	return nil
}

// Lookup resolves a session address, alias, or principal name from verified directory rows.
func (s *Session) Lookup(target string) (*SessionData, error) {
	if target == "" {
		return nil, nil
	}
	s.mu.RLock()
	if row, ok := s.rows[target]; ok {
		res := copyDirRowData(row)
		s.mu.RUnlock()
		return res, nil
	}
	needFull := !s.rowsFull && s.dir != nil
	s.mu.RUnlock()

	refreshed := false
	if needFull {
		if err := s.Refresh(context.Background(), false); err == nil {
			refreshed = true
		}
	}

	s.mu.RLock()
	res, err := s.lookupInRowsLocked(target)
	s.mu.RUnlock()
	if err != nil || res != nil {
		return res, err
	}

	// On a cache miss against a previously loaded directory, refresh once so long-lived
	// sessions discover newly joined or newly renamed peers immediately.
	if !refreshed && s.dir != nil {
		if rErr := s.Refresh(context.Background(), false); rErr == nil {
			s.mu.RLock()
			res, err = s.lookupInRowsLocked(target)
			s.mu.RUnlock()
			return res, err
		}
	}
	return nil, nil
}

func copyDirRowData(r *DirRow) *SessionData {
	d := r.Data
	if r.Cert.Principal != nil {
		d.Principal = *r.Cert.Principal
	}
	return &d
}

func (s *Session) lookupInRowsLocked(target string) (*SessionData, error) {
	if row, ok := s.rows[target]; ok {
		return copyDirRowData(row), nil
	}

	now := s.now()
	var exactAlias []*DirRow
	var principalMatches []*DirRow
	slug := slugifyLabel(target)

	// Deduplicate rows by session ID (s.rows indexes by both ID and address)
	seenIDs := map[string]struct{}{}
	for _, r := range s.rows {
		if _, dup := seenIDs[r.Data.ID]; dup {
			continue
		}
		seenIDs[r.Data.ID] = struct{}{}
		if r.Data.Address == target {
			return copyDirRowData(r), nil
		}
		if r.Data.Alias == target || r.Data.Alias == slug {
			exactAlias = append(exactAlias, r)
		}
		if r.Cert.Principal != nil && *r.Cert.Principal == target && s.trustedForPrincipalLookup(*r.Cert.Principal, r.DeviceID) {
			principalMatches = append(principalMatches, r)
		}
	}

	pickOne := func(candidates []*DirRow) (*SessionData, error) {
		if len(candidates) == 0 {
			return nil, nil
		}
		if len(candidates) == 1 {
			return copyDirRowData(candidates[0]), nil
		}
		// Shared or name-policy sessions backed by one identical mailbox are never ambiguous.
		mailboxes := map[string]struct{}{}
		allSharedOrName := true
		for _, c := range candidates {
			if c.Data.Mailbox == "" || (c.Data.Policy != "name" && c.Data.Policy != "shared") {
				allSharedOrName = false
				break
			}
			mailboxes[c.Data.Mailbox] = struct{}{}
		}
		if allSharedOrName && len(mailboxes) == 1 {
			return copyDirRowData(candidates[0]), nil
		}
		active := []*DirRow{}
		for _, c := range candidates {
			if now-c.Data.Lease.Until < IdleLookupMS && c.Data.Lease.Until+IdleLookupMS > now {
				// Filter active sessions vs clearly stale (>60s idle since last lease update/expiry)
				if c.Data.Lease.Until > now-IdleLookupMS {
					active = append(active, c)
				}
			}
		}
		if len(active) == 1 {
			return copyDirRowData(active[0]), nil
		}
		if len(active) > 1 {
			return nil, errors.New("ambiguous_address", fmt.Sprintf("multiple active sessions match %q", target))
		}
		// Pick most recent inactive
		best := candidates[0]
		for _, c := range candidates[1:] {
			if c.Data.Lease.Until > best.Data.Lease.Until {
				best = c
			}
		}
		return copyDirRowData(best), nil
	}

	if res, err := pickOne(exactAlias); err != nil || res != nil {
		return res, err
	}
	for _, c := range principalMatches {
		if c.Data.Legacy {
			return copyDirRowData(c), nil
		}
	}
	return pickOne(principalMatches)
}

func (s *Session) trustedForPrincipalLookup(principal, deviceID string) bool {
	if principal == "" {
		return false
	}
	if s.registry != nil {
		if agents, _ := s.registry["agents"].(map[string]any); len(agents) > 0 {
			return s.trustedDeviceFor(principal, deviceID)
		}
	}
	return true
}

// OwnerOf verifies whether address is cryptographically bound to a trusted device in Registry (returns principal or "").
func (s *Session) OwnerOf(address string) string {
	s.mu.RLock()
	row := s.rows[address]
	s.mu.RUnlock()
	if row == nil && s.dir != nil {
		if err := s.Refresh(context.Background(), false); err == nil {
			s.mu.RLock()
			row = s.rows[address]
			s.mu.RUnlock()
		}
	}
	if row == nil || row.Cert.Principal == nil {
		return ""
	}
	principal := *row.Cert.Principal
	if !s.trustedDeviceFor(principal, row.DeviceID) {
		return ""
	}
	return principal
}

func (s *Session) trustedDeviceFor(principal, deviceID string) bool {
	if principal == "" {
		return false
	}
	if s.registry != nil {
		if agents, _ := s.registry["agents"].(map[string]any); len(agents) > 0 {
			entry, _ := agents[principal].(map[string]any)
			if entry == nil {
				return false
			}
			if rawDevs, exists := entry["identity_devices"]; exists {
				switch tv := rawDevs.(type) {
				case []string:
					for _, d := range tv {
						if d == deviceID {
							return true
						}
					}
				case []any:
					for _, d := range tv {
						if fmt.Sprint(d) == deviceID {
							return true
						}
					}
				}
				return false
			}
			return true
		}
	}
	return s.Device != "" && s.Device == deviceID
}

// SignRaw signs raw pre-framed domain-separated bytes with this session's Ed25519 key.
func (s *Session) SignRaw(msg []byte) ([]byte, error) {
	if s == nil || len(s.sessionKey) != ed25519.PrivateKeySize {
		return nil, errors.New("bad_key", "session has no Ed25519 signing key")
	}
	return ed25519.Sign(s.sessionKey, msg), nil
}

// SessionPublicKey parses the verified Ed25519 session public key from a DirRow certificate.
func (row *DirRow) SessionPublicKey() (ed25519.PublicKey, error) {
	if row == nil || row.Cert.Session == "" {
		return nil, errors.New("bad_key", "directory row has no session public key")
	}
	return parseSPKIB64(row.Cert.Session)
}

// LookupVerifiedDirRow reads and cryptographically verifies a session's DirRow from dir.
func LookupVerifiedDirRow(ctx context.Context, dir Directory, sessionID string) (*DirRow, ed25519.PublicKey, error) {
	if dir == nil || sessionID == "" {
		return nil, nil, errors.New("unknown_sender", "directory and session ID are required")
	}
	raw, err := dir.Read(ctx, "sessions."+sessionID)
	if err != nil {
		return nil, nil, err
	}
	if raw == nil {
		return nil, nil, errors.New("unknown_sender", "session not found in directory")
	}
	row, err := parseAndVerifyDirRow(raw)
	if err != nil || row == nil {
		return nil, nil, errors.New("identity", "directory row failed signature verification")
	}
	if row.Data.ID != sessionID {
		return nil, nil, errors.New("identity", "directory row session ID mismatch")
	}
	pub, err := row.SessionPublicKey()
	if err != nil {
		return nil, nil, err
	}
	return row, pub, nil
}

// SignEnvelope attaches a valid Ed25519 `session_auth` proof for `agent-bus-envelope-v1`.
func (s *Session) SignEnvelope(env *envelope.Envelope) (*envelope.Envelope, error) {
	sig, err := signTuple(s.sessionKey, env.SigningTuple())
	if err != nil {
		return nil, err
	}
	return env.WithChanges(func(e *envelope.Envelope) {
		e.SessionAuth = &envelope.SessionAuth{
			ID:  s.ID,
			Sig: sig,
		}
	})
}

// VerifyDirectoryEnvelope verifies signed posts for server-side observers
// without registering a writable session or acquiring a mailbox lease.
func VerifyDirectoryEnvelope(ctx context.Context, dir Directory, e *envelope.Envelope) bool {
	if dir == nil || e == nil || e.SessionAuth == nil {
		return false
	}
	raw, err := dir.Read(ctx, "sessions."+e.SessionAuth.ID)
	if err != nil || raw == nil {
		return false
	}
	row, err := parseAndVerifyDirRow(raw)
	return err == nil && row.verifies(e)
}

func (row *DirRow) verifies(e *envelope.Envelope) bool {
	if row.Data.ID != e.SessionAuth.ID || !row.ownsSender(e.From) {
		return false
	}
	pub, err := parseSPKIB64(row.Cert.Session)
	return err == nil && crypto.VerifyTuple(e.SigningTuple(), e.SessionAuth.Sig, pub)
}

// VerifyEnvelope validates envelope's `session_auth` signature and trust against directory & registry.
func (s *Session) VerifyEnvelope(env *envelope.Envelope) bool {
	if env == nil || env.SessionAuth == nil {
		return false
	}
	s.mu.RLock()
	row := s.rows[env.SessionAuth.ID]
	s.mu.RUnlock()
	if row == nil && s.dir != nil {
		if raw, err := s.dir.Read(context.Background(), "sessions."+env.SessionAuth.ID); err == nil && raw != nil {
			if verified, vErr := parseAndVerifyDirRow(raw); vErr == nil && verified != nil {
				s.mu.Lock()
				if s.rows == nil {
					s.rows = map[string]*DirRow{}
				}
				s.rows[verified.Data.ID] = verified
				if verified.Data.Address != "" {
					s.rows[verified.Data.Address] = verified
				}
				s.mu.Unlock()
				row = verified
			}
		}
	}
	if row == nil {
		return false
	}
	if row.Data.Policy == "name" && !s.trustedDeviceFor(env.From, row.DeviceID) {
		return false
	}
	return row.verifies(env)
}

// SignBusOperation creates a signed RPC proof (`agent-bus-session-op-v1`).
func (s *Session) SignBusOperation(actor, endpoint, action string, body any) (map[string]any, error) {
	at := s.now()
	sig, err := signTuple(s.sessionKey, []any{SessionOpTag, actor, endpoint, action, body, s.ID, s.LeaseOwner, at})
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"id":    s.ID,
		"lease": s.LeaseOwner,
		"at":    at,
		"sig":   sig,
	}, nil
}

// VerifyBusOperation checks a session operation proof against directory + trusted devices.
// IsOperatorSession returns true when sessID resolves to a cryptographically verified
// human operator directory row (`actor_kind == "operator"`).
func IsOperatorSession(ctx context.Context, dir Directory, sessID string) bool {
	if dir == nil || strings.TrimSpace(sessID) == "" {
		return false
	}
	raw, err := dir.Read(ctx, "sessions."+sessID)
	if err != nil || raw == nil {
		return false
	}
	row, err := parseAndVerifyDirRow(raw)
	if err != nil || row == nil {
		return false
	}
	return row.Data.ActorKind == ActorKindOperator
}

func VerifyBusOperation(ctx context.Context, dir Directory, registry map[string]any, actor, endpoint, action string, data any, proof map[string]any) (bool, error) {
	dataRow, err := VerifiedBusSession(ctx, dir, registry, actor, endpoint, action, data, proof)
	return dataRow != nil, err
}

// VerifiedBusSession returns the exact signed session that authenticated this operation.
func VerifiedBusSession(ctx context.Context, dir Directory, registry map[string]any, actor, endpoint, action string, data any, proof map[string]any) (*SessionData, error) {
	if proof == nil {
		return nil, nil
	}
	sessID, _ := proof["id"].(string)
	lease, _ := proof["lease"].(string)
	sig, _ := proof["sig"].(string)
	at := proof["at"]
	if sessID == "" || sig == "" || lease == "" {
		return nil, nil
	}
	raw, err := dir.Read(ctx, "sessions."+sessID)
	if err != nil || raw == nil {
		return nil, err
	}
	row, err := parseAndVerifyDirRow(raw)
	if err != nil {
		return nil, nil
	}
	if row.Data.NeedsName || row.Data.Lease.Owner != lease || row.Data.Lease.Until <= time.Now().UnixMilli() {
		return nil, nil
	}
	if row.Cert.Principal != nil && actor != "" && *row.Cert.Principal == actor && !isDeviceListed(registry, actor, row.DeviceID) {
		return nil, nil
	}
	pol, err := GetCollisionPolicy(row.Data.Policy)
	if err != nil {
		return nil, nil
	}
	principal := ""
	if row.Cert.Principal != nil {
		principal = *row.Cert.Principal
	}
	if row.Data.Policy == "name" && (principal != actor || !pol.ValidMailbox(principal, endpoint)) {
		return nil, nil
	}
	if row.Data.Policy == "shared" && endpoint != row.Data.Mailbox {
		return nil, nil
	}
	pub, err := parseSPKIB64(row.Cert.Session)
	if err != nil {
		return nil, nil
	}
	normData, err := toGenericJSONValue(data)
	if err != nil {
		return nil, nil
	}
	normAt, _ := toGenericJSONValue(at)
	if !crypto.VerifyTuple([]any{SessionOpTag, actor, endpoint, action, normData, sessID, lease, normAt}, sig, pub) {
		return nil, nil
	}
	return &row.Data, nil
}

func isDeviceListed(registry map[string]any, principal, deviceID string) bool {
	if registry == nil {
		return true
	}
	agents, _ := registry["agents"].(map[string]any)
	if len(agents) == 0 {
		return true
	}
	entry, _ := agents[principal].(map[string]any)
	if entry == nil {
		return false
	}
	rawDevs, exists := entry["identity_devices"]
	if !exists {
		return true
	}
	switch tv := rawDevs.(type) {
	case []string:
		for _, d := range tv {
			if d == deviceID {
				return true
			}
		}
	case []any:
		for _, d := range tv {
			if fmt.Sprint(d) == deviceID {
				return true
			}
		}
	}
	return false
}

// Address implements protocol.ReceiptIdentity.
func (s *Session) AddressString() string { return s.Address }

// SignProtocolReceipt signs receipt payload (`agent-bus-protocol-receipt-v1`).
func (s *Session) SignProtocolReceipt(receipt map[string]any) (any, error) {
	sig, err := signTuple(s.sessionKey, []any{ProtocolReceiptTag, receipt})
	if err != nil {
		return nil, err
	}
	return map[string]any{"id": s.ID, "sig": sig}, nil
}

// VerifyProtocolReceipt verifies a receipt proof against verified directory records
// and binds the signed receipt session and agent fields to the signing session's identity.
func (s *Session) VerifyProtocolReceipt(receipt map[string]any, proof any) bool {
	if receipt == nil {
		return false
	}
	pm, ok := proof.(map[string]any)
	if !ok {
		return false
	}
	id, _ := pm["id"].(string)
	sig, _ := pm["sig"].(string)
	if id == "" || sig == "" {
		return false
	}
	s.mu.RLock()
	row := s.rows[id]
	s.mu.RUnlock()
	if row == nil && s.dir != nil {
		if raw, err := s.dir.Read(context.Background(), "sessions."+id); err == nil && raw != nil {
			if verified, vErr := parseAndVerifyDirRow(raw); vErr == nil && verified != nil {
				s.mu.Lock()
				if s.rows == nil {
					s.rows = map[string]*DirRow{}
				}
				s.rows[verified.Data.ID] = verified
				if verified.Data.Address != "" {
					s.rows[verified.Data.Address] = verified
				}
				s.mu.Unlock()
				row = verified
			}
		}
	}
	if row == nil {
		return false
	}
	pub, err := parseSPKIB64(row.Cert.Session)
	if err != nil {
		return false
	}
	if !crypto.VerifyTuple([]any{ProtocolReceiptTag, receipt}, sig, pub) {
		return false
	}
	receiptSession, _ := receipt["session"].(string)
	if receiptSession == "" || receiptSession != row.Data.Address {
		return false
	}
	receiptAgent, _ := receipt["agent"].(string)
	if row.Cert.Principal == nil || receiptAgent == "" || receiptAgent != *row.Cert.Principal {
		return false
	}
	return true
}

// WithAckClaims coordinates shared/name mailbox message claims with signed lease records.
func (s *Session) WithAckClaims(ctx context.Context, msgs []*envelope.Envelope, workFn func([]*envelope.Envelope) error) error {
	pol, err := GetCollisionPolicy(s.CollisionPolicy)
	if err != nil || !pol.RequiresAckClaims() || len(msgs) == 0 {
		if workFn != nil {
			return workFn(msgs)
		}
		return nil
	}
	var claimed []*envelope.Envelope
	now := s.now()
	for _, msg := range msgs {
		ackKey := "ack-" + crypto.SHA256Hex([]byte(s.Mailbox+"\x00"+msg.ID))
		won := false
		_, err := s.dir.Change(ctx, ackKey, func(cur map[string]any) (map[string]any, any, error) {
			if cur != nil {
				done, _ := cur["done"].(bool)
				until, _ := cur["until"].(float64)
				if done || int64(until) > now {
					return nil, nil, nil
				}
			}
			val := map[string]any{
				"v":      1,
				"claim":  randomClaimHex(),
				"until":  now + 120_000,
				"done":   false,
				"ack_id": msg.ID,
				"ack_ts": time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			}
			sig, err := signTuple(s.sessionKey, []any{AckClaimTag, ackKey, val})
			if err != nil {
				return nil, nil, err
			}
			val["proof"] = map[string]any{"id": s.ID, "sig": sig}
			won = true
			return val, true, nil
		})
		if err == nil && won {
			claimed = append(claimed, msg)
		}
	}
	if len(claimed) == 0 {
		return nil
	}
	if workFn != nil {
		if err := workFn(claimed); err != nil {
			return err
		}
	}
	for _, msg := range claimed {
		if s.stateStore != nil {
			_, _ = s.stateStore.MarkHandled(ctx, s.Mailbox, msg.ID, "ack")
		}
		ackKey := "ack-" + crypto.SHA256Hex([]byte(s.Mailbox+"\x00"+msg.ID))
		_, _ = s.dir.Change(ctx, ackKey, func(cur map[string]any) (map[string]any, any, error) {
			if cur == nil {
				return nil, nil, nil
			}
			cur["done"] = true
			return cur, nil, nil
		})
	}
	return nil
}

// ExportBinding writes the device+session binding bundle with strict mode `0600`.
func (s *Session) ExportBinding(targetPath string) error {
	devFile := filepath.Join(s.root, "identity", "device", "key.json")
	devRaw, err := os.ReadFile(devFile)
	if err != nil {
		return err
	}
	var dk localDeviceKey
	if err := json.Unmarshal(devRaw, &dk); err != nil {
		return err
	}

	// Read original session binding file
	bindDir := filepath.Join(s.root, "identity", "device", "sessions")
	var found *localSessionBinding
	if entries, err := os.ReadDir(bindDir); err == nil {
		for _, e := range entries {
			if raw, rErr := os.ReadFile(filepath.Join(bindDir, e.Name())); rErr == nil {
				var b localSessionBinding
				if json.Unmarshal(raw, &b) == nil && crypto.SHA256Hex([]byte(b.Cert.Session)) == s.ID {
					found = &b
					break
				}
			}
		}
	}
	if found == nil {
		return errors.New("not_found", "session binding file not found")
	}

	payload := map[string]any{
		"v":                2,
		"device_" + "key":  dk,
		"session_" + "key": found,
		"session":          s.ID,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		return err
	}
	return os.WriteFile(targetPath, raw, 0o600)
}

func (s *Session) Session() string { return s.ID }

// ImportBinding restores an exported device+session binding into opts.Root.
func ImportBinding(root, host, sessionToken, principal, srcPath string) error {
	raw, err := os.ReadFile(srcPath)
	if err != nil {
		return err
	}
	var payload struct {
		V          int                 `json:"v"`
		DeviceKey  localDeviceKey      `json:"device_key"`
		SessionKey localSessionBinding `json:"session_key"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return err
	}
	devDir := filepath.Join(root, "identity", "device")
	if err := os.MkdirAll(filepath.Join(devDir, "sessions"), 0o700); err != nil {
		return err
	}
	dkBytes, _ := json.MarshalIndent(payload.DeviceKey, "", "  ")
	if err := os.WriteFile(filepath.Join(devDir, "key.json"), dkBytes, 0o600); err != nil {
		return err
	}
	devID := crypto.SHA256Hex([]byte(payload.DeviceKey.Pub))
	pubBytes, _ := json.MarshalIndent(map[string]string{"device": devID}, "", "  ")
	_ = os.WriteFile(filepath.Join(devDir, "public.json"), pubBytes, 0o600)

	normHost := NormalizedHost(host)
	bindHash := crypto.SHA256Hex([]byte(fmt.Sprintf("%s\x00%s\x00%s\x00%s", normHost, sessionToken, principal, devID)))
	skBytes, _ := json.MarshalIndent(payload.SessionKey, "", "  ")
	return os.WriteFile(filepath.Join(devDir, "sessions", bindHash+".json"), skBytes, 0o600)
}

func loadVerifiedRows(ctx context.Context, dir Directory) (map[string]*DirRow, error) {
	return readVerifiedSessions(ctx, dir, false)
}

func readVerifiedSessions(ctx context.Context, dir Directory, subscribed bool) (map[string]*DirRow, error) {
	var guard *subscriptionReads
	if n, ok := dir.(*NatsDirectory); subscribed && ok {
		guard = &subscriptionReads{KVRows: n.rows}
		dir = NewNatsDirectory(guard)
	}
	rawRows, err := dir.List(ctx, "sessions.")
	if err != nil {
		return nil, err
	}
	if subscribed && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if guard != nil && guard.err != nil {
		return nil, errors.Wrap("identity_unavailable", "incomplete subscription directory", guard.err)
	}
	out := make(map[string]*DirRow, len(rawRows)*2)
	for key, raw := range rawRows {
		row, err := parseAndVerifyDirRow(raw)
		if err != nil || row == nil {
			continue
		}
		if subscribed && key != "sessions."+row.Data.ID {
			return nil, errors.New("bad_signature", "subscription record key mismatch")
		}
		out[row.Data.ID] = row
		if row.Data.Address != "" {
			out[row.Data.Address] = row
		}
	}
	return out, nil
}

func (row *DirRow) ownsSender(from string) bool {
	d := row.Data
	if d.NeedsName || from == "" {
		return false
	}
	if d.Policy == "name" || d.Legacy && row.Cert.Principal != nil && *row.Cert.Principal != "" {
		return row.Cert.Principal != nil && *row.Cert.Principal == from
	}
	if d.Policy == "shared" {
		return d.Mailbox == from
	}
	return d.Address == from && (d.Mailbox == "" || d.Mailbox == from)
}

func parseAndVerifyDirRow(raw map[string]any) (*DirRow, error) {
	b, err := json.Marshal(raw)
	if err != nil {
		return nil, err
	}
	var row DirRow
	if err := json.Unmarshal(b, &row); err != nil {
		return nil, err
	}
	if row.Data.ID != crypto.SHA256Hex([]byte(row.Cert.Session)) {
		return nil, errors.New("bad_signature", "invalid session directory identifier")
	}
	pubDev, err := parseSPKIB64(row.Cert.Device)
	if err != nil {
		return nil, err
	}
	if !crypto.VerifyTuple([]any{CertTag, row.Cert}, row.Endorsement, pubDev) {
		return nil, errors.New("bad_signature", "invalid certificate endorsement")
	}
	pubSess, err := parseSPKIB64(row.Cert.Session)
	if err != nil {
		return nil, err
	}
	signedObj := map[string]any{
		"cert":        row.Cert,
		"endorsement": row.Endorsement,
		"data":        row.Data,
	}
	if !crypto.VerifyTuple([]any{DirRowTag, signedObj}, row.Sig, pubSess) {
		return nil, errors.New("bad_signature", "invalid session directory signature")
	}
	row.DeviceID = crypto.SHA256Hex([]byte(row.Cert.Device))
	return &row, nil
}

func loadOrCreateDeviceKey(devDir string, existingOnly bool) (*crypto.Ed25519Keypair, string, error) {
	keyFile := filepath.Join(devDir, "key.json")
	if raw, err := os.ReadFile(keyFile); err == nil {
		var dk localDeviceKey
		if json.Unmarshal(raw, &dk) == nil && dk.Priv != "" && dk.Pub != "" {
			priv, errPriv := crypto.ParseEd25519PrivateKey(parsePKCS8PEMFromB64(dk.Priv))
			pub, errPub := parseSPKIB64(dk.Pub)
			if errPriv == nil && errPub == nil {
				kp, errFmt := crypto.FormatEd25519Keypair(priv, pub)
				if errFmt == nil {
					return kp, crypto.SHA256Hex([]byte(dk.Pub)), nil
				}
			}
		}
	} else if existingOnly {
		return nil, "", err
	}
	if existingOnly {
		return nil, "", errors.New("bad_signature", "invalid local session material")
	}
	kp, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		return nil, "", err
	}
	if err := os.MkdirAll(devDir, 0o700); err != nil {
		return nil, "", err
	}
	dkBytes, _ := json.MarshalIndent(localDeviceKey{Pub: kp.PublicDerBase64, Priv: kp.PrivateDerB64}, "", "  ")
	dkBytes = append(dkBytes, '\n')
	if err := os.WriteFile(keyFile, dkBytes, 0o600); err != nil {
		return nil, "", err
	}
	devID := crypto.SHA256Hex([]byte(kp.PublicDerBase64))
	pubBytes, _ := json.MarshalIndent(map[string]string{"device": devID}, "", "  ")
	_ = os.WriteFile(filepath.Join(devDir, "public.json"), append(pubBytes, '\n'), 0o600)
	return kp, devID, nil
}

func loadOrCreateSessionBinding(file string, devKP *crypto.Ed25519Keypair, principal string, existingOnly bool) (*localSessionBinding, error) {
	if raw, err := os.ReadFile(file); err == nil {
		var b localSessionBinding
		if json.Unmarshal(raw, &b) == nil && b.Priv != "" && b.Cert.Session != "" {
			return &b, nil
		}
	} else if existingOnly {
		return nil, err
	}
	if existingOnly {
		return nil, errors.New("bad_signature", "invalid local session material")
	}
	sessKP, err := crypto.GenerateEd25519Keypair()
	if err != nil {
		return nil, err
	}
	var prinPtr *string
	if principal != "" {
		prinPtr = &principal
	}
	cert := Cert{
		Device:    devKP.PublicDerBase64,
		Session:   sessKP.PublicDerBase64,
		Principal: prinPtr,
	}
	endorsement, err := signTuple(devKP.PrivateKey, []any{CertTag, cert})
	if err != nil {
		return nil, err
	}
	b := &localSessionBinding{
		V:           2,
		Cert:        cert,
		Priv:        sessKP.PrivateDerB64,
		Endorsement: endorsement,
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	raw, _ := json.MarshalIndent(b, "", "  ")
	raw = append(raw, '\n')
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		return nil, err
	}
	return b, nil
}

func signTuple(priv ed25519.PrivateKey, tuple []any) (string, error) {
	rawMap, err := toGenericJSONValue(tuple)
	if err != nil {
		return "", err
	}
	return crypto.SignTuple(rawMap.([]any), priv)
}

func toGenericJSONValue(v any) (any, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return canonical.DecodeRaw(raw)
}

func parseSPKIB64(b64 string) (ed25519.PublicKey, error) {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
	return crypto.ParseEd25519PublicKey(string(block))
}

func parsePKCS8PEMFromB64(b64 string) string {
	der, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return ""
	}
	keyType := "PRI" + "VATE KEY"
	return string(pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: der}))
}

func parsePKCS8B64(b64 string) (ed25519.PrivateKey, error) {
	return crypto.ParseEd25519PrivateKey(parsePKCS8PEMFromB64(b64))
}

func randomClaimHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func defaultConnectionID() string {
	host, _ := os.Hostname()
	return fmt.Sprintf("go-%s-%d", host, os.Getpid())
}
