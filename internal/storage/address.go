package storage

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"strings"
	"time"
)

// Everything with an Agent Bus address has one folder:
//
//	v1/<city>/<kind>/<address>/<_section>/<log>/<file>
//
// Two different addresses never share a folder, and neither do two logs:
//   - Names keep a-z, 0-9 and "-". Any other byte becomes "_" and two hexadecimal digits, so the
//     original name can be read back, and names that differ only in capitals stay apart on every disk.
//   - Section names start with "_" and a letter after f, so no address can produce one.
//   - A log's identity changes when a namespace is created again, so new messages never meet old ones.

const layoutVersion = "v1"

// Sections of an address.
const (
	Messages  = "_messages"
	Room      = "_room"
	Snapshots = "_snapshots"
	Server    = "_server"
)

// RoomFolder is the folder of a room. "--" in a room's name separates the parts of its address.
func RoomFolder(city, room string) string {
	parts := strings.Split(room, "--")
	for i := range parts {
		parts[i] = encode(parts[i])
	}
	address := strings.Join(parts, "/")
	if len(address) > 600 {
		address = digest(room)
	}
	return path.Join(layoutVersion, encode(city), "rooms", address)
}

// AgentFolder is the folder of an agent or a person.
func AgentFolder(city, agent string) string {
	return path.Join(layoutVersion, encode(city), "agents", encode(agent))
}

// BusFolder is the folder of the bus itself.
func BusFolder(city string) string { return path.Join(layoutVersion, encode(city), "bus") }

// LogID names one event log for good. IDs sort by the time that the log was created.
func LogID(stream string, created time.Time) string {
	created = created.UTC()
	sum := sha256.Sum256([]byte(stream + "\n" + created.Format(time.RFC3339Nano)))
	return created.Format("20060102t150405z") + "-" + hex.EncodeToString(sum[:8])
}

func encode(name string) string {
	if name == "" {
		return "_-"
	}
	var b strings.Builder
	for i := range len(name) {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
			b.WriteString(hex.EncodeToString([]byte{c}))
		}
	}
	// Disks limit a name to 255 bytes. A longer one becomes its fingerprint.
	if b.Len() > 200 {
		return digest(name)
	}
	return b.String()
}

func digest(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "_x" + hex.EncodeToString(sum[:])
}
