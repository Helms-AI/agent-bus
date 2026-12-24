package live

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func TestPassStore(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	root := t.TempDir()
	s := NewPassStore(root, func() time.Time { return now })
	for name, req := range map[string]PassRequest{
		"agent": {Agent: "no spaces", Rooms: []string{"ops"}, Lifetime: time.Hour},
		"room":  {Agent: "codex", Rooms: []string{"../ops"}, Lifetime: time.Hour},
		"empty": {Agent: "codex", Lifetime: time.Hour},
		"long":  {Agent: "codex", Rooms: []string{"ops"}, Lifetime: MaxPassLifetime + 1},
		"zero":  {Agent: "codex", Rooms: []string{"ops"}},
	} {
		if _, _, err := s.Create(req); err == nil {
			t.Errorf("%s: invalid pass created", name)
		}
	}
	p, text, err := s.Create(PassRequest{Agent: "codex", Rooms: []string{"ops", "ops", "design"}, Lifetime: time.Hour})
	if err != nil || len(p.Rooms) != 2 {
		t.Fatalf("Create: %+v %v", p, err)
	}
	path := filepath.Join(root, "live", "passes", p.ID+".json")
	raw, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(raw), strings.SplitN(text, "_", 3)[2]) {
		t.Fatalf("the secret is on disk or the file is missing: %v", err)
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Fatalf("pass file mode %v", info.Mode())
	}
	if got, err := s.Verify(text); err != nil || got.ID != p.ID {
		t.Fatalf("Verify: %+v %v", got, err)
	}
	for _, bad := range []string{"", text + "x", "abl_../../x_y", strings.Replace(text, "abl_", "xyz_", 1)} {
		if _, err := s.Verify(bad); !errors.Is(err, errDenied) {
			t.Errorf("Verify(%q) = %v", bad, err)
		}
	}
	if list, err := s.List(); err != nil || len(list) != 1 {
		t.Fatalf("List: %v %v", list, err)
	}
	now = now.Add(time.Hour)
	if _, err := s.Verify(text); !errors.Is(err, errDenied) {
		t.Fatalf("expired pass: %v", err)
	}
	if err := s.Revoke("ffffffffffffffff"); !errors.Is(err, errDenied) {
		t.Fatalf("Revoke unknown: %v", err)
	}
}

func TestJournalKeepsPositions(t *testing.T) {
	root := t.TempDir()
	j, err := openJournal(root, "p")
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b", "a", "c"} {
		if n, err := j.position(id); err != nil || n != []uint64{1, 2, 1, 3}[i] {
			t.Fatalf("%s = %d %v", id, n, err)
		}
	}
	if err := j.close(); err != nil {
		t.Fatal(err)
	}
	// A crash can leave half a line. The numbers before it must survive.
	path := filepath.Join(root, "live", "journal", "p.jsonl")
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"n":4,"i`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	for range 2 {
		j, err = openJournal(root, "p")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := j.position("d"); err != nil || n != 4 || !j.delivered("b") || j.delivered("z") {
			t.Fatalf("after crash: %d %v", n, err)
		}
		_ = j.close()
	}
}

func TestPublicErrorsNameNoTransport(t *testing.T) {
	for _, err := range []error{
		buserr.New("nats_unavailable", "nats: no servers available at tls://10.0.0.1:4222"),
		buserr.New("bad_stream", "stream AGENT_BUS missing"),
		errors.New("open /state/x: permission denied"),
	} {
		got := publicError("r", err)
		if transportWords.MatchString(got.Code+got.Text) || strings.Contains(got.Text, "10.0.0.1") || strings.Contains(got.Code, "stream") {
			t.Errorf("%v became %+v", err, got)
		}
	}
}
