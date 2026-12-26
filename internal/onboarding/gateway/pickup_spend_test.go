package gateway

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPickupConcurrentSpendAllowsExactlyOneWinner(t *testing.T) {
	root := privateRoot(t)
	const login = "guest1"
	secret := rand.Text() + rand.Text()
	if err := os.WriteFile(filepath.Join(root.Name(), "broker.env"), []byte("NATS_PASS_GUEST1="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h := &pickup{
		host:      "bus.example.ts.net",
		authority: "bus.example.ts.net:8443",
		root:      root,
		validate: func(_ context.Context, _ netip.Addr) (binding, error) {
			return binding{
				Login:    login,
				Device:   device{StableID: "node-stable-1"},
				Deadline: time.Now().Add(time.Hour),
			}, nil
		},
		issued: func(l string) bool { return l == login },
	}

	const concurrency = 16
	start := make(chan struct{})
	var okCount atomic.Int32
	var notFoundCount atomic.Int32
	var wg sync.WaitGroup
	for range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			req := httptest.NewRequest(http.MethodPost, "https://bus.example.ts.net:8443/pickup", nil)
			req.Host = "bus.example.ts.net:8443"
			req.RemoteAddr = "100.64.0.2:44321"
			req.TLS = &tls.ConnectionState{ServerName: "bus.example.ts.net"}
			req.Header.Set("X-Agent-Bus-Claim", login)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			switch rec.Code {
			case http.StatusOK:
				if rec.Body.String() != secret {
					t.Errorf("unexpected secret body")
				}
				okCount.Add(1)
			case http.StatusNotFound:
				notFoundCount.Add(1)
			default:
				t.Errorf("unexpected status %d", rec.Code)
			}
		}()
	}
	close(start)
	wg.Wait()

	if okCount.Load() != 1 || notFoundCount.Load() != concurrency-1 {
		t.Fatalf("expected strictly 1 winner and %d 404s, got ok=%d notFound=%d",
			concurrency-1, okCount.Load(), notFoundCount.Load())
	}
}
