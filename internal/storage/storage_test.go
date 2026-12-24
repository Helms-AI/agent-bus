package storage

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/storage/storagetest"
)

func stores(t *testing.T) (map[string]Store, *storagetest.Bucket) {
	t.Helper()
	b := &storagetest.Bucket{}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	env := map[string]string{"ID": storagetest.KeyID, "KEY": "fixture"}
	keys := func(extra map[string]any) map[string]any {
		extra["bucket"], extra["access_key_id_env"], extra["access_key_env"] = "files", "ID", "KEY"
		return extra
	}
	all, err := FromConfig(map[string]any{"storage": map[string]any{
		"local": map[string]any{"provider": "local", "path": filepath.Join(t.TempDir(), "files")},
		"s3":    keys(map[string]any{"provider": "s3", "endpoint": srv.URL, "prefix": "/shared place/"}),
		"r2":    keys(map[string]any{"provider": "r2", "account_id": strings.Repeat("0a", 16)}),
	}}, env)
	if err != nil {
		t.Fatal(err)
	}
	r2 := all["r2"].(*s3)
	if got := r2.base.String(); got != "https://"+strings.Repeat("0a", 16)+".r2.cloudflarestorage.com/files" || r2.region != "auto" {
		t.Fatalf("r2 address = %s, %s", got, r2.region)
	}
	// The stand-in takes the place of Cloudflare.
	r2.base.Scheme, r2.base.Host = "http", strings.TrimPrefix(srv.URL, "http://")
	return all, b
}

func TestEveryProviderKeepsTheContract(t *testing.T) {
	all, _ := stores(t)
	for name, s := range all {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			if _, err := s.Read(ctx, "v1/city/none"); !errors.HasCode(err, "storage_not_found") {
				t.Fatalf("missing file error = %v", err)
			}
			if keys, err := s.List(ctx, "v1/city/"); err != nil || len(keys) != 0 {
				t.Fatalf("empty list = %v, %v", keys, err)
			}
			for range 2 {
				if err := s.Save(ctx, "v1/city/a", []byte("one")); err != nil {
					t.Fatalf("saving the same data again must work: %v", err)
				}
			}
			if err := s.Save(ctx, "v1/city/a", []byte("two")); !errors.HasCode(err, "storage_conflict") {
				t.Fatalf("other data error = %v", err)
			}
			if got, err := s.Read(ctx, "v1/city/a"); err != nil || string(got) != "one" {
				t.Fatalf("Read = %q, %v", got, err)
			}
			want := []string{"v1/city/a"}
			for _, key := range []string{"v1/city/b/_messages/1", "v1/city/b/_messages/2", "v1/city/c", "v1/city/d", "v1/city-two/a"} {
				if err := s.Save(ctx, key, []byte("x")); err != nil {
					t.Fatal(err)
				}
				want = append(want, key)
			}
			// "v1/city" must not list "v1/city-two".
			if keys, err := s.List(ctx, "v1/city"); err != nil || !slices.Equal(keys, want[:5]) {
				t.Fatalf("List = %v, %v", keys, err)
			}
		})
	}
}

func TestStorageReportsFailures(t *testing.T) {
	all, b := stores(t)
	ctx, unavailable := t.Context(), "storage_unavailable"
	b.Status = http.StatusServiceUnavailable
	_, readErr := all["r2"].Read(ctx, "k")
	_, listErr := all["r2"].List(ctx, "k")
	blocked := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocked, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	_, stoppedErr := all["r2"].Read(stopped, "k")
	for name, err := range map[string]error{"save": all["r2"].Save(ctx, "k", nil), "read": readErr, "list": listErr, "canceled": stoppedErr,
		"blocked folder": local{root: blocked}.Save(ctx, "a/b", nil)} {
		if !errors.HasCode(err, unavailable) {
			t.Errorf("%s: error = %v", name, err)
		}
	}
}

func TestFromConfigRefusesBadSettings(t *testing.T) {
	account := strings.Repeat("0a", 16)
	for name, cfg := range map[string]any{
		"not an object":   true,
		"provider":        map[string]any{"a": map[string]any{"provider": "tape"}},
		"relative path":   map[string]any{"a": map[string]any{"provider": "local", "path": "here"}},
		"plain http":      map[string]any{"a": map[string]any{"provider": "s3", "endpoint": "http://example.test", "bucket": "files"}},
		"bucket":          map[string]any{"a": map[string]any{"provider": "s3", "endpoint": "https://example.test"}},
		"no credentials":  map[string]any{"a": map[string]any{"provider": "r2", "account_id": account, "bucket": "files"}},
		"account":         map[string]any{"a": map[string]any{"provider": "r2", "account_id": "x.example.test/", "bucket": "files"}},
		"r2 jurisdiction": map[string]any{"a": map[string]any{"provider": "r2", "account_id": account, "jurisdiction": "moon", "bucket": "files"}},
	} {
		if _, err := FromConfig(map[string]any{"storage": cfg}, nil); !errors.HasCode(err, "bad_config") {
			t.Errorf("%s: error = %v", name, err)
		}
	}
	if none, err := FromConfig(nil, nil); err != nil || len(none) != 0 {
		t.Fatalf("no settings = %v, %v", none, err)
	}
}

// Every address gets its own folder, also on a disk that ignores capitals.
func TestAddressesNeverShareAFolder(t *testing.T) {
	names := []string{"", "-", "--", "---", "a", "A", "a-b", "a--b", "a---b", "a----b", "a/b", "a_b", "a_2fb", "_", "__", "_-", ".", "..", "../a",
		"_messages", "messages", "a--_messages", "rooms", "bus", "agents", "é", "e\u0301", "codex@north", "codex@north.city", "room:a", "a\x00b", "CON",
		strings.Repeat("a", 300), strings.Repeat("a", 301), strings.Repeat("A", 100), strings.Repeat("a--", 300), strings.Repeat("a--", 301)}
	seen := map[string]string{}
	claim := func(folder, who string) {
		if other, taken := seen[strings.ToLower(folder)]; taken {
			t.Errorf("%s and %s share %s", who, other, folder)
		}
		seen[strings.ToLower(folder)] = who
		for part := range strings.SplitSeq(folder, "/") {
			if part == "" || part == "." || part == ".." || len(part) > 255 || part == Messages || part == Room {
				t.Errorf("%s has the unsafe part %q", who, part)
			}
		}
		if len(folder) > 850 {
			t.Errorf("%s has %d bytes, too long for S3 with a file name", who, len(folder))
		}
	}
	for _, city := range []string{"north", "North", "nor--th", "north/rooms"} {
		claim(BusFolder(city), "bus of "+city)
		for _, name := range names {
			claim(RoomFolder(city, name), fmt.Sprintf("room %.40q (%d) of %s", name, len(name), city))
			claim(AgentFolder(city, name), fmt.Sprintf("agent %.40q (%d) of %s", name, len(name), city))
		}
	}
	if got := RoomFolder("bytes", "client--platform--ticket-42"); got != "v1/bytes/rooms/client/platform/ticket-42" {
		t.Fatalf("a readable address became %s", got)
	}
}

func TestLogIDsDifferAndSortByTime(t *testing.T) {
	at := time.Date(2026, 12, 24, 8, 0, 0, 5, time.UTC)
	a, b, later := LogID("ABUS_city", at), LogID("ABUS_city", at.Add(1)), LogID("ABUS_city", at.Add(time.Hour))
	if a == b || a >= later || b >= later || a != LogID("ABUS_city", at.In(time.FixedZone("x", 3600))) {
		t.Fatalf("log IDs: %s %s %s", a, b, later)
	}
}
