package coverageprobe

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProbeRecordsUniqueOutcomesAndPreservesBooleanType(t *testing.T) {
	prior := recorder
	path := filepath.Join(t.TempDir(), "hits")
	recorder = &traceRecorder{path: path}
	t.Cleanup(func() { recorder = prior })
	type flag bool
	var observed flag = Decision("same", flag(true))
	if !observed || Decision("same", flag(false)) {
		t.Fatal("instrumentation changed condition results")
	}
	Hit("same:true")
	Hit("selection")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "same:true\nsame:false\nselection\n"; got != want {
		t.Fatalf("trace %q, want %q", strings.TrimSpace(got), strings.TrimSpace(want))
	}
}
