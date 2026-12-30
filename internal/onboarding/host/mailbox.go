package host

import (
	"errors"
	"net"
	"reflect"

	"github.com/Helms-AI/agent-bus/internal/invitation"
)

// RoomMailbox references a single provisioned guest and never caches login material.
type RoomMailbox struct {
	config Config
	login  string
	ca     string
}

var errRoomMailbox = errors.New("dedicated guest unavailable")

// OpenRoomMailbox accepts only the host's own advertised broker and a dedicated guest.
func (c Config) OpenRoomMailbox(broker, login string) (RoomMailbox, error) {
	_, port, err := net.SplitHostPort(c.Listen)
	if err != nil || broker != "tls://"+net.JoinHostPort(c.ServerName, port) || !validName(login) {
		return RoomMailbox{}, errRoomMailbox
	}
	ca, _, err := invitation.ReadPublicCA(c.file("certs", "ca.pem"))
	if err != nil {
		return RoomMailbox{}, errRoomMailbox
	}
	m := RoomMailbox{c, login, ca}
	if _, err = m.current(); err != nil {
		return RoomMailbox{}, errRoomMailbox
	}
	return m, nil
}

// PublicCA identifies the broker reviewed when the gateway was started.
func (m RoomMailbox) PublicCA() string { return m.ca }

// Read only committed host state. Never use room-specific agents or multi-agent logins.
func (m RoomMailbox) current() (credentials, error) {
	c := m.config
	if privateDir(c.StateDir, false) != nil {
		return nil, errRoomMailbox
	}
	data, err := privateRead(c.file("guests.json"))
	var state struct {
		inventory
		RoomAgents []struct {
			Login string `json:"login"`
			Room  string `json:"room"`
		} `json:"room_agents,omitempty"`
	}
	if err != nil || decode(data, &state) != nil || !reflect.DeepEqual(c, state.Host) {
		return nil, errRoomMailbox
	}
	for _, agent := range state.RoomAgents {
		if agent.Login == m.login || agent.Room == "" {
			return nil, errRoomMailbox
		}
	}
	// Include room agents only in inventory validation and credential accounting.
	guests := state.Guests
	for _, agent := range state.RoomAgents {
		state.Guests = append(state.Guests, Guest{Login: agent.Login, Agents: []string{agent.Login}})
	}
	if state.validate() != nil {
		return nil, errRoomMailbox
	}
	for _, guest := range guests {
		if guest.Login == m.login && len(guest.Agents) == 1 {
			ca, _, err := invitation.ReadPublicCA(c.file("certs", "ca.pem"))
			if err != nil || ca != m.ca {
				return nil, errRoomMailbox
			}
			return state.passwords()
		}
	}
	return nil, errRoomMailbox
}

// Encode revalidates the room and guest immediately before a verified delivery.
func (m RoomMailbox) Encode(namespace, room, login string, encode func(string) ([]byte, error)) ([]byte, error) {
	if namespace != m.config.Namespace || room != m.config.Room || login != m.login {
		return nil, errRoomMailbox
	}
	current, err := m.current()
	if err != nil {
		return nil, errRoomMailbox
	}
	return encode(current[login])
}
