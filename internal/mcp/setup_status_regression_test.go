package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMCPSetupStatusReportsServiceAndExternalModes(t *testing.T) {
	cwd, root, env := setupMCPEnv(t)
	env["AGENT_BUS_DOCTOR_SKIP_PROCS"] = "1"
	server := NewServer(ServerOptions{CWD: cwd, Env: env})
	tools := workflowTool{t: t, server: server, env: env}
	const internalURL = "nats://localhost:4222"
	const externalURL = "tls://broker.example.test:4222"
	cases := []struct {
		name, broker, mode, natsMode, address, instructions string
		descriptor                                          string
		ready                                               bool
	}{
		{
			name: "running external service is draining", broker: internalURL, mode: "service", natsMode: "external",
			address: externalURL, instructions: "mode=service, nats=" + externalURL,
			descriptor: fmt.Sprintf(`{"installed":true,"running":true,"healthy":true,"draining":true,"mode":"external","nats_url":%q,"last_error":"  broker draining  "}`, externalURL),
		},
		{
			name: "installed embedded service is stopped", broker: internalURL, mode: "service", natsMode: "embedded", address: internalURL,
			instructions: "routes=nats",
			descriptor:   `{"installed":true,"running":false}`,
		},
		{
			name: "external endpoint needs no local service", broker: externalURL, mode: "external", natsMode: "external", address: externalURL,
			instructions: "mode=external, nats=" + externalURL, descriptor: `{}`, ready: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fmt.Sprintf(`{"routes":["nats"],"adapters":{"nats":{"type":"nats","servers":[%q]}}}`, tc.broker)
			if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, "service.json"), []byte(tc.descriptor), 0o600); err != nil {
				t.Fatal(err)
			}
			text := tools.success("setup_status", nil)
			var status struct {
				Mode      string `json:"mode"`
				NATSMode  string `json:"nats_mode"`
				NATSURL   string `json:"nats_url"`
				Ready     bool   `json:"ready"`
				LastError string `json:"service_last_error"`
			}
			if err := json.Unmarshal([]byte(text), &status); err != nil {
				t.Fatal(err)
			}
			if status.Mode != tc.mode || status.NATSMode != tc.natsMode || status.NATSURL != tc.address || status.Ready != tc.ready {
				t.Fatalf("unexpected mode projection: %+v", status)
			}
			if strings.Contains(tc.descriptor, "last_error") && status.LastError != "broker draining" {
				t.Fatalf("setup status did not normalize the service error: %q", status.LastError)
			}
			instructions := server.readyInstructions(env)
			if !strings.Contains(instructions, tc.instructions) {
				t.Fatalf("incorrect initialization status: %s", instructions)
			}
		})
	}
	if err := os.WriteFile(env["AGENT_BUS_CONFIG"], []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	reply := server.readyInstructions(env)
	if !strings.Contains(reply, "Transport-only inter-agent bus") || strings.Contains(reply, "nats=") {
		t.Fatalf("broken configuration returned transport-specific readiness: %s", reply)
	}
}
