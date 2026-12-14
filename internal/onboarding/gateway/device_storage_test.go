//go:build unix

package gateway

import (
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"sync"
	"testing"
)

func TestRegistryRejectsUnreadableOrMismatchedDeviceBindings(t *testing.T) {
	root := privateRoot(t)
	want := sample()
	key := bindingPath(want.Device.StableID)
	var directory fakeDirectory
	directory.user.Node = want.Device
	directory.user.UserProfile.ID = want.Device.User
	directory.user.UserProfile.LoginName = "visitor@example.test"
	r := registry{root: root, directory: directory}
	ip := want.Device.Addresses[0].Addr()
	req := pairRequest{login: "guest", account: directory.user.UserProfile.LoginName, device: want.Device.Name, address: ip}
	for _, tc := range []struct {
		name string
		mode os.FileMode
		data []byte
	}{
		{"damaged JSON", 0o600, []byte("{")},
		{"oversized file", 0o600, make([]byte, 16385)},
		{"readable by other users", 0o644, []byte("{}")},
		{"wrong stable device", 0o600, marshalBinding(t, binding{Login: "guest", Device: device{StableID: "another"}})},
		{"invalid login", 0o600, marshalBinding(t, binding{Login: "invalid login", Device: want.Device})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := root.WriteFile(key, tc.data, tc.mode); err != nil {
				t.Fatal(err)
			}
			defer root.Remove(key)
			if _, err := r.load(want.Device.StableID); !errors.Is(err, denied) {
				t.Fatalf("invalid stored device loaded: %v", err)
			}
			if _, err := r.verify(t.Context(), ip); !errors.Is(err, denied) {
				t.Fatalf("invalid stored device verified: %v", err)
			}
			if _, created, err := r.pair(t.Context(), req); created || !errors.Is(err, denied) {
				t.Fatalf("invalid stored device could be silently replaced: created=%t, %v", created, err)
			}
		})
	}
	if want.Device.allowed(netip.Addr{}) {
		t.Fatal("unparsed address was accepted")
	}
}

func marshalBinding(t *testing.T, value binding) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestCompetingDevicePairingHasOneWinnerAndNoStaleReservation(t *testing.T) {
	root := privateRoot(t)
	g := sample()
	var directory fakeDirectory
	directory.user.Node = g.Device
	directory.user.UserProfile.ID = g.Device.User
	directory.user.UserProfile.LoginName = "visitor@example.test"
	r := registry{root: root, directory: directory}
	type result struct {
		login   string
		created bool
		err     error
	}
	results := make(chan result, 2)
	var requests sync.WaitGroup
	for _, login := range []string{"guest", "other"} {
		requests.Go(func() {
			req := pairRequest{login: login, account: directory.user.UserProfile.LoginName, device: g.Device.Name,
				address: g.Device.Addresses[0].Addr(), apply: true}
			_, created, err := r.pair(t.Context(), req)
			results <- result{login: login, created: created, err: err}
		})
	}
	requests.Wait()
	close(results)
	var winner string
	for result := range results {
		if result.created {
			if winner != "" || result.err != nil {
				t.Fatalf("multiple successful pair registrations: %+v", result)
			}
			winner = result.login
		} else {
			if result.err == nil {
				t.Fatal("competing login received a binding")
			}
			if _, err := root.Stat("devices/" + result.login + ".owner"); !os.IsNotExist(err) {
				t.Fatalf("losing registration retained a reservation: %v", err)
			}
		}
	}
	final, err := r.load(g.Device.StableID)
	if winner == "" || err != nil || final.Login != winner {
		t.Fatalf("stored binding did not match the sole winner: %v", err)
	}
}
