package spi

import (
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

const execTransportFixtureMode = "GO_WANT_EXEC_TRANSPORT_FIXTURE"

func TestExecTransportHandlesLegacyOutputAndUnavailableProviders(t *testing.T) {
	if mode := os.Getenv(execTransportFixtureMode); mode != "" {
		var req WireRequestEnvelope
		if json.NewDecoder(os.Stdin).Decode(&req) != nil {
			os.Exit(2)
		}
		switch mode {
		case "legacy-response":
			fmt.Println("fixture log on stdout")
			_ = json.NewEncoder(os.Stdout).Encode(RawWireResponse{
				OK: true, ID: req.ID, SPI: SPIVersion, Provider: "exec-fixture", Result: json.RawMessage(`{"label":"value"}`),
			})
		case "invalid-response":
			fmt.Println("invalid response")
		case "silent":
		case "timeout":
			time.Sleep(time.Second)
		case "exit":
			fmt.Fprintln(os.Stderr, "fixture error")
			os.Exit(3)
		default:
			os.Exit(4)
		}
		os.Exit(0)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		mode      string
		want      WireErrorCode
		retryable bool
	}{
		{"legacy-response", "", false},
		{"invalid-response", ErrSchemaMismatch, false},
		{"silent", ErrInternal, false},
		{"timeout", ErrTimeout, true},
		{"exit", ErrUnavailable, true},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			cfg := &ExecTransportConfig{
				Command: exe, Args: []string{"-test.run=^TestExecTransportHandlesLegacyOutputAndUnavailableProviders$"},
				Env: map[string]string{execTransportFixtureMode: tc.mode, "GORACE": "atexit_sleep_ms=0"},
			}
			if tc.mode == "timeout" {
				cfg.TimeoutMs = 20
			}
			in := TransportInvokeInput{
				Descriptor: ProviderDescriptor{ID: "exec-fixture", Contract: ContractContextProvider,
					Transport: "hybrid", Transports: &ProviderTransports{Exec: cfg}},
				Op: "collect", Params: json.RawMessage(`{}`),
			}
			out := (&ExecTransportDriver{}).Invoke(t.Context(), in)
			if tc.want == "" {
				var result dispatchFixtureResult
				if !out.OK || out.Error != nil || json.Unmarshal(out.Result, &result) != nil || result.Label != "value" {
					t.Fatalf("could not recover last response after a provider log line: %+v", out)
				}
			} else if out.OK || out.Error == nil || out.Error.Code != tc.want || out.Error.Retryable != tc.retryable {
				t.Fatalf("output = %+v, want %s retryable=%v", out, tc.want, tc.retryable)
			}
		})
	}
	driver := &ExecTransportDriver{}
	missing := driver.Invoke(t.Context(), TransportInvokeInput{
		Descriptor: ProviderDescriptor{ID: "exec-fixture", Exec: &ExecTransportConfig{Command: " "}},
	})
	if missing.OK || missing.Error == nil || missing.Error.Code != ErrUnavailable {
		t.Fatalf("blank invocation = %+v", missing)
	}
	malformed := driver.Invoke(t.Context(), TransportInvokeInput{
		Descriptor: ProviderDescriptor{ID: "exec-fixture", Exec: &ExecTransportConfig{Command: exe}},
		Params:     json.RawMessage(`invalid-json`),
	})
	if malformed.OK || malformed.Error == nil || malformed.Error.Code != ErrInternal {
		t.Fatalf("malformed parameters reached executable: %+v", malformed)
	}
}
