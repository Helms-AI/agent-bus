package tlsutil

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultReloadInterval is the fallback mtime polling cadence for CertReloader.Start.
const DefaultReloadInterval = 60 * time.Second

// CertReloader holds a live TLS server certificate behind an atomic pointer so
// active listeners can rotate certificates without dropping existing connections.
// On any reload error (unreadable file, malformed PEM, key mismatch, or expired
// certificate), the previous valid certificate stays active.
type CertReloader struct {
	certPath     string
	keyPath      string
	current      atomic.Pointer[tls.Certificate]
	onWarn       func(error)
	pollInterval time.Duration
	now          func() time.Time

	mu          sync.Mutex
	lastCertMod time.Time
	lastKeyMod  time.Time
	started     bool
}

// NewCertReloader loads and validates the initial TLS certificate/key pair.
// It fails if the initial pair is unreadable, malformed, mismatched, or expired.
func NewCertReloader(certPath, keyPath string, onWarn func(error)) (*CertReloader, error) {
	if strings.TrimSpace(certPath) == "" || strings.TrimSpace(keyPath) == "" {
		return nil, errors.New("tlsutil: certPath and keyPath are required")
	}
	r := &CertReloader{
		certPath:     certPath,
		keyPath:      keyPath,
		onWarn:       onWarn,
		pollInterval: DefaultReloadInterval,
		now:          time.Now,
	}
	cert, certMod, keyMod, err := r.loadCandidate()
	if err != nil {
		return nil, err
	}
	r.current.Store(cert)
	r.lastCertMod = certMod
	r.lastKeyMod = keyMod
	return r, nil
}

// Reload validates the certificate/key pair on disk and atomically swaps it in.
// On any error, the previously loaded valid certificate remains active and onWarn
// is notified with a scrubbed error.
func (r *CertReloader) Reload() error {
	r.mu.Lock()
	defer r.mu.Unlock()

	cert, certMod, keyMod, err := r.loadCandidate()
	if err != nil {
		scrubbed := scrubReloadError(err)
		if r.onWarn != nil {
			r.onWarn(scrubbed)
		}
		return scrubbed
	}
	r.current.Store(cert)
	r.lastCertMod = certMod
	r.lastKeyMod = keyMod
	return nil
}

// GetCertificate implements tls.Config.GetCertificate using an atomic pointer load.
func (r *CertReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := r.current.Load()
	if cert == nil {
		return nil, errors.New("tlsutil: no certificate loaded")
	}
	return cert, nil
}

// Start launches an optional background mtime watcher (default 60s) that calls
// Reload whenever the certificate or key file modification time changes. It stops
// automatically when ctx is cancelled. Calling Start more than once is a no-op.
func (r *CertReloader) Start(ctx context.Context) {
	r.mu.Lock()
	if r.started {
		r.mu.Unlock()
		return
	}
	r.started = true
	interval := r.pollInterval
	if interval <= 0 {
		interval = DefaultReloadInterval
	}
	r.mu.Unlock()

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if r.filesModified() {
					_ = r.Reload()
				}
			}
		}
	}()
}

func (r *CertReloader) filesModified() bool {
	certInfo, err1 := os.Stat(r.certPath)
	keyInfo, err2 := os.Stat(r.keyPath)
	if err1 != nil || err2 != nil {
		return false
	}
	r.mu.Lock()
	changed := !certInfo.ModTime().Equal(r.lastCertMod) || !keyInfo.ModTime().Equal(r.lastKeyMod)
	r.mu.Unlock()
	return changed
}

func (r *CertReloader) loadCandidate() (*tls.Certificate, time.Time, time.Time, error) {
	certInfo, err := os.Stat(r.certPath)
	if err != nil {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: stat cert: %w", err)
	}
	keyInfo, err := os.Stat(r.keyPath)
	if err != nil {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: stat key: %w", err)
	}
	pair, err := tls.LoadX509KeyPair(r.certPath, r.keyPath)
	if err != nil {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: load key pair: %w", err)
	}
	if len(pair.Certificate) == 0 {
		return nil, time.Time{}, time.Time{}, errors.New("tlsutil: certificate chain is empty")
	}
	leaf := pair.Leaf
	if leaf == nil {
		parsed, parseErr := x509.ParseCertificate(pair.Certificate[0])
		if parseErr != nil {
			return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: parse leaf certificate: %w", parseErr)
		}
		leaf = parsed
		pair.Leaf = parsed
	}
	nowFn := r.now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	if now.After(leaf.NotAfter) {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: certificate expired at %s", leaf.NotAfter.UTC().Format(time.RFC3339))
	}
	if now.Before(leaf.NotBefore) {
		return nil, time.Time{}, time.Time{}, fmt.Errorf("tlsutil: certificate not valid until %s", leaf.NotBefore.UTC().Format(time.RFC3339))
	}
	return &pair, certInfo.ModTime(), keyInfo.ModTime(), nil
}

func scrubReloadError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	// Never echo raw PEM blocks if a wrapped parser error ever included input text.
	if idx := strings.Index(msg, "-----BEGIN "); idx >= 0 {
		msg = strings.TrimSpace(msg[:idx]) + " [REDACTED]"
	}
	return errors.New(msg)
}
