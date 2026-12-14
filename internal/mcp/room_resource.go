package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/router"
)

const URIRoomMembership = "agent-bus://operator/room-membership"

type roomMembership struct {
	Name    string                `json:"name"`
	Members []adapters.RoomMember `json:"members"`
}

type roomMembershipSnapshot struct {
	Rooms []roomMembership `json:"rooms"`
}

func readRoomMembership(ctx context.Context, bc *bus.Context) (roomMembershipSnapshot, error) {
	snapshot := roomMembershipSnapshot{Rooms: []roomMembership{}}
	rooms, err := bc.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{State: "open"})
	if err != nil {
		return snapshot, err
	}
	for _, room := range rooms {
		name, ok := room["name"].(string)
		if !ok || name == "" {
			continue
		}
		members, err := bc.Router.Rooms.Members(ctx, name)
		if err != nil {
			return roomMembershipSnapshot{}, err
		}
		if members == nil {
			members = []adapters.RoomMember{}
		}
		snapshot.Rooms = append(snapshot.Rooms, roomMembership{Name: name, Members: members})
	}
	return snapshot, nil
}

func roomMembershipRevision(ctx context.Context, bc *bus.Context) (string, error) {
	snapshot, err := readRoomMembership(ctx, bc)
	if err != nil {
		return "", err
	}
	data, err := json.Marshal(snapshot)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:]), nil
}
