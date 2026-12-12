package extensions

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ryanhelms/agent-bus/internal/canonical"
	"github.com/ryanhelms/agent-bus/internal/envelope"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// Capture the actual frames on stdin, including the sequential fallback for
// workers that do not advertise eventBatch.
func TestProjectionWorker(t *testing.T) {
	path := os.Getenv("TEST_TAP_CAPTURE")
	if path == "" {
		return
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	scan := bufio.NewScanner(os.Stdin)
	for scan.Scan() {
		var req struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			t.Fatal(err)
		}
		if _, err := fmt.Fprintln(file, scan.Text()); err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(req.ID) == os.Getenv("TEST_TAP_FAIL") {
			fmt.Printf(`{"jsonrpc":"2.0","id":%d,"error":{"message":"test failure","data":{"code":"failed_delivery"}}}`+"\n", req.ID)
			continue
		}
		result := `{"ok":true}`
		if req.Method == "initialize" {
			fmt.Println(`{"jsonrpc":"2.0","method":"inbound","params":{"envelope":{"id":"invalid"}}}`)
			result = fmt.Sprintf(`{"capabilities":{"tap":true},"batch":%t,"poll_inbound":true}`, os.Getenv("TEST_TAP_BATCH") == "yes")
		}
		fmt.Printf("{\"jsonrpc\":\"2.0\",\"id\":%d,\"result\":%s}\n", req.ID, result)
		if req.Method == "shutdown" {
			return
		}
	}
}

func startProjectionTap(t *testing.T, batch, failID string) (*SubprocessExtension, string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "frames.jsonl")
	ext, err := CreateExtension("traffic", map[string]any{
		"type": "subprocess", "mode": "tap", "command": exe, "projection": "metrics",
		"args":     []string{"-test.run=^TestProjectionWorker$"},
		"env_vars": []string{"TEST_TAP_CAPTURE", "TEST_TAP_BATCH", "TEST_TAP_FAIL"},
		"config":   map[string]any{"label": "private"},
	}, FactoryDeps{Env: map[string]string{"TEST_TAP_CAPTURE": path, "TEST_TAP_BATCH": batch, "TEST_TAP_FAIL": failID}})
	if err != nil {
		t.Fatal(err)
	}
	host := NewExtensionHost(HostOptions{})
	if err := host.Register(ext); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	status, err := host.Status(ctx)
	if err != nil || status["extensions"].(map[string]any)["traffic"].(map[string]any)["projection"] != "metrics" {
		t.Fatalf("missing host projection: %v %v", status, err)
	}
	if err := ext.Start(ctx, ExtensionContext{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ext.Stop(context.Background()) })
	return ext.(*SubprocessExtension), path
}

