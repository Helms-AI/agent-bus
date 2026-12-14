package extensions

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

func recoveryTap(t *testing.T, options WiretapOptions) *WiretapExtension {
	t.Helper()
	tap, err := NewWiretapExtension(options)
	if err != nil {
		t.Fatal(err)
	}
	return tap
}

func TestWiretapRecoveryCoverageRestartWithoutStreamSequence(t *testing.T) {
	for _, format := range []string{WiretapFormatJSON, WiretapFormatProtobuf} {
		t.Run(format, func(t *testing.T) {
			ctx, ec := t.Context(), ExtensionContext{}
			options := WiretapOptions{Path: filepath.Join(t.TempDir(), "events"), Format: format, MaxEvents: 3000}
			original := recoveryTap(t, WiretapOptions{Path: options.Path, MaxEvents: options.MaxEvents})
			if err := original.SetFormat(" " + format + " "); err != nil || original.Format() != format {
				t.Fatalf("format selection: %v", err)
			}
			if err := original.SetFormat("unsupported"); !buserr.HasCode(err, "bad_config") || original.Format() != format {
				t.Fatalf("invalid format changed running sink: %v", err)
			}
			// Post and runtime IDs occupy independent namespaces. Other room events
			// arrive without idempotency keys and must not suppress later messages.
			post := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "common", "writer", "editor", "Update", "Ready")}
			notice := BackboneEvent{Kind: "runtime", ID: "common", EventType: "ready"}
			archive := BackboneEvent{Kind: "archive", Name: "notes", At: "2026-12-14T01:02:03Z"}
			for _, ev := range []BackboneEvent{post, notice, archive} {
				if got, err := original.OnEvent(ctx, ev, ec); err != nil || got["tapped"] != true {
					t.Fatalf("initial %s: %v %v", ev.Kind, got, err)
				}
			}
			if err := original.Stop(ctx); err != nil {
				t.Fatal(err)
			}
			restarted := recoveryTap(t, options)
			// A second Start rereads the same keys. They must not consume new cache slots.
			for range 2 {
				if err := restarted.Start(ctx, ec); err != nil {
					t.Fatal(err)
				}
			}
			if len(restarted.seenOrder) != 2 {
				t.Fatalf("recovered duplicate keys: %v", restarted.seenOrder)
			}
			for _, ev := range []BackboneEvent{post, notice} {
				if got, err := restarted.OnEvent(ctx, ev, ec); err != nil || got["duplicate"] != true {
					t.Fatalf("replayed %s: %v %v", ev.Kind, got, err)
				}
			}
			if got, err := restarted.OnEvent(ctx, archive, ec); err != nil || got["tapped"] != true {
				t.Fatalf("unkeyed archive rejected: %v %v", got, err)
			}
			rows, err := restarted.ReadSink()
			if err != nil || len(rows) != 4 || rows[3]["at"] != archive.At {
				t.Fatalf("unexpected on-disk events: %d, %v", len(rows), err)
			}
		})
	}
}

type recoveryPrefixWriter struct{ io.Writer }

func (w recoveryPrefixWriter) Write(data []byte) (int, error) {
	return w.Writer.Write(data[:len(data)-1])
}

func TestWiretapRecoveryCoverageCancelledTailRetry(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	tap := recoveryTap(t, WiretapOptions{Path: path})
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	err = tap.appendFrameLocked(recoveryPrefixWriter{file}, []byte("{\"kind\":\"runtime\",\"id\":\"notice\"}\n"))
	if closeErr := file.Close(); closeErr != nil || !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("short write: %v, close: %v", err, closeErr)
	}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	event := BackboneEvent{Kind: "runtime", ID: "notice"}
	if got, err := tap.OnEvent(canceled, event, ExtensionContext{}); got != nil || !buserr.HasCode(err, "sink_unavailable") {
		t.Fatalf("cancelled recovery: %v %v", got, err)
	}
	if got, err := tap.OnEvent(t.Context(), event, ExtensionContext{}); err != nil || got["duplicate"] != true {
		t.Fatalf("did not recover interrupted record: %v %v", got, err)
	}
	if rows, err := tap.ReadSink(); err != nil || len(rows) != 1 || rows[0]["id"] != "notice" {
		t.Fatalf("duplicate after restart: %d, %v", len(rows), err)
	}
}

