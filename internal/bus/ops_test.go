package bus

import (
	"testing"

	"github.com/Helms-AI/agent-bus/internal/config"
)

func TestParseTTLDurationUnits(t *testing.T) {
	tests := []struct {
		raw     string
		seconds float64
	}{
		{"0", 0},
		{"15", 15},
		{"2.5s", 2.5},
		{"1.5m", 90},
		{"2h", 7200},
		{"0.5d", 43200},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := ParseTTLDuration(tt.raw)
			if err != nil || got == nil || *got != tt.seconds {
				t.Fatalf("ParseTTLDuration(%q) = %v, %v; want %v seconds", tt.raw, got, err, tt.seconds)
			}
		})
	}

	if got, err := ParseTTLDuration(""); err != nil || got != nil {
		t.Fatalf("empty TTL = %v, %v; want default TTL", got, err)
	}
	for _, raw := range []string{"-1m", "m", "1w", "1h30m"} {
		if got, err := ParseTTLDuration(raw); err == nil || got != nil {
			t.Errorf("invalid TTL %q returned %v, %v", raw, got, err)
		}
	}
}

func TestFindNatsAdapterConfigOrdersEligibleNames(t *testing.T) {
	cfg := &config.Config{Raw: map[string]any{"adapters": map[string]any{
		"a-invalid": "unconfigured",
		"b-local":   map[string]any{"type": "local"},
		"nats":      map[string]any{"namespace": "primary"},
		"z-backup":  map[string]any{"type": "nats", "namespace": "backup"},
	}}}
	name, client, ok := FindNatsAdapterConfig(cfg)
	if !ok || name != "nats" || client.Namespace != "primary" {
		t.Fatalf("primary adapter = %q in namespace %q, available=%v", name, client.Namespace, ok)
	}
	adapters := cfg.Raw["adapters"].(map[string]any)
	delete(adapters, "nats")
	name, client, ok = FindNatsAdapterConfig(cfg)
	if !ok || name != "z-backup" || client.Namespace != "backup" {
		t.Fatalf("named adapter = %q in namespace %q, available=%v", name, client.Namespace, ok)
	}
	delete(adapters, "z-backup")
	for _, absent := range []*config.Config{nil, cfg} {
		if name, _, ok := FindNatsAdapterConfig(absent); name != "" || ok {
			t.Fatalf("no NATS adapter expected, got %q, available=%v", name, ok)
		}
	}
}
