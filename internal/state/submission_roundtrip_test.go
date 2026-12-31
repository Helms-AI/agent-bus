package state

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
)

type countedJournal struct {
	nats.KeyValue
	reads int
}

func (c *countedJournal) Get(k string) (nats.KeyValueEntry, error) {
	c.reads++
	return c.KeyValue.Get(k)
}
func newCountedJournal(t *testing.T) (*countedJournal, OutboxStore) {
	t.Helper()
	broker, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go broker.Start()
	t.Cleanup(broker.Shutdown)
	if !broker.ReadyForConnections(5 * time.Second) {
		t.Fatal("broker unavailable")
	}
	js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{Servers: []string{broker.ClientURL()}, Namespace: "journal"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	kv, err := NewNatsKVRows(js, "NOTES", true)
	if err != nil {
		t.Fatal(err)
	}
	counter := &countedJournal{KeyValue: kv.kv}
	kv.kv = counter
	return counter, NewKVState(kv, "sender", nil).Outbox("sender")
}

func TestFirstSubmissionUsesClaimRevision(t *testing.T) {
	counter, box := newCountedJournal(t)
	sends := 0
	submit := func(body string) error {
		_, err := box.Submit(t.Context(), "note", body, nil, []string{"nats"}, func(_ string, _ map[string]any) (map[string]any, error) {
			sends++
			return nil, nil
		})
		return err
	}
	if err := submit("hello"); err != nil {
		t.Fatal(err)
	}
	if counter.reads != 0 {
		t.Errorf("fresh submission performed %d redundant journal reads", counter.reads)
	}
	if err := submit("hello"); err != nil {
		t.Fatal(err)
	}
	if err := submit("different"); err == nil {
		t.Fatal("submission ID accepted different intent")
	}
	if sends != 1 {
		t.Fatalf("sent %d times", sends)
	}
}

func TestConcurrentReceiptWinsOverStaleSubmission(t *testing.T) {
	counter, box := newCountedJournal(t)
	rec, err := box.Submit(t.Context(), "note", "test", nil, []string{"nats"}, func(_ string, _ map[string]any) (map[string]any, error) {
		keys, err := counter.Keys()
		if err != nil || len(keys) != 1 {
			t.Fatal("expected one durable claim", err)
		}
		entry, err := counter.Get(keys[0])
		if err != nil {
			t.Fatal(err)
		}
		var row map[string]json.RawMessage
		if err = json.Unmarshal(entry.Value(), &row); err != nil {
			t.Fatal(err)
		}
		row["destinations"] = json.RawMessage(`{"nats":{"ok":true,"ref":"confirmed"}}`)
		raw, err := json.Marshal(row)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = counter.Update(keys[0], raw, entry.Revision()); err != nil {
			t.Fatal(err)
		}
		return nil, nats.ErrTimeout
	})
	if err != nats.ErrTimeout {
		t.Fatal("missing local send error", err)
	}
	data, err := json.Marshal(rec["destinations"])
	if err != nil || string(data) != `{"nats":{"ok":true,"ref":"confirmed"}}` {
		t.Fatalf("concurrent receipt lost: %s", data)
	}
}

func TestReceiptDoesNotOverwriteAReplacementSubmission(t *testing.T) {
	counter, box := newCountedJournal(t)
	const replacement = `{"signature":"other-intent","destinations":{}}`
	var key string
	_, err := box.Submit(t.Context(), "note", "test", nil, []string{"nats"}, func(_ string, _ map[string]any) (map[string]any, error) {
		keys, err := counter.Keys()
		if err != nil || len(keys) != 1 {
			t.Fatal("expected one durable claim", err)
		}
		key = keys[0]
		if _, err = counter.Put(key, []byte(replacement)); err != nil {
			t.Fatal(err)
		}
		return nil, nil
	})
	if err == nil {
		t.Fatal("a different submission received an unrelated receipt")
	}
	entry, err := counter.Get(key)
	if err != nil || string(entry.Value()) != replacement {
		t.Fatal("replacement submission changed", err)
	}
}
