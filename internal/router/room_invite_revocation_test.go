package router

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
)

func TestRoomInviteRefusedWhenInviterRemovedFromAdmins(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := identity.NewFileDirectory(filepath.Join(root, "identities"))

	adminAlpha := newLocalRoomRouter(t, root, "agent-alpha", dir)
	beta := newLocalRoomRouter(t, root, "agent-beta", dir)

	// Configure agent-alpha as a room admin on both routers at invite time.
	adminAlpha.RawConfig["rooms"] = map[string]any{"admins": []any{"agent-alpha"}}
	beta.RawConfig["rooms"] = map[string]any{"admins": []any{"agent-alpha"}}

	priv := true
	if _, err := adminAlpha.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "admin-only-room",
		Purpose: "Admin-governed private room",
		Private: true,
	}, &priv); err != nil {
		t.Fatalf("create room: %v", err)
	}
	if _, err := adminAlpha.Rooms.Invite(ctx, "admin-only-room", []string{"agent-beta"}); err != nil {
		t.Fatalf("invite beta: %v", err)
	}

	// Verify invite record stamped issued_by + inviter_was_admin.
	members, err := adminAlpha.Rooms.Members(ctx, "admin-only-room")
	if err != nil {
		t.Fatalf("members: %v", err)
	}
	var found *adapters.RoomMember
	for i := range members {
		if members[i].Address == beta.Self {
			found = &members[i]
			break
		}
	}
	if found == nil || found.IssuedBy == nil || found.IssuedBy.Actor != adminAlpha.Self || found.IssuedBy.DeviceKeyFP != adminAlpha.Identity.Device || !found.InviterWasAdmin {
		t.Fatalf("expected stamped issued_by + inviter_was_admin on invite record, got %+v", found)
	}

	// Remove agent-alpha from rooms.admins before beta redeems the invite.
	beta.RawConfig["rooms"] = map[string]any{"admins": []any{"agent-carol"}}

	_, err = beta.Rooms.Join(ctx, "admin-only-room")
	if !buserr.HasCode(err, "inviter_revoked") {
		t.Fatalf("expected inviter_revoked when inviter removed from rooms.admins, got %v", err)
	}
	if be, ok := buserr.AsBusError(err); !ok || be.Category != buserr.CategoryAuth {
		t.Fatalf("expected CategoryAuth for inviter_revoked, got %+v", be)
	}
}

func TestRoomInviteRefusedWhenInviterDeviceKeyRevoked(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := identity.NewFileDirectory(filepath.Join(root, "identities"))

	alpha := newLocalRoomRouter(t, root, "agent-alpha", dir)
	beta := newLocalRoomRouter(t, root, "agent-beta", dir)

	priv := true
	if _, err := alpha.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "revoked-device-room",
		Purpose: "Device key revocation test",
		Private: true,
	}, &priv); err != nil {
		t.Fatalf("create room: %v", err)
	}
	if _, err := alpha.Rooms.Invite(ctx, "revoked-device-room", []string{"agent-beta"}); err != nil {
		t.Fatalf("invite beta: %v", err)
	}

	// Revoke alpha's device key fingerprint before beta redeems the invite.
	beta.RawConfig["rooms"] = map[string]any{
		"revoked_device_keys": []any{alpha.Identity.Device},
	}

	_, err := beta.Rooms.Join(ctx, "revoked-device-room")
	if !buserr.HasCode(err, "inviter_revoked") {
		t.Fatalf("expected inviter_revoked when inviter device key revoked, got %v", err)
	}
}

func TestRoomInviteLegacyWithoutIssuedByRemainsValid(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	dir := identity.NewFileDirectory(filepath.Join(root, "identities"))

	alpha := newLocalRoomRouter(t, root, "agent-alpha", dir)
	beta := newLocalRoomRouter(t, root, "agent-beta", dir)

	priv := true
	if _, err := alpha.Rooms.Create(ctx, adapters.CreateRoomInput{
		Name:    "legacy-invite-room",
		Purpose: "Legacy invite compatibility",
		Private: true,
	}, &priv); err != nil {
		t.Fatalf("create room: %v", err)
	}

	// Write a legacy member invite file with NO issued_by field.
	memberPath := filepath.Join(root, "local", "rooms", "legacy-invite-room", "members", beta.Self+".json")
	legacyJSON, _ := json.Marshal(map[string]any{
		"address":    beta.Self,
		"status":     "invited",
		"at":         "2026-06-01T12:00:00.000Z",
		"invited_by": alpha.Self,
	})
	if err := os.WriteFile(memberPath, legacyJSON, 0o600); err != nil {
		t.Fatalf("write legacy invite: %v", err)
	}

	if _, err := beta.Rooms.Join(ctx, "legacy-invite-room"); err != nil {
		t.Fatalf("expected legacy invite without issued_by to remain valid, got %v", err)
	}
}
