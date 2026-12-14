package errors

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
)

func TestADEErrorPortability(t *testing.T) {
	if got := Classify(nil); got.Code != "internal" || got.Retryable {
		t.Fatal(got)
	}
	for _, tc := range []struct {
		err      error
		code     string
		category Category
		retry    bool
	}{
		{os.ErrNotExist, "ENOENT", CategoryNotFound, false},
		{os.ErrExist, "EEXIST", CategoryConflict, false},
		{os.ErrPermission, "EACCES", CategoryAuth, false},
		{context.DeadlineExceeded, "ETIMEDOUT", CategoryTransient, true},
		{&net.OpError{Op: "read", Err: errors.New("closed")}, "network", CategoryTransient, true},
		{errors.New("Timeout waiting"), "network", CategoryTransient, true},
		{errors.New("connection REFUSED"), "network", CategoryTransient, true},
		{errors.New("Connection reset by peer"), "network", CategoryTransient, true},
		{errors.New("unexpected failure"), "internal", CategoryInternal, false},
	} {
		t.Run(tc.err.Error(), func(t *testing.T) {
			wrapped := fmt.Errorf("adapter: %w", tc.err)
			meta := Classify(wrapped)
			if meta.Code != tc.code || meta.Category != tc.category || IsRetryable(wrapped) != tc.retry || meta.CLIExit != CLIExitError || meta.MCPCode != MCPServerError {
				t.Fatal(meta)
			}
			response := FormatJSON(wrapped)
			if len(response) != 3 || response["ok"] != false || response["code"] != tc.code || response["message"] != wrapped.Error() {
				t.Fatal(response)
			}
		})
	}
}

func TestADEErrorCatalogAndExtensions(t *testing.T) {
	var missing *BusError
	if missing.Error() != "" || missing.Unwrap() != nil || HasCode(missing, "usage") {
		t.Fatal("typed nil reported an error")
	}
	for code, want := range Catalog {
		err := New(code, "example")
		if err.Code != code || err.Retryable != want.Retryable || err.Category != want.Category || Classify(err) != want {
			t.Errorf("classification mismatch for %s", code)
		}
	}
	err := New("", "failed", "example")
	if err.Code != "internal" || err.Details != "example" {
		t.Fatal(err)
	}
	usage := FormatUsage("unknown %s", "item")
	if usage.CLIExit != CLIExitUsage || usage.MCPCode != MCPInvalidParams || usage.Error() != "unknown item" {
		t.Fatal(usage)
	}
	nested := Wrap("usage", "bad argument", os.ErrNotExist)
	outer := fmt.Errorf("handler: %w", nested)
	if !errors.Is(outer, os.ErrNotExist) || !HasCode(outer, "usage") || HasCode(outer, "network") || Classify(outer) != Catalog["usage"] {
		t.Fatal("typed category lost")
	}
	if payload := FormatJSON(outer); len(payload) != 3 || payload["message"] != "bad argument" || payload["ok"] != false || payload["code"] != "usage" {
		t.Fatal(payload)
	}
	fallback := Classify(&BusError{Code: "fixture"})
	if fallback.Category != CategoryInternal || fallback.MCPCode != MCPServerError || fallback.CLIExit != CLIExitError || fallback.Code != "fixture" {
		t.Fatal(fallback)
	}
	custom := &BusError{Code: "fixture", CLIExit: CLIExitPartial, MCPCode: -32003, Category: CategoryExtension, Retryable: true}
	if got := Classify(custom); got.Category != custom.Category || !got.Retryable || got.CLIExit != custom.CLIExit || got.MCPCode != custom.MCPCode {
		t.Fatal(got)
	}
}