func TestProjectionWire(t *testing.T) {
	for _, batch := range []string{"yes", "no"} {
		t.Run("batch="+batch, func(t *testing.T) {
			ext, path := startProjectionTap(t, batch, "")
			ctx := t.Context()
			polled, err := ext.PollInbound(ctx, ExtensionContext{})
			if err != nil || len(polled.Items) != 0 || len(ext.inboundQueue) != 0 {
				t.Fatal("metrics-only worker must not queue or poll inbound messages")
			}
			seq := uint64(1)
			room := "private"
			first := BackboneEvent{
				Kind: "post", Seq: &seq, TS: "2026-12-12T12:20:30Z", Targets: []string{"private"},
				Source: "private", Origin: map[string]any{"private": true}, Cursor: "private",
				Envelope: &envelope.Envelope{
					ID: "a", Needs: "answer", Marker: "QUESTION", Room: &room, TS: "2026-12-12T12:20:29Z",
					From: "private", To: "private", Thread: "private", Subject: "private", Body: "private",
					Refs: []string{"private"}, Via: []string{"private"}, ProtocolFields: map[string]any{"private": true},
				},
			}
			if _, err := ext.OnEvent(ctx, first, ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
			events := []BackboneEvent{
				first, // duplicate
				{Kind: "post", Envelope: &envelope.Envelope{Via: []string{"traffic"}}}, // loop
				{Kind: "post", Envelope: &envelope.Envelope{ID: "b", ReplyTo: &first.Envelope.ID, Needs: "none", Marker: "ANSWER", TS: "2026-12-12T12:20:34Z"}},
				{Kind: "create", Room: map[string]any{"name": "private"}, Envelope: first.Envelope},
				{Kind: "runtime", ID: "private", Actor: &room, Data: map[string]any{"private": true}},
				{Kind: "runtime", ID: "private", Actor: &room, Data: map[string]any{"private": true}},
			}
			if _, err := ext.OnBatch(ctx, events, ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			frames := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
			want := []string{
				`{"kind":"post","ts":"2026-12-12T12:20:30Z","seq":1,"envelope":{"id":"a","reply_to":null,"needs":"answer","marker":"QUESTION","ts":"2026-12-12T12:20:29Z","is_room":true}}`,
				`{"kind":"post","envelope":{"id":"b","reply_to":"a","needs":"none","marker":"ANSWER","ts":"2026-12-12T12:20:34Z","is_room":false}}`,
				`{"kind":"create"}`, `{"kind":"runtime"}`,
			}
			expected := []string{`{"protocol_version":1,"extension":"traffic","mode":"tap","projection":"metrics","backbone":"nats","config":{"label":"private"}}`}
			if batch == "yes" {
				expected = append(expected, `{"event":`+want[0]+`}`, `{"events":[`+strings.Join(want[1:], ",")+`]}`)
			} else {
				for _, ev := range want {
					expected = append(expected, `{"event":`+ev+`}`)
				}
			}
			if len(frames) != len(expected) {
				t.Fatalf("unexpected frames: %s", raw)
			}
			for i, params := range expected {
				method := "event"
				if i == 0 {
					method = "initialize"
				} else if batch == "yes" && i == 2 {
					method = "eventBatch"
				}
				frame := fmt.Sprintf(`{"id":%d,"jsonrpc":"2.0","method":%q,"params":%s}`, i+1, method, params)
				got, err := canonical.DecodeRaw(frames[i])
				expectedFrame, wantErr := canonical.DecodeRaw([]byte(frame))
				if err != nil || wantErr != nil || !reflect.DeepEqual(got, expectedFrame) {
					t.Fatalf("frame %d: got %s, want %s", i, frames[i], frame)
				}
			}
		})
	}
}

func TestProjectionValidation(t *testing.T) {
	for _, value := range []string{`""`, `null`, `false`, `"unknown"`, `{}`} {
		var m ExtensionManifest
		if err := json.Unmarshal([]byte(`{"projection":`+value+`}`), &m); err == nil {
			t.Errorf("accepted projection %s", value)
		}
		var cfg map[string]any
		if err := json.Unmarshal([]byte(`{"type":"subprocess","mode":"tap","command":"worker","projection":`+value+`}`), &cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := CreateExtension("metrics", cfg, FactoryDeps{}); !buserr.HasCode(err, "bad_config") {
			t.Errorf("projection %s should be invalid, got %v", value, err)
		}
	}
	for _, mode := range []string{"", ModeBridge, ModeReplicate} {
		if _, err := NewSubprocessExtension(SubprocessOptions{Mode: mode, Command: "worker", Projection: ProjectionMetrics}); !buserr.HasCode(err, "bad_config") {
			t.Errorf("accepted mode %q with projection", mode)
		}
	}
	if _, err := CreateExtension("wiretap", map[string]any{"projection": "metrics", "mode": "tap"}, FactoryDeps{}); !buserr.HasCode(err, "bad_config") {
		t.Fatal("accepted projection for a built-in extension")
	}
	worker, err := NewSubprocessExtension(SubprocessOptions{Command: "worker", Mode: ModeTap})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := worker.eventPayload(BackboneEvent{}).(BackboneEvent); !ok {
		t.Fatal("omitting projection changed default event shape")
	}
}

func TestProjectionPackage(t *testing.T) {
	body := []byte("test worker")
	pkg := buildTestTarGz(t, map[string][]byte{"worker": body}, nil)
	m := ExtensionManifest{
		Name: "metrics", Version: "1.0.0", ProtocolVersion: 1, DefaultMode: ModeTap, Projection: ProjectionMetrics,
		Runtime:      ExtensionRuntimeSpec{Command: os.Args[0], Entrypoint: "worker"},
		Capabilities: Capabilities{Tap: true},
		Artifact:     ExtensionArtifactSpec{Filename: "metrics.tar.gz", SHA256: shaHex(pkg), EntrypointSHA256: shaHex(body)},
	}
	for _, version := range []int{1, 2} {
		m.SchemaVersion = version
		if err := ValidateExtensionManifest(&m); err != nil {
			t.Fatal(err)
		}
		for _, mutate := range []func(*ExtensionManifest){
			func(m *ExtensionManifest) { m.DefaultMode = ModeReplicate },
			func(m *ExtensionManifest) { m.Type = "wasm" },
			func(m *ExtensionManifest) { m.Runtime.Kind = "oci" },
			func(m *ExtensionManifest) { m.Projection = "unknown" },
			func(m *ExtensionManifest) { m.Capabilities.Tap = false },
		} {
			invalid := m
			mutate(&invalid)
			if err := ValidateExtensionManifest(&invalid); !buserr.HasCode(err, "bad_package") {
				t.Errorf("accepted invalid projected manifest %+v", invalid)
			}
		}
	}
	rec := &InstalledExtensionRecord{
		Name: m.Name, Version: m.Version, Mode: ModeTap, Manifest: m, TarballSHA256: shaHex(pkg),
		BlobKey: PackageBlobKey(m.Name, m.Version, shaHex(pkg)), EntrypointSHA256: shaHex(body),
	}
	ctx := t.Context()
	dir := t.TempDir()
	pm := &PackageManager{Store: NewFilePackageStore(dir), StateDir: dir}
	if err := pm.Store.PutPackage(ctx, rec, pkg); err != nil {
		t.Fatal(err)
	}
	if _, err := pm.UpdateConfig(ctx, m.Name, UpdateConfigOptions{Mode: ModeBridge}); !buserr.HasCode(err, "bad_config") {
		t.Fatalf("allowed a mode override: %v", err)
	}
	stored, err := pm.Store.GetRecord(ctx, m.Name)
	if err != nil {
		t.Fatal(err)
	}
	opts, err := BuildSubprocessOptionsFromRecord(stored, dir, nil)
	if err != nil || opts.Projection != ProjectionMetrics || opts.Mode != ModeTap {
		t.Fatalf("projection lost at startup: %v %+v", err, opts)
	}
	stored.Mode = ModeReplicate
	if _, err := BuildSubprocessOptionsFromRecord(stored, dir, nil); !buserr.HasCode(err, "bad_package") {
		t.Fatal("accepted conflicting stored mode")
	}
	digest := recordConfigDigest(rec)
	rec.Manifest.Projection = ""
	if recordConfigDigest(rec) == digest {
		t.Fatal("supervisor did not detect a projection change")
	}
}

func BenchmarkSubprocessEventProjection(b *testing.B) {
	ev := BackboneEvent{Kind: "post", Envelope: &envelope.Envelope{
		ID: "request", From: "sender", To: "recipient", Thread: "topic", Marker: "QUESTION",
		Subject: "subject", Needs: "answer", Body: strings.Repeat("x", 4096), TS: "2026-12-12T12:20:29Z",
	}}
	for _, projection := range []EventProjection{"", ProjectionMetrics} {
		b.Run("projection="+string(projection), func(b *testing.B) {
			tap := &SubprocessExtension{projection: projection}
			var size int
			b.ReportAllocs()
			for b.Loop() {
				encoded, err := json.Marshal(eventParams{Event: tap.eventPayload(ev)})
				if err != nil {
					b.Fatal(err)
				}
				size = len(encoded)
			}
			b.ReportMetric(float64(size), "wire-bytes/op")
		})
	}
}

func TestSubprocessDeliveryWindow(t *testing.T) {
	s, err := NewSubprocessExtension(SubprocessOptions{Command: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 2 * maxSubprocessSeen {
		key := fmt.Sprint(i)
		s.rememberDelivered(key, key, "")
		if !s.wasDelivered(key) || s.wasDelivered("") {
			t.Fatal("delivery key omitted or empty key retained")
		}
	}
	if len(s.seen) != maxSubprocessSeen || len(s.seenOrder) != maxSubprocessSeen {
		t.Fatal("delivery window must be bounded")
	}
	oldest := fmt.Sprint(maxSubprocessSeen)
	s.rememberDelivered(oldest, "new")
	if s.wasDelivered(oldest) || !s.wasDelivered(fmt.Sprint(maxSubprocessSeen+1)) || !s.wasDelivered("new") {
		t.Fatal("duplicate should not reorder FIFO eviction")
	}
}

func TestSubprocessBatchRetry(t *testing.T) {
	for _, tc := range []struct {
		batch  string
		failID string
		want   [][]string
	}{
		{"yes", "2", [][]string{{"a", "b", "c"}, {"a", "b", "c"}}},
		{"no", "3", [][]string{{"a"}, {"b"}, {"b"}, {"c"}}},
	} {
		t.Run("batch="+tc.batch, func(t *testing.T) {
			ext, path := startProjectionTap(t, tc.batch, tc.failID)
			var events []BackboneEvent
			for _, id := range []string{"a", "a", "b", "c", "b"} {
				events = append(events, BackboneEvent{Kind: "post", Envelope: &envelope.Envelope{ID: id}})
			}
			ctx := t.Context()
			if _, err := ext.OnBatch(ctx, events, ExtensionContext{}); !buserr.HasCode(err, "failed_delivery") {
				t.Fatalf("expected one failed delivery, got %v", err)
			}
			if _, err := ext.OnBatch(ctx, events, ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
			if _, err := ext.OnEvent(ctx, events[0], ExtensionContext{}); err != nil {
				t.Fatal(err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got [][]string
			frames := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
			for _, frame := range frames[1:] {
				var req struct {
					Params struct {
						Event  *metricsEvent  `json:"event"`
						Events []metricsEvent `json:"events"`
					} `json:"params"`
				}
				if err := json.Unmarshal(frame, &req); err != nil {
					t.Fatal(err)
				}
				var keys []string
				if req.Params.Event != nil {
					keys = append(keys, req.Params.Event.Envelope.ID)
				}
				for _, ev := range req.Params.Events {
					keys = append(keys, ev.Envelope.ID)
				}
				got = append(got, keys)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("delivery after retry got %v, want %v", got, tc.want)
			}
		})
	}
}
