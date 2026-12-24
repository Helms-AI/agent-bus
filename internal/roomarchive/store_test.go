package roomarchive

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/storage"
	"github.com/Helms-AI/agent-bus/internal/storage/storagetest"
)

func stores(t *testing.T) (map[string]storage.Store, *storagetest.Bucket) {
	t.Helper()
	b := &storagetest.Bucket{}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	all, err := storage.FromConfig(map[string]any{"storage": map[string]any{
		"local": map[string]any{"provider": "local", "path": t.TempDir()},
		"s3":    map[string]any{"provider": "s3", "endpoint": srv.URL, "bucket": "rooms", "access_key_id_env": "ID", "access_key_env": "KEY"},
	}}, map[string]string{"ID": storagetest.KeyID, "KEY": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	return all, b
}

func record(t *testing.T, bodies ...string) Record {
	t.Helper()
	room := "ticket-42"
	rec := Record{Namespace: "city", Log: "log-1", Room: adapters.Room{Name: room, Owner: "lead", State: "archived"}}
	for i, body := range bodies {
		e, err := envelope.CreateEnvelope(envelope.CreateInput{From: "lead", To: room, Room: &room, Marker: "PROGRESS", Subject: "Status", Body: body})
		if err != nil {
			t.Fatal(err)
		}
		rec.Messages = append(rec.Messages, Message{Seq: uint64(i + 5), Envelope: e})
	}
	return rec
}

func TestKeepNeverReplacesAFullerArchive(t *testing.T) {
	all, _ := stores(t)
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			full := record(t, "first", "second", "third")
			if err := Keep(t.Context(), s, full); err != nil {
				t.Fatal(err)
			}
			rest := full
			rest.Messages = full.Messages[1:]
			if err := Keep(t.Context(), s, rest); err != nil {
				t.Fatalf("a run after an interruption must accept the fuller archive: %v", err)
			}
			got, err := Load(t.Context(), s, "city", "ticket-42", "")
			if err != nil || len(got.Messages) != 3 || got.Messages[2].Envelope.Body != "third" {
				t.Fatalf("Load = %+v, %v", got, err)
			}
			if err := Keep(t.Context(), s, record(t, "other")); !errors.HasCode(err, "archive_incomplete") {
				t.Fatalf("other messages error = %v", err)
			}
		})
	}
}

func TestKeepReportsADamagedOrUnreachableStore(t *testing.T) {
	all, b := stores(t)
	b.Damage = true
	if err := Keep(t.Context(), all["s3"], record(t, "text")); !errors.HasCode(err, "archive_invalid") {
		t.Fatalf("damaged copy error = %v", err)
	}
	b.Status = http.StatusServiceUnavailable
	if err := Keep(t.Context(), all["s3"], record(t, "text")); !errors.HasCode(err, "storage_unavailable") {
		t.Fatalf("unreachable store error = %v", err)
	}
	if err := Keep(t.Context(), all["local"], Record{Namespace: "city", Room: adapters.Room{Name: "ticket-42"}}); !errors.HasCode(err, "archive_invalid") {
		t.Fatalf("record without a log error = %v", err)
	}
}

func TestTwoBusesWithTheSameNamesShareAStore(t *testing.T) {
	all, _ := stores(t)
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			if _, err := Load(t.Context(), s, "city", "ticket-42", ""); !errors.HasCode(err, "archive_not_found") {
				t.Fatalf("missing archive error = %v", err)
			}
			first, second := record(t, "from the first bus"), record(t, "from the second bus")
			second.Log = "log-2"
			for _, rec := range []Record{first, second} {
				if err := Keep(t.Context(), s, rec); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := Load(t.Context(), s, "city", "ticket-42", ""); !errors.HasCode(err, "archive_ambiguous") {
				t.Fatalf("two archives error = %v", err)
			}
			got, err := Load(t.Context(), s, "city", "ticket-42", "log-2")
			if err != nil || got.Messages[0].Envelope.Body != "from the second bus" {
				t.Fatalf("Load = %+v, %v", got, err)
			}
		})
	}
}

func TestPolicyFromConfig(t *testing.T) {
	good := map[string]any{"provider": "local", "path": t.TempDir()}
	rule := func(rooms, store string, days any) map[string]any {
		return map[string]any{"rooms": rooms, "store": store, "keep_days": days}
	}
	build := func(store map[string]any, rules ...any) (*Policy, error) {
		return PolicyFromConfig(map[string]any{"storage": map[string]any{"main": store}, "rooms": map[string]any{"archive": map[string]any{"rules": rules}}}, nil)
	}
	p, err := build(good, rule("viking--*", "main", 7.0), rule("meeting-*", "main", json.Number("1")))
	if err != nil {
		t.Fatal(err)
	}
	if r, s, ok := p.For("meeting-3"); !ok || s == nil || r.Keep.Hours() != 24 {
		t.Fatalf("For = %+v, %v, %v", r, s, ok)
	}
	if _, _, ok := p.For("lobby"); ok {
		t.Fatal("a room without a rule must stay")
	}
	if none, err := PolicyFromConfig(nil, nil); none != nil || err != nil {
		t.Fatalf("no settings = %v, %v", none, err)
	}
	if _, _, ok := (*Policy)(nil).For("lobby"); ok {
		t.Fatal("no policy must match nothing")
	}
	for name, bad := range map[string]func() (*Policy, error){
		"not an object": func() (*Policy, error) {
			return PolicyFromConfig(map[string]any{"rooms": map[string]any{"archive": true}}, nil)
		},
		"provider": func() (*Policy, error) { return build(map[string]any{"provider": "tape"}, rule("*", "main", 1.0)) },
		"no rules": func() (*Policy, error) { return build(good) },
		"pattern":  func() (*Policy, error) { return build(good, rule("[", "main", 1.0)) },
		"store":    func() (*Policy, error) { return build(good, rule("*", "other", 1.0)) },
		"days":     func() (*Policy, error) { return build(good, rule("*", "main", 0.0)) },
	} {
		if _, err := bad(); !errors.HasCode(err, "bad_config") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
