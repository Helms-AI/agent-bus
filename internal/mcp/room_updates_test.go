package mcp

import (
	"context"
	"testing"
)

func TestRoomUpdatesRequireAnActiveInbox(t *testing.T) {
	reg := NewToolRegistry()
	RegisterDefaultTools(reg, ServerOptions{CWD: t.TempDir()})
	def, ok := reg.Get("room_updates")
	if !ok || !isToolReadOnly(def) {
		t.Fatal("missing read-only room_updates capability")
	}
	_, _, err := def.Handler(context.Background(), nil, map[string]any{"room": "team", "after": "0000000000000017", "limit": float64(20)})
	if err == nil {
		t.Fatal("read an unbound operator inbox")
	}
}
