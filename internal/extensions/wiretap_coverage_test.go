package extensions

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestHostCoverageTapProjection(t *testing.T) {
	const moment = "2026-12-14T12:34:56Z"
	actor := "reviewer"
	cases := []string{
		`{"kind":"create","room":{"name":"demo","subject":"subject","refs":["first"],"owner":"operator","created_at":"2026-12-14T12:34:56Z","archived_at":"2026-12-14T12:36:56Z"}}`,
		`{"kind":"update","name":"demo","changes":{"purpose":"review","subject":null,"refs":["first","second"]}}`,
		`{"kind":"update","name":"demo","changes":{"subject":"new title"}}`,
		`{"kind":"members","name":"demo","changes":[["builder","member"],[],{"address":"viewer","status":"invited"},["","left"],["nobody",""]]}`,
		`{"kind":"archive","name":"demo"}`,
		`{"kind":"protocol","previous":"one","ref":{"id":"review","sequence":2,"revision":"two","digest":"abc"}}`,
		`{"kind":"binding","endpoint":"desk","principal":"reviewer"}`,
		`{"kind":"runtime","id":"wake","event_type":"started","actor":"reviewer","data":{"message":"online"}}`,
		`{"kind":"runtime","id":"refresh","tier":"host"}`,
		`{"kind":"custom","id":"notice"}`,
	}
	sink, err := NewWiretapExtension(WiretapOptions{Format: WiretapFormatProtobuf, Path: filepath.Join(t.TempDir(), "room.bin")})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ec := ExtensionContext{}
	if err := sink.Start(ctx, ec); err != nil {
		t.Fatal(err)
	}
	for index, raw := range cases {
		var event BackboneEvent
		if err := json.Unmarshal([]byte(raw), &event); err != nil {
			t.Fatal(err)
		}
		event.TS = moment
		pb, err := backboneEventToProtoScrubbed(event)
		if err != nil || pb.TsUnixNs == 0 || pb.Source != "nats" {
			t.Fatal(err, pb)
		}
		switch index {
		case 0:
			r := pb.GetCreateRoom().GetRoom()
			if r.GetSubject() != "subject" || r.GetArchivedUnixNs() <= r.GetCreatedUnixNs() || !slices.Equal(r.GetRefs(), []string{"first"}) {
				t.Fatal(r)
			}
		case 1:
			c := pb.GetUpdateRoom().GetChanges()
			if !c.GetClearSubject() || !c.GetReplaceRefs() || c.GetPurpose() != "review" || len(c.GetRefs()) != 2 {
				t.Fatal(c)
			}
		case 2:
			if pb.GetUpdateRoom().GetChanges().GetSubject() != "new title" {
				t.Fatal(pb)
			}
		case 3:
			rows := pb.GetMembers().GetChanges()
			if len(rows) != 2 || rows[0].GetAddress() != "builder" || rows[1].GetStatus() != "invited" {
				t.Fatal(rows)
			}
		case 4:
			if pb.GetArchiveRoom().GetAt() != moment {
				t.Fatal(pb)
			}
		case 5:
			if pb.GetProtocolBarrier().GetRef().GetSequence() != 2 || pb.GetProtocolBarrier().GetPrevious() != "one" {
				t.Fatal(pb)
			}
		case 6:
			if pb.GetBinding().GetPrincipal() != actor || pb.GetBinding().GetEndpoint() != "desk" {
				t.Fatal(pb)
			}
		case 7:
			if pb.GetRuntime().GetTier() != "runtime" || pb.GetRuntime().GetActor() != actor {
				t.Fatal(pb)
			}
		case 8:
			if pb.GetRuntime().GetTier() != "host" || pb.GetRuntime().GetDataJson() != "{}" {
				t.Fatal(pb)
			}
		case 9:
			if pb.GetRuntime().GetTier() != "custom" || pb.GetRuntime().GetEventType() != "custom" {
				t.Fatal(pb)
			}
		}
		if _, err := sink.OnEvent(ctx, event, ec); err != nil {
			t.Fatal(index, err)
		}
	}
	rows, err := sink.ReadSink()
	if err != nil || len(rows) != len(cases) {
		t.Fatal(len(rows), err)
	}
	if report, err := sink.Health(ctx); err != nil || report["written"] != len(cases) {
		t.Fatal(report, err)
	}
	if members := memberChangesToProto([][]string{{"one", "member"}, {"two"}, {"three", "invited"}}); len(members) != 2 || members[1].Address != "three" {
		t.Fatal(members)
	}
}