func TestWiretapRecoveryCoverageFileFailures(t *testing.T) {
	root := t.TempDir()
	directory := recoveryTap(t, WiretapOptions{Path: root, Format: WiretapFormatProtobuf})
	if err := directory.Start(t.Context(), ExtensionContext{}); err == nil {
		t.Fatal("directory treated as readable protobuf sink")
	}
	if rows, err := directory.ReadSink(); err == nil || rows != nil {
		t.Fatal("directory treated as an empty sink")
	}
	// A self-referential link exists but cannot be opened. This is distinct
	// from the supported case of a missing sink on the first launch.
	path := filepath.Join(root, "loop")
	if err := os.Symlink("loop", path); err != nil {
		t.Fatal(err)
	}
	broken := recoveryTap(t, WiretapOptions{Path: path})
	if err := broken.Start(t.Context(), ExtensionContext{}); err == nil {
		t.Fatal("non-resolving sink accepted")
	}
}

func TestWiretapRecoveryCoverageCallback(t *testing.T) {
	failed := errors.New("subscriber offline")
	var verified []bool
	tap := recoveryTap(t, WiretapOptions{
		MaxEvents:      -1,
		VerifyEnvelope: func(e *envelope.Envelope) bool { return e.ID == "confirmed" },
		OnRecord: func(record map[string]any) error {
			verified = append(verified, record["signature_verified"] == true)
			if len(verified) == 1 {
				return failed
			}
			return nil
		},
	})
	ctx, ec := t.Context(), ExtensionContext{}
	message := BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "confirmed", "sender", "receiver", "Notes", "Draft")}
	if _, err := tap.OnEvent(ctx, message, ec); !errors.Is(err, failed) {
		t.Fatalf("lost callback failure: %v", err)
	}
	if got, err := tap.OnEvent(ctx, message, ec); err != nil || got["duplicate"] != true {
		t.Fatalf("callback invoked twice: %v %v", got, err)
	}
	message.Envelope = makeTestEnv(t, "pending", "sender", "receiver", "Update", "Revised")
	if _, err := tap.OnEvent(ctx, message, ec); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(verified, []bool{true, false}) {
		t.Fatalf("verification flags: %v", verified)
	}
	if rows, err := tap.ReadSink(); err != nil || len(rows) != 0 {
		t.Fatal("callback-only sink retained messages")
	}
}

func TestWiretapRecoveryCoverageEnvelopeRoundTrip(t *testing.T) {
	room, parent, version := "notes", "question", "1"
	ttl := float64(120)
	msg := makeTestEnv(t, "followup", "writer", "reader", "Details", "Ready")
	msg.Room = &room
	msg.ReplyTo = &parent
	msg.TTL = &ttl
	msg.V = &version
	msg.Refs = []string{"draft.md"}
	msg.Protocol = &envelope.ProtocolRef{ID: "review", Revision: "draft", Sequence: 2, Digest: "example"}
	msg.SessionAuth = &envelope.SessionAuth{ID: "example", Sig: "sample"}
	options := WiretapOptions{Path: filepath.Join(t.TempDir(), "records"), Format: WiretapFormatProtobuf}
	tap := recoveryTap(t, options)
	if _, err := tap.OnEvent(t.Context(), BackboneEvent{Kind: "post", Envelope: msg}, ExtensionContext{}); err != nil {
		t.Fatal(err)
	}
	rows, err := tap.ReadSink()
	if err != nil || len(rows) != 1 {
		t.Fatalf("post readback: %d %v", len(rows), err)
	}
	raw, err := json.Marshal(rows[0]["envelope"])
	if err != nil {
		t.Fatal(err)
	}
	var got envelope.Envelope
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != msg.ID || got.Room == nil || *got.Room != room || got.ReplyTo == nil || *got.ReplyTo != parent || got.TTL == nil || *got.TTL != ttl ||
		got.V == nil || *got.V != version || got.Protocol == nil || *got.Protocol != *msg.Protocol || got.SessionAuth == nil || *got.SessionAuth != *msg.SessionAuth ||
		!slices.Equal(got.Refs, msg.Refs) || got.Via == nil {
		t.Fatalf("lost protobuf envelope fields: %+v", got)
	}
	if envelopeToMap(nil) != nil || len(tapRecordFromProto(nil)) != 0 {
		t.Fatal("missing data must not create an event")
	}
	sparse := envelopeToMap(&envelope.Envelope{})
	for _, key := range []string{"refs", "via"} {
		values, ok := sparse[key].([]string)
		if !ok || values == nil || len(values) != 0 {
			t.Fatalf("empty %s is not an array", key)
		}
	}
}

