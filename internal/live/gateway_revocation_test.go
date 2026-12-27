package live

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestLiveHelloTimeoutTightenedTo5s(t *testing.T) {
	if helloTimeout != 5*time.Second {
		t.Fatalf("helloTimeout = %v, want 5s", helloTimeout)
	}
}

func TestLiveRevocationDisconnectsSubSecond(t *testing.T) {
	// Set CheckEvery very high (30s) so the test proves event-driven revocation,
	// not the 5s fallback ticker.
	f := newFixture(t, false, func(o *Options) {
		o.CheckEvery = 30 * time.Second
	})
	f.room(t, "ops", false)
	pass, secret := f.allow(t, "codex", false, "ops")
	a := f.connect(t, secret, 0)

	start := time.Now()
	if err := f.passes.Revoke(pass.ID); err != nil {
		t.Fatalf("Revoke: %v", err)
	}

	// Attempt to send 50ms after revoke; it must be refused (or connection closed).
	time.Sleep(50 * time.Millisecond)
	_ = a.conn.Write(t.Context(), websocket.MessageText, []byte(`{"op":"send","id":"after-revoke","room":"ops","marker":"PROGRESS","subject":"Late","body":"Should not commit."}`))

	select {
	case code := <-a.closed:
		elapsed := time.Since(start)
		if code != closeUnauthorized {
			t.Fatalf("closed with %d, want %d", code, closeUnauthorized)
		}
		if elapsed > time.Second {
			t.Fatalf("revocation disconnect took %v, want < 1s", elapsed)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("revoked pass connection did not close within 1s")
	}
}

func TestLivePreHelloIPRateLimitProtectsSlots(t *testing.T) {
	f := newFixture(t, false, func(o *Options) {
		o.MaxConnections = 1
	})
	f.room(t, "ops", false)

	// Flood requests from IP A until 429 Too Many Requests is returned.
	got429 := false
	for range 30 {
		req := httptest.NewRequest(http.MethodGet, Path, nil)
		req.RemoteAddr = "198.51.100.10:54321"
		rec := httptest.NewRecorder()
		f.gateway.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 Too Many Requests when flooding handshakes from one IP")
	}

	// A different IP must still be able to connect and use the 1 available slot.
	_, secret := f.allow(t, "codex", false, "ops")
	a := f.connect(t, secret, 0)
	if a.ready.Address == "" {
		t.Fatalf("second IP failed to connect: %+v", a.ready)
	}
}
