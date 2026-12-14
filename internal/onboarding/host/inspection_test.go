package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInspectDistinguishesUnconfiguredDamagedAndStoppedHosts(t *testing.T) {
	c := example(t)
	unconfigured, err := c.Inspect()
	if err != nil || unconfigured.State != "unconfigured" || unconfigured.Ready {
		t.Fatalf("unconfigured inspection: %+v, %v", unconfigured, err)
	}
	if err := privateDir(c.StateDir, true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(c.file("guests.json"), []byte("malformed"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(); err == nil {
		t.Fatal("invalid inventory returned a valid status")
	}
	inventory := inventory{Host: c}
	if err := save(c.file("guests.json"), inventory); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(); err == nil {
		t.Fatal("missing credentials returned a valid status")
	}
	pass := make(credentials)
	inventory.generate(pass)
	if err := inventory.commit(pass, nil); err != nil {
		t.Fatal(err)
	}
	stopped, err := c.Inspect()
	if err != nil || stopped.State != "configured" || stopped.Ready {
		t.Fatalf("stopped inspection: %+v, %v", stopped, err)
	}
	for _, guest := range []Guest{
		{Login: "guest", Agents: []string{"different"}},
		{Login: "guest", Agents: []string{"guest"}},
	} {
		if _, err := c.AddGuest(t.Context(), guest, false); err == nil {
			t.Fatalf("stopped host accepted addition: %+v", guest)
		}
	}
}

func TestHostChangeCancellationAndActivationFailureReleaseUpdateGuard(t *testing.T) {
	c := example(t)
	if err := privateDir(c.StateDir, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	never := func(context.Context, options, inventory) error {
		t.Error("activation ran without a current update")
		return nil
	}
	opts := options{login: "guest", agents: "reviewer", apply: true}
	if _, err := c.change(ctx, opts, never); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled host change: %v", err)
	}
	guard := c.file(".update")
	if err := os.Mkdir(guard, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.change(t.Context(), opts, never); err == nil {
		t.Fatal("concurrent update acquired the guard")
	}
	if err := os.Remove(guard); err != nil {
		t.Fatal(err)
	}
	failed := errors.New("fixture activation unavailable")
	if _, err := c.change(t.Context(), opts, func(context.Context, options, inventory) error {
		return failed
	}); !errors.Is(err, failed) {
		t.Fatalf("activation failure: %v", err)
	}
	if _, err := os.Stat(guard); !os.IsNotExist(err) {
		t.Fatalf("failed update retained its guard: %v", err)
	}
	planned, err := c.change(t.Context(), options{login: "guest", agents: "reviewer"}, never)
	if err != nil || planned.State != "planned" || planned.Ready {
		t.Fatalf("retry plan: %+v, %v", planned, err)
	}
	if _, err := os.Stat(filepath.Join(c.StateDir, "guests.json")); !os.IsNotExist(err) {
		t.Fatalf("failed activation or dry run published guest state: %v", err)
	}
}
