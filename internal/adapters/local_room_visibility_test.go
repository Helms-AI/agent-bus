package adapters

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestLocalRoomVisibilityAfterLeaveAndAdminArchive(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	open := func(agent string) *LocalAdapter {
		t.Helper()
		adapter, err := NewLocalAdapter(LocalOptions{Agent: agent, Root: root, Admins: []string{"admin"}})
		if err != nil {
			t.Fatal(err)
		}
		return adapter
	}
	owner, guest, outsider, admin := open("owner"), open("guest"), open("outsider"), open("admin")
	const room = "private-review"
	if _, err := owner.CreateRoom(ctx, CreateRoomInput{Name: room, Private: true}); err != nil {
		t.Fatal(err)
	}

	if visible, err := outsider.VisibleRoom(ctx, room); err != nil || visible != nil {
		t.Fatalf("private room should be undiscoverable to outsiders: %+v (%v)", visible, err)
	}
	if visible, err := outsider.VisibleRoom(ctx, "absent"); err != nil || visible != nil {
		t.Fatalf("absent room should look like an inaccessible room: %+v (%v)", visible, err)
	}
	if _, err := outsider.Members(ctx, room); !buserr.HasCode(err, "not_member") {
		t.Fatalf("outsider membership request: %v", err)
	}
	if _, err := outsider.Join(ctx, room); !buserr.HasCode(err, "not_invited") {
		t.Fatalf("outsider join: %v", err)
	}
	if _, err := outsider.Invite(ctx, room, []string{"guest"}); !buserr.HasCode(err, "not_member") {
		t.Fatalf("outsider invite: %v", err)
	}
	if _, err := outsider.Leave(ctx, room); !buserr.HasCode(err, "no_room") {
		t.Fatalf("outsider leave: %v", err)
	}
	if _, err := outsider.ArchiveRoom(ctx, room); !buserr.HasCode(err, "forbidden") {
		t.Fatalf("outsider archive: %v", err)
	}
	if roster, err := admin.Members(ctx, room); err != nil || len(roster) != 1 || roster[0].Address != "owner" {
		t.Fatalf("administrator cannot inspect private roster: %+v (%v)", roster, err)
	}

	invited, err := owner.Invite(ctx, room, []string{"guest", "owner"})
	if err != nil || !slices.Equal(invited, []InviteOutcome{
		{Address: "guest", Status: "invited"}, {Address: "owner", Status: "already_member"},
	}) {
		t.Fatalf("invite did not distinguish new invitees and existing members: %+v (%v)", invited, err)
	}
	if _, err := guest.Join(ctx, room); err != nil {
		t.Fatal(err)
	}
	if _, err := guest.Leave(ctx, room); err != nil {
		t.Fatal(err)
	}
	if listed, err := guest.ListRooms(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("former member still discovers private room: %+v (%v)", listed, err)
	}

	memberDir := filepath.Join(root, "rooms", room, "members")
	if err := os.WriteFile(filepath.Join(memberDir, "incomplete.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(memberDir, "ignore.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(memberDir, "README"), []byte("ignore"), 0o600); err != nil {
		t.Fatal(err)
	}
	roster, err := owner.Members(ctx, room)
	if err != nil || len(roster) != 2 || roster[0].Address != "guest" || roster[0].Status != "left" || roster[1].Address != "owner" {
		t.Fatalf("roster lost its history or picked up unrelated files: %+v (%v)", roster, err)
	}

	archived, err := admin.ArchiveRoom(ctx, room)
	if err != nil || archived.State != "archived" || archived.ArchivedAt == nil {
		t.Fatalf("administrator archive failed: %+v (%v)", archived, err)
	}
	repeated, err := admin.ArchiveRoom(ctx, room)
	if err != nil || repeated.ArchivedAt == nil || *repeated.ArchivedAt != *archived.ArchivedAt {
		t.Fatalf("archiving twice changed the archive timestamp: %+v (%v)", repeated, err)
	}
	if _, err := owner.Invite(ctx, room, []string{"guest"}); !buserr.HasCode(err, "room_archived") {
		t.Fatalf("archived invite: %v", err)
	}
	if _, err := guest.Join(ctx, room); !buserr.HasCode(err, "room_archived") {
		t.Fatalf("archived join: %v", err)
	}
	if open, err := admin.ListRooms(ctx, "open"); err != nil || len(open) != 0 {
		t.Fatalf("archived room appears in open list: %+v (%v)", open, err)
	}
	if list, err := admin.ListRooms(ctx, "archived"); err != nil || len(list) != 1 || list[0].Name != room {
		t.Fatalf("archived room absent from administrator archive list: %+v (%v)", list, err)
	}
}
