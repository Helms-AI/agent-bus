package natsutil

import (
	"testing"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

func TestGuestConnectionRejectsUnpinnedEndpoints(t *testing.T) {
	const pinned = "tls://127.0.0.1:1"
	env := map[string]string{"AGENT_BUS_INVITE_SERVER": pinned}
	for _, cfg := range []ClientConfig{
		{Servers: []string{"tls://127.0.0.1:2"}},
		{Servers: []string{pinned, "tls://127.0.0.1:2"}},
		{Servers: []string{pinned}, TLS: &TLSClientConfig{Insecure: true}},
	} {
		cfg.PasswordEnv = "AGENT_BUS_INVITE_TEAM_PASSWORD"
		if _, err := OpenNats(t.Context(), cfg, env); !buserr.HasCode(err, "bad_config") {
			t.Fatalf("expected rejection before dialing, got %v", err)
		}
	}
}
