package identity

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

// addressSuffixLen is how much of the session ID ends every address.
const addressSuffixLen = 10

// localSelection is a session whose private key is stored on this device.
type localSelection struct {
	key       string // file name of the local binding, without its extension
	principal string
	row       *DirRow
}

// selectLocalAddress finds the local session that owns an address. The caller
// needs its private key and a verified directory entry, so naming an address
// can never take over another session's mailbox.
func selectLocalAddress(ctx context.Context, dir Directory, root, deviceID, address string) (*localSelection, error) {
	notHeld := errors.New("unknown_sender", fmt.Sprintf("this device does not hold the key for address %q", address))
	folder := filepath.Join(root, "identity", "device", "sessions")
	entries, err := os.ReadDir(folder)
	if os.IsNotExist(err) {
		return nil, notHeld
	}
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		key, isBinding := strings.CutSuffix(entry.Name(), ".json")
		if !isBinding || !entry.Type().IsRegular() {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(folder, entry.Name()))
		if err != nil {
			return nil, err
		}
		var bind localSessionBinding
		if json.Unmarshal(raw, &bind) != nil || bind.Priv == "" || bind.Cert.Session == "" {
			continue
		}
		id := crypto.SHA256Hex([]byte(bind.Cert.Session))
		if !strings.HasSuffix(address, "-"+id[:addressSuffixLen]) {
			continue
		}
		record, err := dir.Read(ctx, "sessions."+id)
		if err != nil {
			return nil, err
		}
		if record == nil {
			continue
		}
		row, err := parseAndVerifyDirRow(record)
		if err != nil {
			return nil, err
		}
		if row == nil || row.Data.ID != id || row.Data.Address != address ||
			row.Cert.Session != bind.Cert.Session || row.DeviceID != deviceID {
			continue
		}
		selection := &localSelection{key: key, row: row}
		if row.Cert.Principal != nil {
			selection.principal = *row.Cert.Principal
		}
		return selection, nil
	}
	return nil, notHeld
}
