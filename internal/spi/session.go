package spi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	bindingEnv                       = "HARNESS_SPI_SESSION_BINDING"
	sessionSkew                      = 60_000
	maxActiveProofs                  = 65536
	errSessionMismatch WireErrorCode = "SESSION_MISMATCH"
)

// SessionSocket scopes a provider to the harness session that launched it.
// The registry contains only the base path. The key never crosses the socket.
func SessionSocket(base string, env map[string]string) (string, error) {
	key := env[bindingEnv]
	if _, err := hex.DecodeString(key); err != nil || len(key) != 64 || key != strings.ToLower(key) || base == "" {
		return "", fmt.Errorf("session IPC requires a socket path and a fresh 32-byte HARNESS_SPI_SESSION_BINDING in lowercase hex")
	}
	digest := sha256.Sum256([]byte(key))
	return base + "." + hex.EncodeToString(digest[:8]), nil
}

func proof(key, contract, op, trace string, params []byte) []byte {
	mac := hmac.New(sha256.New, []byte(key))
	for _, part := range []string{contract, op, trace} {
		mac.Write([]byte(part))
		mac.Write([]byte{'\n'})
	}
	// JavaScript transmits literal punctuation while encoding/json escapes
	// HTML-sensitive characters and line separators. Authenticate the same
	// bytes either way, preserving the exact payload passed to the handler.
	var normalized bytes.Buffer
	json.HTMLEscape(&normalized, params)
	mac.Write(normalized.Bytes())
	return mac.Sum(nil)
}

func signSessionRequest(in *TransportInvokeInput) {
	var nonce [16]byte
	rand.Read(nonce[:])
	in.Context.TraceID = fmt.Sprintf("%d_%x", time.Now().UnixMilli(), nonce)
	in.Context.SessionBinding = hex.EncodeToString(proof(in.Env[bindingEnv], in.Descriptor.Contract, in.Op, in.Context.TraceID, in.Params))
}

type sessionGuard struct {
	key     string
	mu      sync.Mutex
	seen    map[string]int64
	sweepAt int64
}

// ServeSessionSocket accepts only requests from a caller with the same binding.
func (s *ProviderServer) ServeSessionSocket(ctx context.Context, base string, env map[string]string) error {
	path, err := SessionSocket(base, env)
	if err != nil {
		return err
	}
	bound := *s
	bound.guard = &sessionGuard{key: env[bindingEnv], seen: make(map[string]int64)}
	return bound.ServeUnixSocket(ctx, path)
}

func (g *sessionGuard) check(req WireRequestEnvelope, now int64) *WireError {
	mismatch := &WireError{Code: errSessionMismatch, Message: "missing or invalid session proof"}
	trace := req.Context.TraceID
	ms, nonce, ok := strings.Cut(trace, "_")
	if !ok || len(nonce) != 32 || len(ms) != 13 || len(req.Context.SessionBinding) != 64 ||
		strings.ContainsAny(req.Op, "\r\n") {
		return mismatch
	}
	if _, err := hex.DecodeString(nonce); err != nil {
		return mismatch
	}
	sent, err := strconv.ParseInt(ms, 10, 64)
	if err != nil || sent < now-sessionSkew || sent > now+sessionSkew {
		return mismatch
	}
	got, err := hex.DecodeString(req.Context.SessionBinding)
	if err != nil || !hmac.Equal(proof(g.key, req.Contract, req.Op, trace, req.Params), got) {
		return mismatch
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if now >= g.sweepAt {
		for id, expiry := range g.seen {
			if expiry < now {
				delete(g.seen, id)
			}
		}
		g.sweepAt = now + 1000
	}
	if _, seen := g.seen[trace]; seen || len(g.seen) >= maxActiveProofs {
		return &WireError{Code: ErrPermissionDenied, Message: "session proof already used or replay cache full"}
	}
	g.seen[trace] = sent + sessionSkew
	return nil
}

// Unknown messaging operations are treated as writes until explicitly classified.
func messagingWrite(contract, op string) bool {
	if contract != ContractAgentMessaging {
		return false
	}
	switch op {
	case "status", "spi.ping", "inbox", "rooms", "peers", "outstanding", "webhook-verify":
		return false
	}
	return true
}
