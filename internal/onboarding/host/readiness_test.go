package host

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHostModesRejectAmbiguousOrOutOfScopeArguments(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--config", "fixture.json", "--apply", "--serve"},
		{"--config", "fixture.json", "--serve", "--login", "guest"},
		{"--config", "fixture.json", "--status", "--login", "guest"},
		{"--config", "fixture.json", "--agents", "guest-agent"},
		{"--config", "fixture.json", "room", "list"},
		{"--config", "fixture.json", "--as", "owner"},
		{"--config", "fixture.json", "--login", "guest", "--as", "owner", "room", "list"},
	} {
		if _, err := parse(args); err == nil {
			t.Fatalf("ambiguous or incomplete host command was accepted: %q", args)
		}
	}
	for _, args := range [][]string{
		{"--config", "fixture.json", "--dry-run", "--login", "guest"},
		{"--config", "fixture.json", "--as", "owner", "room", "list"},
	} {
		if _, err := parse(args); err != nil {
			t.Fatalf("valid host command rejected: %q, %v", args, err)
		}
	}
}

func TestHostReadinessRequiresARecentPrivateMarkerAndConsistentInventory(t *testing.T) {
	c := example(t)
	if err := privateDir(c.file(".serving"), true); err != nil {
		t.Fatal(err)
	}
	marker := c.file(".serving", "ready")
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if c.ready() {
		t.Fatal("directory counted as readiness marker")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for _, at := range []time.Time{now.Add(time.Minute), now.Add(-time.Minute)} {
		if err := os.Chtimes(marker, at, at); err != nil {
			t.Fatal(err)
		}
		if c.ready() {
			t.Fatal("stale or future marker counted as host readiness")
		}
	}
	if err := os.Chtimes(marker, now, now); err != nil {
		t.Fatal(err)
	}
	if !c.ready() {
		t.Fatal("recent local marker was ignored")
	}
	if _, err := c.AddGuest(t.Context(), Guest{Login: "guest", Agents: []string{"guest"}}, false); err == nil {
		t.Fatal("marker alone permitted additions without provisioned inventory")
	}

	credentialPath := c.file("broker.env")
	if err := os.WriteFile(credentialPath, []byte("retained fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.plan(options{}); err == nil {
		t.Fatal("incomplete inventory was treated as fresh state")
	}
	contents, err := os.ReadFile(credentialPath)
	if err != nil || string(contents) != "retained fixture" {
		t.Fatalf("incomplete state was modified: %v", err)
	}
	other := c
	other.Name = "different"
	if err := save(filepath.Join(c.StateDir, "guests.json"), inventory{Host: other}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.plan(options{}); err == nil {
		t.Fatal("plan accepted inventory started from another host descriptor")
	}
}
