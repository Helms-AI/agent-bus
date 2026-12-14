package spi

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

type rejectedOperationParams struct{}
type rejectedOperationResult struct{}

func TestProviderServerPreservesValidationAndOperationErrors(t *testing.T) {
	server := NewProviderServer(ContractAgentMessaging, ContractAgentMessagingVersion, "validated-fixture")
	RegisterOp(server, "denied", func(context.Context, rejectedOperationParams, WireRequestContext) (rejectedOperationResult, *WireError) {
		return rejectedOperationResult{}, &WireError{Code: ErrPermissionDenied, Message: "fixture action denied"}
	})
	RegisterOp(server, "encode", func(context.Context, rejectedOperationParams, WireRequestContext) (dispatchFixtureParams, *WireError) {
		return dispatchFixtureParams{Reject: true}, nil
	})
	for _, tc := range []struct {
		name, op string
		params   json.RawMessage
		want     WireErrorCode
	}{
		{"missing op", "", nil, ErrInvalidRequest},
		{"unknown op", "absent", nil, ErrUnsupportedOp},
		{"wrong param type", "denied", json.RawMessage(`"wrong"`), ErrInvalidParams},
		{"denied by handler", "denied", json.RawMessage(`null`), ErrPermissionDenied},
		{"invalid operation result", "encode", nil, ErrInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply := server.HandleEnvelope(t.Context(), WireRequestEnvelope{Op: tc.op, Params: tc.params})
			if reply.ID != "req" || reply.OK || reply.SPI != SPIVersion || reply.Provider != "validated-fixture" ||
				reply.Error == nil || reply.Error.Code != tc.want || reply.Error.Retryable || reply.Error.Error() == "" {
				t.Fatalf("validation response = %+v, want %s", reply, tc.want)
			}
		})
	}
	var noError *WireError
	if noError.Error() != "" {
		t.Fatal("nil wire error must be empty")
	}
}

func TestSPIPathPrecedenceAndDescriptorFiles(t *testing.T) {
	home, xdg, explicit := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	env := EnvFromOS()
	if env["HOME"] != home || ResolveHomeDir(env) != home {
		t.Fatal("snapshot did not preserve isolated home")
	}
	if got := ResolveHomeDir(map[string]string{"USERPROFILE": home}); got != home {
		t.Fatalf("profile home = %q", got)
	}
	config := map[string]string{"HOME": home, "XDG_CONFIG_HOME": xdg}
	if got := ResolveSPIHome(config); got != filepath.Join(xdg, "harness-spi") {
		t.Fatalf("XDG SPI home = %q", got)
	}
	config["HARNESS_SPI_HOME"] = explicit
	if got := DefaultSocketPath(config); got != filepath.Join(explicit, "run", "agent-bus-messaging.sock") {
		t.Fatalf("explicit SPI home lost precedence: %q", got)
	}
	if got := ResolveSPIHome(map[string]string{"HOME": home}); got != filepath.Join(home, ".config", "harness-spi") {
		t.Fatalf("default SPI home = %q", got)
	}
	if ExpandTilde("~", config) != home || ExpandTilde(`~\local`, config) != filepath.Join(home, "local") {
		t.Fatal("home marker did not expand using configured home")
	}

	if runtime.GOOS == "windows" {
		return
	}
	file := filepath.Join(explicit, "provider.json")
	if err := WriteJSONAtomic(file, ProviderDescriptor{ID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(explicit, "linked-provider.json")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", filepath.Join(explicit, "missing"), explicit, link} {
		if result := CheckDescriptorPermissions(path); result.OK || result.Reason == "" {
			t.Errorf("accepted unsafe descriptor %q: %+v", path, result)
		}
	}
	if result := CheckDescriptorPermissions(file); !result.OK {
		t.Fatalf("isolated descriptor rejected: %+v", result)
	}
}
