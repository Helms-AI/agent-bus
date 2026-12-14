package spi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"time"
)

func TestUnixProviderShutdownClosesOpenSession(t *testing.T) {
	path := shortFixtureSocket(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	server := NewProviderServer(ContractContextProvider, ContractContextProviderVer, "fixture-provider")
	done := make(chan error, 1)
	go func() { done <- server.ServeUnixSocket(ctx, path) }()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		if file, err := os.Stat(path); err == nil && file.Mode()&os.ModeSocket != 0 && file.Mode().Perm() == 0o600 {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("provider stopped before accepting a client: %v", err)
		case <-deadline.C:
			t.Fatal("provider socket was not ready")
		case <-poll.C:
		}
	}
	conn, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := json.NewEncoder(conn).Encode(WireRequestEnvelope{
		SPI: SPIVersion, ID: "ping", Contract: ContractContextProvider, Op: "spi.ping",
	}); err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(conn)
	var response RawWireResponse
	if err := decoder.Decode(&response); err != nil || !response.OK || response.ID != "ping" {
		t.Fatalf("provider failed active session ping: %+v, %v", response, err)
	}
	cancel()
	if err := decoder.Decode(&response); !errors.Is(err, io.EOF) {
		t.Fatalf("open session did not close on provider shutdown: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("provider did not release active connection")
	}
}
