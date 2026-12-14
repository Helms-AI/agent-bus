package host

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestFirstGuestInventoryFailureLeavesNoPrivateCredentials(t *testing.T) {
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := Config{Owner: "owner", StateDir: state}
	proposed := inventory{Host: cfg, Guests: []Guest{{Login: "guest", Agents: []string{"guest"}}}}
	pass := make(credentials)
	proposed.generate(pass)

	// A directory at the commit point causes the final rename to fail, after staging
	// the credential file. The directory must survive each failed attempt.
	target := filepath.Join(state, "guests.json")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := proposed.commit(pass, nil); err == nil {
		t.Fatal("initial inventory publication unexpectedly succeeded")
	}
	credentialPath := filepath.Join(state, "broker.env")
	if _, err := os.Stat(credentialPath); !os.IsNotExist(err) {
		t.Fatalf("failed first publication retained credential file: %v", err)
	}

	if files, err := filepath.Glob(filepath.Join(state, ".stage-*")); err != nil || len(files) != 0 {
		t.Fatalf("temporary private state was left behind: %v, %v", files, err)
	}
}

func TestPrivateCredentialLedgerRejectsMalformedRecords(t *testing.T) {
	state := t.TempDir()
	current := inventory{Host: Config{Owner: "owner", StateDir: state}}
	passwords := make(credentials)
	current.generate(passwords)
	valid := current.encodePasswords(passwords)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"no assignment", []byte("malformed")},
		{"invalid encoding", bytes.Replace(valid, []byte(passwords["owner"]), []byte("pz"+passwords["owner"][2:]), 1)},
		{"duplicate assignment", append(bytes.Clone(valid), valid...)},
		{"unexpected credential", append(bytes.Clone(valid), []byte("EXTRA="+passwords["owner"]+"\n")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := replace(filepath.Join(state, "broker.env"), tc.data); err != nil {
				t.Fatal(err)
			}
			result, err := current.passwords()
			if result != nil || err == nil {
				t.Fatal("malformed credential file was accepted")
			}
		})
	}
}
