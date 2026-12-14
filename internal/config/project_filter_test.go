package config

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

func TestProjectLayerAllowsOnlyBoundedPreferences(t *testing.T) {
	allowed, ignored := FilterProjectLayer(map[string]any{
		"poll_ms":    json.Number("1000"),
		"limits":     map[string]any{"max_body_bytes": int64(1048576), "unrelated": 1},
		"rooms":      map[string]any{"max_open": 1000, "name_prefix": "review", "private_by_default": false},
		"adapters":   map[string]any{"nats": map[string]any{"servers": []string{"example.test"}}, "slack": "other"},
		"wire_codec": "other",
		"registry":   true,
	})
	want := map[string]any{
		"poll_ms": float64(1000),
		"limits":  map[string]any{"max_body_bytes": float64(1048576)},
		"rooms":   map[string]any{"max_open": float64(1000), "name_prefix": "review"},
	}
	if !reflect.DeepEqual(allowed, want) {
		t.Fatalf("filtered layer: %#v, want %#v", allowed, want)
	}
	slices.Sort(ignored)
	if want := []string{
		"adapters.nats.servers", "adapters.slack", "limits.unrelated", "registry", "rooms.private_by_default", "wire_codec",
	}; !slices.Equal(ignored, want) {
		t.Fatalf("ignored keys: %v, want %v", ignored, want)
	}
}

func TestProjectLayerDiscardsEntireMalformedOrEmptyGroups(t *testing.T) {
	for _, fields := range []struct {
		input map[string]any
		want  []string
	}{
		{map[string]any{"poll_ms": 999, "limits": true, "rooms": 1, "adapters": []string{}}, []string{"adapters", "limits", "poll_ms", "rooms"}},
		{map[string]any{"poll_ms": false, "limits": map[string]any{"max_body_bytes": 0}, "rooms": map[string]any{"max_open": 1.5, "name_prefix": "with spaces"}}, []string{"limits.max_body_bytes", "poll_ms", "rooms.max_open", "rooms.name_prefix"}},
		{map[string]any{"limits": map[string]any{"max_body_bytes": 1048577}, "rooms": map[string]any{"max_open": 1001}}, []string{"limits.max_body_bytes", "rooms.max_open"}},
	} {
		got, ignored := FilterProjectLayer(fields.input)
		slices.Sort(ignored)
		if len(got) != 0 || !slices.Equal(ignored, fields.want) {
			t.Fatalf("invalid group retained or not reported: %v, %v", got, ignored)
		}
	}
}
