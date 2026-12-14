package bus

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/spi"
)

type adeDirectoryInput interface {
	spi.MessagingRoomsParams | spi.MessagingPeersParams | spi.MessagingWebhookVerifyParams
}
type adeDirectoryOutput interface {
	spi.MessagingRoomsResult | spi.MessagingPeersResult | spi.MessagingWebhookVerifyResult
}

func adeDirectoryRequest[P adeDirectoryInput](t *testing.T, h *MultiContractSPIHandler, op string, params P) spi.RawWireResponse {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	request := spi.WireRequestEnvelope{SPI: spi.SPIVersion, ID: "ade-" + op, Contract: spi.ContractAgentMessaging, Op: op, Params: raw}
	res := h.HandleEnvelope(t.Context(), request)
	if res.ID != request.ID || res.SPI != request.SPI || res.Provider != "agent-bus" {
		t.Fatalf("uncorrelated %s response: %q %q %q", op, res.ID, res.SPI, res.Provider)
	}
	return res
}

func adeDirectoryCall[R adeDirectoryOutput, P adeDirectoryInput](t *testing.T, h *MultiContractSPIHandler, op string, params P) R {
	t.Helper()
	res := adeDirectoryRequest(t, h, op, params)
	if !res.OK || res.Error != nil {
		t.Fatalf("%s failed: %+v", op, res.Error)
	}
	var value R
	if err := json.Unmarshal(res.Result, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func TestADEMessagingConfiguration(t *testing.T) {
	// Construction alone must not connect or create a project.
	defaults := NewMultiContractSPIHandler(SPIProviderOptions{})
	cwd, err := os.Getwd()
	if err != nil || defaults.opts.CWD != cwd || defaults.opts.Env == nil || defaults.opts.Transport != "exec" {
		t.Fatal("missing host defaults")
	}
	if defaults.ServerFor("") != defaults.ServerFor(spi.ContractAgentMessaging) {
		t.Fatal("missing default messaging contract")
	}
	home := t.TempDir()
	path := filepath.Join(home, "bus.json")
	env := map[string]string{"HOME": home, "AGENT_BUS_CONFIG": path}
	local := NewMultiContractSPIHandler(SPIProviderOptions{CWD: home, Env: env, Transport: "ipc"})
	status := messageCall[spi.MessagingStatusResult](t, local, "status", spi.MessagingStatusParams{})
	if status.Connected || status.Identity != nil || status.Endpoint != "" || status.Transport != "ipc" {
		t.Fatalf("unexpected initial status: %+v", status)
	}
	rooms := adeDirectoryCall[spi.MessagingRoomsResult](t, local, "rooms", spi.MessagingRoomsParams{})
	peers := adeDirectoryCall[spi.MessagingPeersResult](t, local, "peers", spi.MessagingPeersParams{})
	if rooms.Rooms == nil || peers.Peers == nil || len(rooms.Rooms)+len(peers.Peers) != 0 {
		t.Fatal("empty directory must use arrays")
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) > 0 {
		t.Fatalf("discovery wrote to the home directory: %v %v", entries, err)
	}
	if err := os.Mkdir(filepath.Join(home, "profiles"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "profiles", "desk.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	env["AGENT_BUS_PROFILE"] = "desk"
	if !local.hasConfig() {
		t.Fatal("profile-only installation was invisible")
	}
	override := NewMultiContractSPIHandler(SPIProviderOptions{CWD: home, Env: env, Profile: "unavailable"})
	if override.hasConfig() {
		t.Fatal("missing explicit profile silently fell back to the environment")
	}
	delete(env, "AGENT_BUS_PROFILE")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	status = messageCall[spi.MessagingStatusResult](t, local, "status", spi.MessagingStatusParams{})
	if status.Connected || status.Identity != nil || status.Endpoint != "" {
		t.Fatalf("invalid configuration reported a connection: %+v", status)
	}
	for _, result := range []spi.RawWireResponse{
		adeDirectoryRequest(t, local, "rooms", spi.MessagingRoomsParams{}),
		adeDirectoryRequest(t, local, "peers", spi.MessagingPeersParams{}),
	} {
		if result.OK || result.Error == nil || result.Error.Code != spi.ErrUnavailable || !result.Error.Retryable {
			t.Fatalf("expected retryable configuration failure: %+v", result.Error)
		}
	}
}

func TestADEMessagingRoomsAndPeers(t *testing.T) {
	for _, transport := range []string{"local", "jetstream"} {
		t.Run(transport, func(t *testing.T) {
			fixture := conversationPeerFactory(t, transport == "jetstream")
			owner, guest, other := fixture("owner"), fixture("reviewer"), fixture("observer")
			ctx := t.Context()
			bc, err := owner.openContext(ctx, false)
			if err != nil {
				t.Fatal(err)
			}
			defer bc.Close()
			private := false
			for _, input := range []adapters.CreateRoomInput{{Name: "notes", Purpose: "Review changes"}, {Name: "draft"}, {Name: "archive"}} {
				if _, err := bc.Router.Rooms.Create(ctx, input, &private); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := bc.Router.Rooms.Archive(ctx, "archive"); err != nil {
				t.Fatal(err)
			}
			room := "notes"
			observer := messageCall[spi.MessagingStatusResult](t, other, "status", spi.MessagingStatusParams{})
			if _, err := bc.Router.Rooms.Invite(ctx, room, []string{observer.Endpoint}); err != nil {
				t.Fatal(err)
			}
			guestPeer := joinSPIConversation(t, room, guest, false)
			current := adeDirectoryCall[spi.MessagingRoomsResult](t, owner, "rooms", spi.MessagingRoomsParams{})
			if len(current.Rooms) != 2 || current.Rooms[0].ID != "draft" || current.Rooms[0].Topic != nil {
				t.Fatalf("active rooms: %+v", current.Rooms)
			}
			notes := current.Rooms[1]
			if notes.Name == nil || *notes.Name != room || notes.Topic == nil || *notes.Topic != "Review changes" || notes.CreatedAt == nil || *notes.CreatedAt == "" {
				t.Fatalf("missing room metadata: %+v", notes)
			}
			all := adeDirectoryCall[spi.MessagingRoomsResult](t, owner, "rooms", spi.MessagingRoomsParams{IncludeArchived: true, Limit: 1})
			if len(all.Rooms) != 1 || all.Rooms[0].ID != "archive" {
				t.Fatalf("archive inclusion/limit: %+v", all.Rooms)
			}
			members := adeDirectoryCall[spi.MessagingPeersResult](t, owner, "peers", spi.MessagingPeersParams{Room: &room, Status: " ALL "})
			if len(members.Peers) != 2 {
				t.Fatalf("an invite is not membership: %+v", members.Peers)
			}
			for _, peer := range members.Peers {
				if peer.ID == observer.Endpoint || peer.Name == nil || peer.Harness == nil || *peer.Harness != "cli" || peer.Status != spi.PeerOnline || !slices.Equal(peer.Rooms, []string{room}) {
					t.Fatalf("participant: %+v", peer)
				}
			}
			if !slices.ContainsFunc(members.Peers, func(p spi.AgentMessagingPeer) bool { return p.ID == guestPeer.address }) {
				t.Fatalf("joined guest not discoverable: %v", members.Peers)
			}
			limited := adeDirectoryCall[spi.MessagingPeersResult](t, owner, "peers", spi.MessagingPeersParams{Limit: 1})
			if len(limited.Peers) != 1 || len(limited.Peers[0].Rooms) != 0 {
				t.Fatalf("unscoped peer limit: %+v", limited.Peers)
			}
			missing := "missing"
			response := adeDirectoryRequest(t, owner, "peers", spi.MessagingPeersParams{Room: &missing})
			if response.OK || response.Error == nil || response.Error.Code != spi.ErrUnavailable || response.Error.Retryable {
				t.Fatalf("missing room should fail without retry: %+v", response)
			}
		})
	}
}

func TestADEMessagingOfflineAndViewing(t *testing.T) {
	alpha, beta := conversationPeers(t, false)
	ctx := t.Context()
	before := time.Now().Add(-time.Duration(identity.DefaultLeaseTTLMS)*time.Millisecond - time.Minute)
	expired, err := Open(ctx, OpenOptions{CWD: beta.opts.CWD, Env: beta.opts.Env, Now: func() time.Time { return before }})
	if err != nil {
		t.Fatal(err)
	}
	defer expired.Close()
	for _, status := range []string{"offline", "online", ""} {
		got := adeDirectoryCall[spi.MessagingPeersResult](t, alpha, "peers", spi.MessagingPeersParams{Status: status})
		if len(got.Peers) != 1 {
			t.Fatalf("filter %q: %+v", status, got.Peers)
		}
		peer := got.Peers[0]
		if status == "offline" {
			if peer.ID != expired.Endpoint || peer.Status != spi.PeerOffline {
				t.Fatalf("offline session: %+v", peer)
			}
		} else if peer.ID == expired.Endpoint || peer.Status != spi.PeerOnline {
			t.Fatalf("expired session listed online: %+v", peer)
		}
	}
	opts := alpha.opts
	opts.Env = maps.Clone(opts.Env)
	opts.Env["AGENT_BUS_ACTOR_KIND"] = "operator"
	opts.Env["AGENT_BUS_OPERATOR_HANDLE"] = "observer"
	opts.Env["AGENT_BUS_OPERATOR_NAME"] = "Observer"
	opts.Env["AGENT_BUS_SESSION_ID"] = "observer-session"
	operator := NewMultiContractSPIHandler(opts)
	view, err := operator.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	defer view.Close()
	if got := view.messagingActorKind(); got != spi.MessagingOperator {
		t.Fatalf("expected active operator, got %q", got)
	}
	if err := view.Identity.SetPresence(ctx, identity.PresenceViewing, "notes"); err != nil {
		t.Fatal(err)
	}
	if got := view.messagingActorKind(); got != "" {
		t.Fatalf("viewing session advertised a mailbox role %q", got)
	}
	if err := os.WriteFile(filepath.Join(view.Config.Root(), "service.json"), []byte(`{"running":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	status := messageCall[spi.MessagingStatusResult](t, operator, "status", spi.MessagingStatusParams{})
	if !status.Connected || status.Identity == nil || *status.Identity != view.Endpoint || status.ActorKind != "" {
		t.Fatalf("unexpected viewer status: %+v", status)
	}
	unbound := Context{Identity: &identity.Session{}, Endpoint: "unbound"}
	if unbound.messagingActorKind() != "" {
		t.Fatal("unbound identity got a role")
	}
}

func TestADEMessagingWebhookVerification(t *testing.T) {
	home := t.TempDir()
	env := map[string]string{"HOME": home}
	provider := NewMultiContractSPIHandler(SPIProviderOptions{CWD: home, Env: env})
	for _, params := range []spi.MessagingWebhookVerifyParams{{Payload: "event"}, {Signature: "missing"}} {
		response := adeDirectoryRequest(t, provider, "webhook-verify", params)
		if response.OK || response.Error == nil || response.Error.Code != spi.ErrInvalidParams {
			t.Fatalf("accepted incomplete event: %+v", response)
		}
	}
	verify := func(p spi.MessagingWebhookVerifyParams) spi.MessagingWebhookVerifyResult {
		t.Helper()
		return adeDirectoryCall[spi.MessagingWebhookVerifyResult](t, provider, "webhook-verify", p)
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	payload := `{"event":"review"}`
	const fixture = "disposable test value"
	mac := hmac.New(sha256.New, []byte(fixture))
	mac.Write([]byte(stamp + "." + payload))
	ref := "  FIXTURE_SIGNING  "
	params := spi.MessagingWebhookVerifyParams{Payload: payload, Signature: "sha256=" + hex.EncodeToString(mac.Sum(nil)), SecretRef: &ref}
	if got := verify(params); got.Valid || got.Reason == nil || got.KeyID != nil {
		t.Fatalf("missing key result: %+v", got)
	}
	env["FIXTURE_SIGNING"] = fixture
	env["AGENT_BUS_WEBHOOK_SECRET"] = "other fixture value"
	params.Headers = map[string]string{"x-agent-bus-timestamp": " " + stamp + " "}
	valid := verify(params)
	if !valid.Valid || valid.VerifiedAt == nil || valid.KeyID == nil || *valid.KeyID != "FIXTURE_SIGNING" {
		t.Fatalf("named key verification: %+v", valid)
	}
	if _, err := time.Parse(time.RFC3339Nano, *valid.VerifiedAt); err != nil {
		t.Fatal(err)
	}
	older := "1"
	params.Timestamp = &older
	if got := verify(params); got.Valid || got.VerifiedAt != nil {
		t.Fatal("timestamp header overrode explicit timestamp")
	}
	params.Timestamp = nil
	params.SecretRef = nil
	if got := verify(params); got.Valid {
		t.Fatal("unexpected fallback to named key")
	}
}

func TestADEMessagingCachedDirectory(t *testing.T) {
	// A room transport can be absent while the local state store still has
	// historical room metadata from a previous installation.
	peer := conversationPeerFactory(t, false)("owner")
	env := peer.opts.Env
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(`{"agent":"owner","routes":["local"],"adapters":{"local":{"type":"local"}},"rooms":{"adapters":["detached"]}}`), 0600); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(env["AGENT_BUS_ROOT"], "state", "rooms")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{
		"notes":  `{"name":"notes","state":"open","subject":"Reviewed","purpose":"Fallback","members":["owner","",false,"reviewer"]}`,
		"before": `{"state":"open","purpose":"Incomplete record"}`,
		"draft":  `{"name":"draft","state":"open","subject":"","purpose":"Fallback","created_at":""}`,
		"new":    `{"name":"new","state":"open"}`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name+".json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	result := adeDirectoryCall[spi.MessagingRoomsResult](t, peer, "rooms", spi.MessagingRoomsParams{})
	if len(result.Rooms) != 3 {
		t.Fatalf("cached room names: %+v", result.Rooms)
	}
	draft, empty, notes := result.Rooms[0], result.Rooms[1], result.Rooms[2]
	if draft.ID != "draft" || draft.Topic == nil || *draft.Topic != "Fallback" || draft.CreatedAt != nil {
		t.Fatalf("empty subject fallback: %+v", draft)
	}
	if empty.ID != "new" || empty.Topic != nil || empty.MemberCount != nil {
		t.Fatalf("unexpected defaults: %+v", empty)
	}
	if notes.ID != "notes" || notes.Topic == nil || *notes.Topic != "Reviewed" || notes.MemberCount == nil || *notes.MemberCount != 2 ||
		!slices.Equal(notes.Members, []string{"owner", "reviewer"}) {
		t.Fatalf("typed membership and subject: %+v", notes)
	}
	// A broken cache should surface an unavailable response instead of looking
	// like an empty room list.
	if err := os.Rename(dir, dir+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("unavailable"), 0600); err != nil {
		t.Fatal(err)
	}
	failed := adeDirectoryRequest(t, peer, "rooms", spi.MessagingRoomsParams{})
	if failed.OK || failed.Error == nil || failed.Error.Code != spi.ErrUnavailable || !failed.Error.Retryable {
		t.Fatalf("cache read error: %+v", failed.Error)
	}
}
