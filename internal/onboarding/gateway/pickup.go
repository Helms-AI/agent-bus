package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"time"

	"github.com/Helms-AI/agent-bus/internal/enroll"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

type verifyPeer func(context.Context, netip.Addr) (binding, error)
type pickup struct {
	host, authority string
	root            *os.Root
	validate        verifyPeer
	issued          func(string) bool
	spend           enroll.SpendStore
}

func (p *pickup) spendStore() enroll.SpendStore {
	if p.spend != nil {
		return p.spend
	}
	return enroll.NewRootFileSpendStore(p.root, "devices", time.Now)
}

// Read the restricted login only after checking the caller's device and the
// host's approved inventory. No duplicate credential or bearer URL is created.
func passwordFor(root *os.Root, login string) ([]byte, error) {
	info, e := root.Lstat("broker.env")
	if e != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 4<<20 {
		return nil, denied
	}
	data, e := root.ReadFile("broker.env")
	if e != nil {
		return nil, denied
	}
	defer clear(data)
	key := []byte(natsutil.PasswordVariable(login) + "=")
	var result []byte
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if bytes.HasPrefix(line, []byte("NATS_PASS_OPS=")) {
			return nil, denied
		}
		if value, ok := bytes.CutPrefix(line, key); ok {
			if result != nil || len(value) < 24 || len(value) > 512 || bytes.ContainsAny(value, " \t\r\"'") {
				return nil, denied
			}
			result = value
		}
	}
	if result == nil {
		return nil, denied
	}
	return bytes.Clone(result), nil
}

func consumedPath(login string) string {
	return filepath.Join("devices", login+".claimed")
}

func (p *pickup) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || r.TLS == nil || r.Host != p.authority || r.TLS.ServerName != p.host || r.Header.Get("Origin") != "" || r.URL.RawQuery != "" || r.ContentLength != 0 ||
		r.Method != http.MethodPost || r.URL.Path != "/pickup" || len(r.Header.Values("X-Agent-Bus-Claim")) != 1 {
		http.NotFound(w, r)
		return
	}
	g, err := p.validate(r.Context(), peer.Addr().Unmap())
	if err != nil || !time.Now().Before(g.Deadline) || !idPattern.MatchString(g.Login) || r.Header.Get("X-Agent-Bus-Claim") != g.Login || !p.issued(g.Login) {
		http.NotFound(w, r)
		return
	}
	if _, err := p.root.Lstat(consumedPath(g.Login)); !errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	// Two-phase atomic spend: claim before reading/sending; abort if credential read fails.
	store := p.spendStore()
	receipt, err := store.ClaimOnce(r.Context(), "pickup:"+g.Login, g.Device.StableID)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	pw, err := passwordFor(p.root, g.Login)
	if err != nil {
		_ = store.Abort(r.Context(), receipt)
		http.NotFound(w, r)
		return
	}
	defer clear(pw)
	// Finalize before sending. If the response is lost, rotate the guest login.
	if err := store.Finalize(r.Context(), receipt); err != nil {
		http.NotFound(w, r)
		return
	}
	_ = exclusive(p.root, consumedPath(g.Login), time.Now().UTC().AppendFormat(nil, time.RFC3339))
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(pw)
}

func fingerprint(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
