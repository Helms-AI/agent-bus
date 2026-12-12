package updater

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// Serve the release fixture in memory and delay only the archive body, after
// response headers have already arrived. Virtual time keeps this deterministic.
type delayedRelease struct {
	handler  http.Handler
	delay    time.Duration
	metadata []time.Duration
	binaries int
}

func (r *delayedRelease) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	r.handler.ServeHTTP(w, req)
	resp := w.Result()
	if strings.HasPrefix(req.URL.Path, "/assets/agent-bus_") {
		r.binaries++
		resp.Body = &delayedBody{ReadCloser: resp.Body, ctx: req.Context(), wait: r.delay}
	} else {
		deadline, _ := req.Context().Deadline()
		r.metadata = append(r.metadata, time.Until(deadline))
	}
	return resp, nil
}

type delayedBody struct {
	io.ReadCloser
	ctx  context.Context
	wait time.Duration
}

func (b *delayedBody) Read(p []byte) (int, error) {
	if b.wait > 0 {
		select {
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		case <-time.After(b.wait):
			b.wait = 0
		}
	}
	return b.ReadCloser.Read(p)
}

func TestUpdateDownloadDeadlines(t *testing.T) {
	const release = "9.9.0"
	fix := startMockGitHubReleases(t, release, []byte("signed archive"))
	work, target, env := setupUpdaterTestEnv(t, release)
	opts := Options{CWD: work, Env: env, TargetBinary: target, APIBaseURL: fix.server.URL, VerifyKeys: []ed25519.PublicKey{fix.pubKey}, Force: true}
	if _, _, _, err := resolveConfigAndPaths(&opts); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		probe := &delayedRelease{handler: fix.server.Config.Handler, delay: time.Minute}
		opts.HTTPClient.Transport = probe
		fix.tamperSig.Store(true)
		if _, err := Apply(t.Context(), opts); !buserr.HasCode(err, "update_signature") || probe.binaries != 0 {
			t.Fatal("signed checksums must be verified before downloading an archive")
		}
		fix.tamperSig.Store(false)
		fix.tamperAsset.Store(true)
		start := time.Now()
		if _, err := Apply(t.Context(), opts); !buserr.HasCode(err, "update_checksum") || time.Since(start) != time.Minute {
			t.Fatalf("a one-minute archive read must reach checksum verification: %v", err)
		}
		if len(probe.metadata) == 0 {
			t.Fatal("no metadata requested")
		}
		for _, deadline := range probe.metadata {
			if deadline != 30*time.Second {
				t.Fatalf("metadata deadline %s", deadline)
			}
		}
		probe.delay = 10 * time.Minute
		start = time.Now()
		if _, err := Apply(t.Context(), opts); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 5*time.Minute {
			t.Fatalf("archive read exceeded its bound: elapsed %s, error %v", time.Since(start), err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		start = time.Now()
		if _, err := Apply(ctx, opts); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 2*time.Second {
			t.Fatalf("caller deadline ignored: elapsed %s, error %v", time.Since(start), err)
		}
		opts.HTTPClient.Timeout = 3 * time.Second
		start = time.Now()
		if _, err := Apply(t.Context(), opts); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 3*time.Second {
			t.Fatalf("custom client deadline ignored: elapsed %s, error %v", time.Since(start), err)
		}
	})
}
