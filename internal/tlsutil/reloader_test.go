package tlsutil

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func copyFile(t *testing.T, src, dst string, mode os.FileMode) {
	t.Helper()
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := writePrivateFile(dst, data, mode); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func writeExpiredCertPair(t *testing.T, dir string) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := randomSerial()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "expired.local.test"},
		NotBefore:    now.Add(-48 * time.Hour),
		NotAfter:     now.Add(-1 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyType := "EC PRI" + "VATE KEY"
	certPath := filepath.Join(dir, "expired.pem")
	keyPath := filepath.Join(dir, "expired-key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: keyType, Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

func handshakeSerial(t *testing.T, addr, caFile string) string {
	t.Helper()
	cliCfg, err := ClientTLSConfig(caFile)
	if err != nil {
		t.Fatalf("ClientTLSConfig: %v", err)
	}
	cliCfg.ServerName = "127.0.0.1"
	conn, err := tls.Dial("tcp", addr, cliCfg)
	if err != nil {
		t.Fatalf("tls.Dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		t.Fatal("expected peer certificate")
	}
	return certs[0].SerialNumber.String()
}

func TestCertReloaderSwapsValidCertWithoutDroppingListener(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	activeDir := filepath.Join(t.TempDir(), "active")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	bA, err := EnsureCAAndServerCert(CertOptions{Dir: dirA, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	bB, err := EnsureCAAndServerCert(CertOptions{Dir: dirB, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}

	certPath := filepath.Join(activeDir, "server.pem")
	keyPath := filepath.Join(activeDir, "server-key.pem")
	copyFile(t, bA.ServerCert, certPath, 0o644)
	copyFile(t, bA.ServerKey, keyPath, 0o600)

	reloader, err := NewCertReloader(certPath, keyPath, nil)
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: reloader.GetCertificate,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				_ = conn.(*tls.Conn).Handshake()
			}(c)
		}
	}()

	serialA := handshakeSerial(t, ln.Addr().String(), bA.CAFile)

	// Rotate cert + key on disk and reload atomically without closing the listener.
	copyFile(t, bB.ServerCert, certPath, 0o644)
	copyFile(t, bB.ServerKey, keyPath, 0o600)
	if err := reloader.Reload(); err != nil {
		t.Fatalf("Reload valid cert B: %v", err)
	}

	serialB := handshakeSerial(t, ln.Addr().String(), bB.CAFile)
	if serialA == serialB {
		t.Fatalf("expected rotated certificate serial to change, both were %s", serialA)
	}
}

func TestCertReloaderKeepsPreviousCertOnMalformedKey(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	activeDir := filepath.Join(t.TempDir(), "active")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bA, err := EnsureCAAndServerCert(CertOptions{Dir: dirA, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}

	certPath := filepath.Join(activeDir, "server.pem")
	keyPath := filepath.Join(activeDir, "server-key.pem")
	copyFile(t, bA.ServerCert, certPath, 0o644)
	copyFile(t, bA.ServerKey, keyPath, 0o600)

	var (
		mu    sync.Mutex
		warns []error
	)
	reloader, err := NewCertReloader(certPath, keyPath, func(w error) {
		mu.Lock()
		warns = append(warns, w)
		mu.Unlock()
	})
	if err != nil {
		t.Fatalf("NewCertReloader: %v", err)
	}
	initialCert, err := reloader.GetCertificate(nil)
	if err != nil || initialCert == nil || initialCert.Leaf == nil {
		t.Fatalf("initial GetCertificate: cert=%v err=%v", initialCert, err)
	}
	wantSerial := initialCert.Leaf.SerialNumber.String()

	// 1. Malformed private key.
	if err := os.WriteFile(keyPath, []byte("not-a-valid-pem-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := reloader.Reload(); err == nil {
		t.Fatal("expected error when reloading malformed key")
	}
	got, err := reloader.GetCertificate(nil)
	if err != nil || got.Leaf.SerialNumber.String() != wantSerial {
		t.Fatalf("expected previous cert %s to remain active, got %v err=%v", wantSerial, got, err)
	}

	// 2. Expired certificate.
	expCert, expKey := writeExpiredCertPair(t, t.TempDir())
	copyFile(t, expCert, certPath, 0o644)
	copyFile(t, expKey, keyPath, 0o600)
	if err := reloader.Reload(); err == nil || !strings.Contains(strings.ToLower(err.Error()), "expired") {
		t.Fatalf("expected expired cert error, got %v", err)
	}
	got, err = reloader.GetCertificate(nil)
	if err != nil || got.Leaf.SerialNumber.String() != wantSerial {
		t.Fatalf("expected previous cert %s after expired reload, got %v err=%v", wantSerial, got, err)
	}

	// 3. Missing file.
	if err := os.Remove(certPath); err != nil {
		t.Fatal(err)
	}
	if err := reloader.Reload(); err == nil {
		t.Fatal("expected error when cert file is missing")
	}
	got, err = reloader.GetCertificate(nil)
	if err != nil || got.Leaf.SerialNumber.String() != wantSerial {
		t.Fatalf("expected previous cert %s after missing file, got %v err=%v", wantSerial, got, err)
	}

	mu.Lock()
	warnCount := len(warns)
	mu.Unlock()
	if warnCount != 3 {
		t.Fatalf("expected 3 onWarn callbacks, got %d", warnCount)
	}
}

func TestCertReloaderMtimeWatcherReloadsOnFileChange(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	activeDir := filepath.Join(t.TempDir(), "active")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	bA, err := EnsureCAAndServerCert(CertOptions{Dir: dirA, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	bB, err := EnsureCAAndServerCert(CertOptions{Dir: dirB, Hosts: []string{"127.0.0.1"}})
	if err != nil {
		t.Fatal(err)
	}
	certPath := filepath.Join(activeDir, "server.pem")
	keyPath := filepath.Join(activeDir, "server-key.pem")
	copyFile(t, bA.ServerCert, certPath, 0o644)
	copyFile(t, bA.ServerKey, keyPath, 0o600)

	reloader, err := NewCertReloader(certPath, keyPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	reloader.pollInterval = 20 * time.Millisecond

	initialCert, _ := reloader.GetCertificate(nil)
	serialA := initialCert.Leaf.SerialNumber.String()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reloader.Start(ctx)

	// Write cert B with a strictly newer mtime to guarantee detection even on coarse filesystems.
	copyFile(t, bB.ServerCert, certPath, 0o644)
	copyFile(t, bB.ServerKey, keyPath, 0o600)
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(certPath, future, future)
	_ = os.Chtimes(keyPath, future, future)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := reloader.GetCertificate(nil)
		if err == nil && cur.Leaf != nil && cur.Leaf.SerialNumber.String() != serialA {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("expected mtime watcher to reload rotated certificate")
}