func TestWiretapRecoveryCoverageSparseRecords(t *testing.T) {
	if rec := projectTapRecord(BackboneEvent{Kind: "create"}); rec["room"] != nil {
		t.Fatal("fabricated room metadata")
	}
	sparse, err := backboneEventToProtoScrubbed(BackboneEvent{Kind: "post", TS: "unknown"})
	if err != nil || sparse.TsUnixNs != 0 || sparse.GetPost().GetEnvelope() != nil {
		t.Fatalf("fabricated missing post fields: %v %v", sparse, err)
	}
	if roomMapToProto(nil) != nil {
		t.Fatal("expected absent room")
	}
	room := roomMapToProto(map[string]any{"name": "notes", "created_at": "invalid", "archived_at": "unknown"})
	if room.GetCreatedUnixNs() != 0 || room.GetArchivedUnixNs() != 0 || room.GetCreatedAt() != "invalid" || room.GetArchivedAt() != "unknown" {
		t.Fatalf("invented timestamps: %+v", room)
	}
	if bare := roomMapToProto(map[string]any{"name": "notes"}); bare.Name != "notes" || bare.CreatedUnixNs != 0 || len(bare.Refs) != 0 {
		t.Fatalf("sparse room: %v", bare)
	}
	for _, ev := range []BackboneEvent{{Kind: "update"}, {Kind: "update", Changes: map[string]any{"subject": false}}, {Kind: "update", Changes: map[string]any{"refs": []string{}}}} {
		pb, err := backboneEventToProtoScrubbed(ev)
		if err != nil {
			t.Fatal(err)
		}
		patch := pb.GetUpdateRoom().GetChanges()
		if patch.GetClearSubject() || patch.Subject != nil {
			t.Fatal("unrecognized subject cleared existing title")
		}
	}
	changes := memberChangesToProto([]any{[]string{"editor", "member"}, []string{"missing-status"}, false})
	if len(changes) != 1 || changes[0].Address != "editor" || changes[0].Status != "member" || len(memberChangesToProto(nil)) != 0 {
		t.Fatalf("membership conversion: %v", changes)
	}
}

func assertRecoverySequence[T uint64 | int | int64 | float64 | json.Number | string](t *testing.T, value T, want uint64) {
	t.Helper()
	ref := protocolRefAnyToProto(map[string]any{"id": "review", "sequence": value})
	if ref.Id != "review" || ref.Sequence != want {
		t.Fatalf("sequence %T(%v): got %d, expected %d", value, value, ref.Sequence, want)
	}
}

func TestWiretapRecoveryCoverageProtocolReferences(t *testing.T) {
	ref := &envelope.ProtocolRef{ID: "review", Sequence: 4, Revision: "draft", Digest: "demo"}
	typed := protocolRefAnyToProto(ref)
	if typed.Sequence != 4 || typed.Id != ref.ID || typed.Revision != ref.Revision || typed.Digest != ref.Digest {
		t.Fatalf("typed barrier: %v", typed)
	}
	if protocolRefAnyToProto(nil) != nil {
		t.Fatal("missing protocol became a barrier")
	}
	assertRecoverySequence(t, uint64(9007199254740993), 9007199254740993)
	assertRecoverySequence(t, int64(3), 3)
	assertRecoverySequence(t, int64(-1), 0)
	assertRecoverySequence(t, 4, 4)
	assertRecoverySequence(t, -8, 0)
	assertRecoverySequence(t, float64(0), 0)
	assertRecoverySequence(t, json.Number("9007199254740993"), 9007199254740993)
	assertRecoverySequence(t, json.Number("-1"), 0)
	assertRecoverySequence(t, json.Number("1.5"), 0)
	assertRecoverySequence(t, "unknown", 0)
}
