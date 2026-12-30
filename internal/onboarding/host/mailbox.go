package host

import (
	"errors"
	"net"
	"reflect"
	"slices"

	"github.com/Helms-AI/agent-bus/internal/envelope"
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

type mailboxDelivery struct {
	material string
	peers    []string
}

// Read the credential and peer names from one committed inventory. Only a
// dedicated guest can receive a grant, even when other agents can send to it.
func (m RoomMailbox) current() (mailboxDelivery, error) {
	var empty mailboxDelivery
	c := m.config
	if privateDir(c.StateDir, false) != nil {
		return empty, errRoomMailbox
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
		return empty, errRoomMailbox
	}
	peers := c.local()
	dedicated := false
	for _, guest := range state.Guests {
		if guest.Login == m.login && len(guest.Agents) == 1 {
			dedicated = true
		}
		peers = append(peers, guest.Agents...)
	}
	// Validate all logins, but only share names assigned to this room.
	for _, agent := range state.RoomAgents {
		if !envelope.RoomRe.MatchString(agent.Room) {
			return empty, errRoomMailbox
		}
		if agent.Room == c.Room {
			peers = append(peers, agent.Login)
		}
		state.Guests = append(state.Guests, Guest{Login: agent.Login, Agents: []string{agent.Login}})
	}
	if !dedicated || state.validate() != nil {
		return empty, errRoomMailbox
	}
	ca, _, err := invitation.ReadPublicCA(c.file("certs", "ca.pem"))
	if err != nil || ca != m.ca {
		return empty, errRoomMailbox
	}
	current, err := state.passwords()
	if err != nil {
		return empty, errRoomMailbox
	}
	slices.Sort(peers)
	return mailboxDelivery{material: current[m.login], peers: peers}, nil
}

// MailboxEncoder receives the dedicated guest credential and public mailbox names.
type MailboxEncoder func(material string, peers []string) ([]byte, error)

// Encode revalidates the room and guest immediately before a verified delivery.
func (m RoomMailbox) Encode(namespace, room, login string, encode MailboxEncoder) ([]byte, error) {
	if namespace != m.config.Namespace || room != m.config.Room || login != m.login {
		return nil, errRoomMailbox
	}
	current, err := m.current()
	if err != nil {
		return nil, errRoomMailbox
	}
	return encode(current.material, current.peers)
}
