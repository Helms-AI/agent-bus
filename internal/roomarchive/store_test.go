package roomarchive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
)

// bucket stands in for an S3 service. It refuses to replace an object, as R2 does for If-None-Match.
type bucket struct {
	mu      sync.Mutex
	objects map[string][]byte
	status  int
	damage  bool
}

func (b *bucket) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.status != 0:
		w.WriteHeader(b.status)
	case !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 Credential=reader-id/"):
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodPut:
		if r.Header.Get("If-None-Match") != "*" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if _, exists := b.objects[r.URL.Path]; exists {
			w.WriteHeader(http.StatusPreconditionFailed)
			return
		}
		data, _ := io.ReadAll(r.Body)
		if b.damage {
			data = data[:len(data)/2]
		}
		b.objects[r.URL.Path] = data
	default:
		data, exists := b.objects[r.URL.Path]
		if !exists {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(data)
	}
}

func stores(t *testing.T) (map[string]Store, *bucket) {
	t.Helper()
	b := &bucket{objects: map[string][]byte{}}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	s, err := newS3(map[string]any{"endpoint": srv.URL, "bucket": "rooms", "prefix": "city", "access_key_id_env": "ID", "access_key_env": "KEY"},
		map[string]string{"ID": "reader-id", "KEY": "fixture"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := newFolder(map[string]any{"path": filepath.Join(t.TempDir(), "archive")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]Store{"folder": f, "s3": s}, b
}

func record(t *testing.T, bodies ...string) Record {
	t.Helper()
	room := "ticket-42"
	rec := Record{Namespace: "city", Room: adapters.Room{Name: room, Owner: "lead", State: "archived"}}
	for i, body := range bodies {
		e, err := envelope.CreateEnvelope(envelope.CreateInput{From: "lead", To: room, Room: &room, Marker: "PROGRESS", Subject: "Status", Body: body})
		if err != nil {
			t.Fatal(err)
		}
		rec.Messages = append(rec.Messages, Message{Seq: uint64(i + 5), Envelope: e})
	}
	return rec
}

func TestEveryStoreKeepsTheContract(t *testing.T) {
	all, _ := stores(t)
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := s.Read(ctx, "city/none.json"); !errors.HasCode(err, "archive_not_found") {
				t.Fatalf("missing archive error = %v", err)
			}
			for range 2 {
				if err := s.Save(ctx, "city/a.json", []byte("one")); err != nil {
					t.Fatalf("saving the same data again must work: %v", err)
				}
			}
			if err := s.Save(ctx, "city/a.json", []byte("two")); !errors.HasCode(err, "archive_conflict") {
				t.Fatalf("other data error = %v", err)
			}
			if got, err := s.Read(ctx, "city/a.json"); err != nil || string(got) != "one" {
				t.Fatalf("Read = %q, %v", got, err)
			}
		})
	}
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
			got, err := Load(t.Context(), s, "city", "ticket-42")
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
	b.damage = true
	if err := Keep(t.Context(), all["s3"], record(t, "text")); !errors.HasCode(err, "archive_invalid") {
		t.Fatalf("damaged copy error = %v", err)
	}
	b.status = http.StatusServiceUnavailable
	if err := Keep(t.Context(), all["s3"], record(t, "text")); !errors.HasCode(err, "archive_unavailable") {
		t.Fatalf("unreachable store error = %v", err)
	}
	if err := all["s3"].Save(t.Context(), "k", nil); !errors.HasCode(err, "archive_unavailable") {
		t.Fatalf("save error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := all["s3"].Read(ctx, "k"); !errors.HasCode(err, "archive_unavailable") {
		t.Fatalf("canceled read error = %v", err)
	}
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (folder{root: blocked}).Save(t.Context(), "city/a.json", nil); !errors.HasCode(err, "archive_unavailable") {
		t.Fatalf("blocked folder error = %v", err)
	}
	if err := Keep(t.Context(), all["folder"], Record{Namespace: "city", Room: adapters.Room{Name: "../up"}}); !errors.HasCode(err, "bad_address") {
		t.Fatalf("path in a room name error = %v", err)
	}
}

func TestPolicyFromConfig(t *testing.T) {
	good := map[string]any{"provider": "folder", "path": t.TempDir()}
	rule := func(rooms, store string, days any) map[string]any {
		return map[string]any{"rooms": rooms, "store": store, "keep_days": days}
	}
	build := func(store map[string]any, rules ...any) (*Policy, error) {
		return PolicyFromConfig(map[string]any{"rooms": map[string]any{"archive": map[string]any{"stores": map[string]any{"main": store}, "rules": rules}}}, nil)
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
	s3 := func(endpoint, name string) map[string]any {
		return map[string]any{"provider": "s3", "endpoint": endpoint, "bucket": name}
	}
	for name, bad := range map[string]func() (*Policy, error){
		"not an object": func() (*Policy, error) {
			return PolicyFromConfig(map[string]any{"rooms": map[string]any{"archive": true}}, nil)
		},
		"provider": func() (*Policy, error) { return build(map[string]any{"provider": "tape"}, rule("*", "main", 1.0)) },
		"relative path": func() (*Policy, error) {
			return build(map[string]any{"provider": "folder", "path": "here"}, rule("*", "main", 1.0))
		},
		"no rules":       func() (*Policy, error) { return build(good) },
		"pattern":        func() (*Policy, error) { return build(good, rule("[", "main", 1.0)) },
		"store":          func() (*Policy, error) { return build(good, rule("*", "other", 1.0)) },
		"days":           func() (*Policy, error) { return build(good, rule("*", "main", 0.0)) },
		"plain http":     func() (*Policy, error) { return build(s3("http://example.test", "b"), rule("*", "main", 1.0)) },
		"bucket":         func() (*Policy, error) { return build(s3("https://example.test", ""), rule("*", "main", 1.0)) },
		"no credentials": func() (*Policy, error) { return build(s3("https://example.test", "b"), rule("*", "main", 1.0)) },
	} {
		if _, err := bad(); !errors.HasCode(err, "bad_config") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}
