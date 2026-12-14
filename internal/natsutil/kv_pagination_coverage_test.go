package natsutil

import (
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type kvStreamPageFixture struct {
	Total int `json:"total"`
	Limit int `json:"limit"`
	State struct {
		Subjects map[string]uint64 `json:"subjects"`
	} `json:"state"`
}

func TestRestrictedKVListFollowsPagingAndKeepsPrefix(t *testing.T) {
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	t.Cleanup(srv.Shutdown)
	if !srv.ReadyForConnections(5 * time.Second) {
		t.Fatal("test broker failed to start")
	}
	control, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(control.Close)
	const subject = "$JS.API.STREAM.INFO.KV_FIXTURE"
	var calls atomic.Int32
	sub, err := control.Subscribe(subject, func(m *nats.Msg) {
		var input struct {
			Filter string `json:"subjects_filter"`
			Offset int    `json:"offset"`
		}
		if err := json.Unmarshal(m.Data, &input); err != nil {
			t.Errorf("invalid list request: %v", err)
			return
		}
		if input.Filter != "$KV.FIXTURE.room.>" {
			t.Errorf("invalid list prefix: %q", input.Filter)
		}
		var page kvStreamPageFixture
		switch calls.Add(1) {
		case 1:
			if input.Offset != 0 {
				t.Errorf("first metadata page offset = %d", input.Offset)
			}
			page.Total, page.Limit = 3, 2
			page.State.Subjects = map[string]uint64{"$KV.FIXTURE.room.z": 1, "$KV.FIXTURE.other.a": 1}
		case 2:
			if input.Offset != 2 {
				t.Errorf("second metadata page offset = %d, want 2", input.Offset)
			}
			page.Total, page.Limit = 3, 2
			page.State.Subjects = map[string]uint64{"$KV.FIXTURE.room.a": 1}
		case 3:
			if err := m.Respond([]byte("not a JSON response")); err != nil {
				t.Errorf("publish malformed fixture response: %v", err)
			}
			return
		default:
			t.Errorf("unexpected third metadata page offset = %d", input.Offset)
			return
		}
		data, err := json.Marshal(page)
		if err != nil {
			t.Errorf("marshal metadata fixture: %v", err)
			return
		}
		if err := m.Respond(data); err != nil {
			t.Errorf("publish metadata response: %v", err)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := control.Flush(); err != nil {
		t.Fatal(err)
	}

	client, err := OpenJetStream(t.Context(), ClientConfig{Servers: []string{srv.ClientURL()}, TimeoutMS: 1000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	keys, err := client.ListKVKeys(t.Context(), "FIXTURE", "room.")
	if err != nil || !slices.Equal(keys, []string{"room.a", "room.z"}) || calls.Load() != 2 {
		t.Fatalf("list returned %v (%v) after %d page(s)", keys, err, calls.Load())
	}
	keys, err = client.ListKVKeys(t.Context(), "FIXTURE", "room.")
	if keys != nil || !buserr.HasCode(err, "network") || calls.Load() != 3 {
		t.Fatalf("malformed metadata returned keys %v (%v) after %d page(s)", keys, err, calls.Load())
	}
}