func TestHostCoverageTapConfigurationAndReplay(t *testing.T) {
	ctx := t.Context()
	ec := ExtensionContext{}
	for _, bad := range []WiretapOptions{{Mode: ModeBridge}, {IncludeKinds: []string{"badkind"}}, {Name: "bad name"}, {Format: "unknown"}} {
		if _, err := NewWiretapExtension(bad); err == nil {
			t.Fatal("invalid tap accepted", bad)
		}
	}
	enabled := true
	tap, err := NewWiretapExtension(WiretapOptions{Enabled: &enabled, IncludeKinds: []string{"runtime", "post"}, Markers: []string{"status"}, MaxEvents: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := tap.Start(ctx, ec); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.OnEvent(ctx, BackboneEvent{}, ec); err == nil {
		t.Fatal("accepted empty event")
	}
	if result, err := tap.OnEvent(ctx, BackboneEvent{Kind: "members"}, ec); err != nil || result["reason"] != "kind_filtered" {
		t.Fatal(result, err)
	}
	if result, err := tap.OnEvent(ctx, BackboneEvent{Kind: "post", Envelope: makeTestEnv(t, "loop", "agent", "peer", "skip", "skip", tap.Name())}, ec); err != nil || result["reason"] != "loop" {
		t.Fatal(result, err)
	}
	for _, id := range []string{"first", "second", "first"} {
		if _, err := tap.OnEvent(ctx, BackboneEvent{Kind: "runtime", ID: id}, ec); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := tap.ReadSink()
	if err != nil || len(rows) != 1 || rows[0]["id"] != "second" {
		t.Fatal(rows, err)
	}
	if health, err := tap.Health(ctx); err != nil || health["written"] != 2 {
		t.Fatal(health, err)
	}
}

func TestHostCoverageTapFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "records.jsonl")
	tap, err := NewWiretapExtension(WiretapOptions{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ec := ExtensionContext{}
	if rows, err := tap.ReadSink(); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if rows, err := tap.ReadSink(); err != nil || len(rows) != 0 {
		t.Fatal(rows, err)
	}
	if err := tap.Start(ctx, ec); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"archive", "update", "members", "runtime"} {
		if _, err := tap.OnEvent(ctx, BackboneEvent{Kind: kind, Name: "demo"}, ec); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := tap.ReadSink()
	if err != nil || len(rows) != 4 || rows[0]["at"] == "" || rows[1]["changes"] == nil || rows[2]["changes"] == nil {
		t.Fatal(rows, err)
	}
	if err := os.WriteFile(path, []byte("not json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := tap.ReadSink(); err == nil {
		t.Fatal("accepted malformed JSON")
	}
	blocked, err := NewWiretapExtension(WiretapOptions{Path: filepath.Join(path, "blocked")})
	if err != nil {
		t.Fatal(err)
	}
	if err := blocked.Start(ctx, ec); err == nil {
		t.Fatal("unexpected directory creation")
	}
	if _, err := blocked.OnEvent(ctx, BackboneEvent{Kind: "archive"}, ec); err == nil {
		t.Fatal("unexpected successful write")
	}
	for _, raw := range [][]byte{{0}, {0, 0, 0, 0}, {2, 0, 0, 1}, {0, 0, 0, 2, 1}, {0, 0, 0, 1, 1}} {
		if _, err := readProtobufSink(raw); err == nil {
			t.Fatal("invalid frame accepted", raw)
		}
		tap.recoverProtobufSeenLocked(raw)
	}
}
