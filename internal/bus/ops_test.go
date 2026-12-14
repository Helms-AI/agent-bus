package bus

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/reactions"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/nats-io/nats.go"
)

func TestParseTTLDurationUnits(t *testing.T) {
	tests := []struct {
		raw     string
		seconds float64
	}{
		{"0", 0},
		{"15", 15},
		{"2.5s", 2.5},
		{"1.5m", 90},
		{"2h", 7200},
		{"0.5d", 43200},
	}
	for _, tt := range tests {
		t.Run(tt.raw, func(t *testing.T) {
			got, err := ParseTTLDuration(tt.raw)
			if err != nil || got == nil || *got != tt.seconds {
				t.Fatalf("ParseTTLDuration(%q) = %v, %v; want %v seconds", tt.raw, got, err, tt.seconds)
			}
		})
	}

	if got, err := ParseTTLDuration(""); err != nil || got != nil {
		t.Fatalf("empty TTL = %v, %v; want default TTL", got, err)
	}
	for _, raw := range []string{"-1m", "m", "1w", "1h30m"} {
		if got, err := ParseTTLDuration(raw); err == nil || got != nil {
			t.Errorf("invalid TTL %q returned %v, %v", raw, got, err)
		}
	}
}

func TestFindNatsAdapterConfigOrdersEligibleNames(t *testing.T) {
	cfg := &config.Config{Raw: map[string]any{"adapters": map[string]any{
		"a-invalid": "unconfigured",
		"b-local":   map[string]any{"type": "local"},
		"nats":      map[string]any{"namespace": "primary"},
		"z-backup":  map[string]any{"type": "nats", "namespace": "backup"},
	}}}
	name, client, ok := FindNatsAdapterConfig(cfg)
	if !ok || name != "nats" || client.Namespace != "primary" {
		t.Fatalf("primary adapter = %q in namespace %q, available=%v", name, client.Namespace, ok)
	}
	adapters := cfg.Raw["adapters"].(map[string]any)
	delete(adapters, "nats")
	name, client, ok = FindNatsAdapterConfig(cfg)
	if !ok || name != "z-backup" || client.Namespace != "backup" {
		t.Fatalf("named adapter = %q in namespace %q, available=%v", name, client.Namespace, ok)
	}
	delete(adapters, "z-backup")
	for _, absent := range []*config.Config{nil, cfg} {
		if name, _, ok := FindNatsAdapterConfig(absent); name != "" || ok {
			t.Fatalf("no NATS adapter expected, got %q, available=%v", name, ok)
		}
	}
}

func TestSyncRoomsRefreshesVisibleRoomsAndPrunesStaleCache(t *testing.T) {
	ctx := t.Context()
	owner, observer := conversationPeers(t, true)
	origin, err := owner.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = origin.Close() })
	view, err := observer.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = view.Close() })

	for _, name := range []string{"public-room", "private-room"} {
		private := name == "private-room"
		if _, err := origin.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
			Name: name, Purpose: "Fixture room",
		}, &private); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"old-room", "private-room"} {
		if err := view.State.PutRoom(ctx, map[string]any{"name": name, "state": "open"}); err != nil {
			t.Fatal(err)
		}
	}
	syncAndCheck := func(room string, want []string) {
		t.Helper()
		got, err := view.SyncRooms(ctx, room)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got["merged"], want) || !reflect.DeepEqual(got["errors"], []map[string]any{}) {
			t.Fatalf("sync %q = %#v; want merged %v with no errors", room, got, want)
		}
	}
	syncAndCheck("public-room", []string{"public-room"})
	if room, err := view.State.GetRoom(ctx, "old-room"); err != nil || room == nil {
		t.Fatalf("single-room sync removed an unrelated cached room: %v, %v", room, err)
	}
	syncAndCheck("private-room", []string{})
	syncAndCheck("", []string{"public-room"})
	for _, name := range []string{"old-room", "private-room"} {
		if room, err := view.State.GetRoom(ctx, name); err != nil || room != nil {
			t.Fatalf("cache still exposes %q: %v, %v", name, room, err)
		}
	}
	if room, err := view.State.GetRoom(ctx, "public-room"); err != nil || room["purpose"] != "Fixture room" {
		t.Fatalf("visible room metadata was not refreshed: %v, %v", room, err)
	}
}

func TestArchiveSubjectClosesOnlyMatchingOpenRooms(t *testing.T) {
	ctx := t.Context()
	peer := conversationPeerFactory(t, false)("owner")
	bc, err := peer.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bc.Close() })

	private := false
	for _, fixture := range []struct{ name, subject string }{
		{"review-one", "release review"},
		{"review-two", "release review"},
		{"support", "operator support"},
	} {
		if _, err := bc.Router.Rooms.Create(ctx, adapters.CreateRoomInput{
			Name: fixture.name, Subject: &fixture.subject,
		}, &private); err != nil {
			t.Fatal(err)
		}
	}

	first, err := bc.ArchiveSubject(ctx, "release review")
	if err != nil || len(first) != 2 {
		t.Fatalf("archive matching rooms = %v, %v; want two archived rooms", first, err)
	}
	want := map[string]bool{"review-one": true, "review-two": true}
	for _, entry := range first {
		name, _ := entry["room"].(string)
		if !want[name] || entry["ok"] != true {
			t.Fatalf("unexpected archive result: %v", entry)
		}
		delete(want, name)
	}
	repeated, err := bc.ArchiveSubject(ctx, "release review")
	if err != nil || !reflect.DeepEqual(repeated, []map[string]any{}) {
		t.Fatalf("repeated archive = %v, %v; want empty result", repeated, err)
	}
	remaining, err := bc.ArchiveSubject(ctx, "operator support")
	if err != nil || !reflect.DeepEqual(remaining, []map[string]any{{"room": "support", "ok": true}}) {
		t.Fatalf("archive unrelated subject = %v, %v; want the still-open support room", remaining, err)
	}
}

func TestFormatSendResultKeepsPartialDeliveryAndCorrelation(t *testing.T) {
	type deliveryReceipt struct {
		Adapter string               `json:"adapter"`
		Receipt adapters.SendReceipt `json:"receipt"`
	}
	type operatorReceipt struct {
		SubmissionID string                `json:"submission_id"`
		Envelope     envelope.Envelope     `json:"envelope"`
		Delivered    []deliveryReceipt     `json:"delivered"`
		Failed       []router.RouteFailure `json:"failed"`
		Notices      []string              `json:"notices"`
		Mentions     []string              `json:"mentions"`
		Responders   []string              `json:"responders"`
	}

	room := "review-room"
	attention := envelope.Attention{Mentions: []string{"guest", "peer"}, Responders: []string{"peer"}}
	message := &envelope.Envelope{
		ID: "message", From: "sender", To: room, Room: &room, Thread: "release-review",
		Marker: "QUESTION", Needs: "answer", Refs: []string{attention.Reference()},
	}
	delivered := &adapters.SendReceipt{Adapter: "local", ID: "receipt", Duplicate: true, Delivered: []string{room}}
	failed := []router.RouteFailure{{Adapter: "relay", Code: "network", Error: "temporarily unavailable"}}
	notices := []string{"Relay delivery pending"}
	data, err := json.Marshal(FormatSendResult(&router.SendResult{
		Envelope: message, Receipts: []*adapters.SendReceipt{delivered}, Failed: failed, Notices: notices,
	}, "submission"))
	if err != nil {
		t.Fatal(err)
	}
	var got operatorReceipt
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SubmissionID != "submission" || got.Envelope.ID != message.ID ||
		got.Envelope.Thread != message.Thread || got.Envelope.ReplyTo != nil {
		t.Fatalf("message correlation did not survive serialization: %s", data)
	}
	if !reflect.DeepEqual(got.Delivered, []deliveryReceipt{{Adapter: "local", Receipt: *delivered}}) ||
		!reflect.DeepEqual(got.Failed, failed) || !reflect.DeepEqual(got.Notices, notices) {
		t.Fatalf("partial delivery receipt lost route results: %s", data)
	}
	if !reflect.DeepEqual(got.Mentions, attention.Mentions) || !reflect.DeepEqual(got.Responders, attention.Responders) {
		t.Fatalf("receipt lost attention metadata: %s", data)
	}
}

func TestFormatSendResultUsesEmptyReceiptArrays(t *testing.T) {
	result := FormatSendResult(&router.SendResult{Envelope: &envelope.Envelope{ID: "message"}}, "")
	for _, key := range []string{"delivered", "failed", "notices", "skipped", "missing", "auto_archived"} {
		got, err := json.Marshal(result[key])
		if err != nil || string(got) != "[]" {
			t.Errorf("receipt field %q = %s, %v; want an empty JSON array", key, got, err)
		}
	}
	for _, key := range []string{"submission_id", "mentions", "responders"} {
		if _, present := result[key]; present {
			t.Errorf("empty optional receipt field %q should be omitted", key)
		}
	}
}

func TestAckUsesSelectionAndRejectsInvalidRequests(t *testing.T) {
	ctx := t.Context()
	a, b := conversationPeers(t, false)
	sender, err := a.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sender.Close() })
	reader, err := b.openContext(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = reader.Close() })

	send := func(thread string) string {
		t.Helper()
		result, err := sender.SendTyped(ctx, SendOptions{
			To: reader.Endpoint, Marker: "PROGRESS", Thread: thread,
			Subject: "Delivery update", Body: "The review is ready.", Needs: "none",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result.Envelope.ID
	}
	selected := send("release-review")
	other := send("support")
	for _, opts := range []AckOptions{{}, {IDs: []string{selected}, All: true}, {IDs: []string{"missing"}}} {
		if result, err := reader.Ack(ctx, opts); err == nil || result != nil {
			t.Errorf("invalid ack selection %+v returned %v, %v", opts, result, err)
		}
	}
	check := func(opts AckOptions, want []string) {
		t.Helper()
		result, err := reader.Ack(ctx, opts)
		if err != nil || !reflect.DeepEqual(result["acked"], want) {
			t.Fatalf("ack %+v = %v, %v; want %v", opts, result, err, want)
		}
	}
	check(AckOptions{Thread: "release-review", NoReply: true}, []string{selected})
	check(AckOptions{Thread: "release-review", NoReply: true}, []string{})
	check(AckOptions{IDs: []string{other}, NoReply: true}, []string{other})
}

func TestThreadsCombinesInboxAndOutboxWithoutConsumingMessages(t *testing.T) {
	ctx := t.Context()
	a, b := conversationPeers(t, false)
	open := func(peer *MultiContractSPIHandler) *Context {
		t.Helper()
		bc, err := peer.openContext(ctx, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bc.Close() })
		return bc
	}
	alpha, beta := open(a), open(b)
	send := func(sender, recipient *Context, thread string) string {
		t.Helper()
		result, err := sender.SendTyped(ctx, SendOptions{
			To: recipient.Endpoint, Marker: "PROGRESS", Thread: thread,
			Subject: "Conversation update", Body: "The update is ready.", Needs: "none",
		})
		if err != nil {
			t.Fatal(err)
		}
		return result.Envelope.ID
	}
	send(alpha, beta, "release-review")
	inbound := send(beta, alpha, "release-review")
	send(alpha, beta, "support")
	check := func(unhandled int) {
		t.Helper()
		rows, err := alpha.Threads(ctx)
		if err != nil || len(rows) != 2 {
			t.Fatalf("threads = %v, %v; want two direct conversations", rows, err)
		}
		for _, row := range rows {
			if row["room"] != "-" || row["last_ts"] == "" {
				t.Errorf("invalid direct thread summary: %v", row)
			}
			switch row["thread"] {
			case "release-review":
				if row["messages"] != 2 || row["unhandled"] != unhandled {
					t.Errorf("mixed conversation summary = %v; want two posts and %d unhandled", row, unhandled)
				}
			case "support":
				if row["messages"] != 1 || row["unhandled"] != 0 {
					t.Errorf("sent-only conversation summary = %v; want one post and zero unhandled", row)
				}
			default:
				t.Errorf("unexpected thread summary: %v", row)
			}
		}
		if rows[0]["last_ts"].(string) < rows[1]["last_ts"].(string) {
			t.Errorf("threads are not sorted newest first: %v", rows)
		}
	}
	check(1)
	check(1)
	if _, err := alpha.Ack(ctx, AckOptions{IDs: []string{inbound}, NoReply: true}); err != nil {
		t.Fatal(err)
	}
	check(0)
}

func TestOpenReactionStorePersistsAcrossConnections(t *testing.T) {
	route := conversationBroker(t)
	ctx := t.Context()
	pool := natsutil.NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
	}}
	writer, release, err := OpenReactionStore(ctx, cfg, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	result, err := writer.Add(ctx, reactions.MutateInput{TargetID: "review-post", Emoji: "eyes", Actor: "reviewer"})
	release()
	if err != nil || !result.Changed || result.Summary.Total != 1 {
		t.Fatalf("first reaction = %v, %v", result, err)
	}
	reader, closeReader, err := OpenReactionStore(ctx, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeReader)
	if reader.Backend() != "nats-jetstream" || reader.Bucket() != writer.Bucket() {
		t.Fatalf("independent store opened backend %q, bucket %q", reader.Backend(), reader.Bucket())
	}
	summary, err := reader.Get(ctx, "review-post")
	if err != nil || summary.Total != 1 {
		t.Fatalf("persisted reaction = %v, %v; want one", summary, err)
	}

	// The same API uses local state when no NATS route is configured.
	local, closeLocal, err := OpenReactionStore(ctx, &config.Config{Raw: map[string]any{"root": t.TempDir()}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeLocal)
	summary, err = local.Get(ctx, "review-post")
	if err != nil || summary.Total != 0 {
		t.Fatalf("local state saw a broker reaction: %v, %v", summary, err)
	}
}

func TestExtensionDiagnosticsPreferLiveLogsWithSnapshotFallback(t *testing.T) {
	route := conversationBroker(t)
	ctx := t.Context()
	pool := natsutil.NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
	}}
	js, _, release, err := OpenNatsJS(ctx, cfg, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	buckets, err := natsutil.ExtensionPackageBuckets(route.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KV(buckets.State, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []extensions.SupervisedExtensionState{
		{Name: "relay", SupervisorID: "primary", FSMState: "quarantined", RecentStderr: []string{"starting", "stopping", "stopped"}},
		{Name: "quiet", SupervisorID: "primary", FSMState: "stopped"},
	} {
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kv.Put(state.Name, raw); err != nil {
			t.Fatal(err)
		}
	}

	status, err := SupervisorStatusSnapshot(ctx, cfg, nil, pool)
	if err != nil || status["namespace"] != route.Namespace {
		t.Fatalf("supervisor status = %v, %v", status, err)
	}
	got, err := FetchExtensionLogs(ctx, cfg, nil, pool, "relay", 2)
	if err != nil || got["source"] != "state_snapshot" || got["supervisor_id"] != "primary" ||
		got["fsm_state"] != extensions.FSMQuarantined || !reflect.DeepEqual(got["lines"], []string{"stopping", "stopped"}) {
		t.Fatalf("cached log tail = %v, %v", got, err)
	}
	got, err = FetchExtensionLogs(ctx, cfg, nil, pool, "quiet", 0)
	if err != nil || !reflect.DeepEqual(got["lines"], []string{}) {
		t.Fatalf("quiet extension logs = %v, %v; want empty list", got, err)
	}
	if got, err := FetchExtensionLogs(ctx, cfg, nil, pool, "missing", 1); err == nil || got != nil {
		t.Fatalf("missing extension logs = %v, %v; want error", got, err)
	}

	subject, err := natsutil.ExtensionControlSubject(route.Namespace, "relay", "logs")
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan []byte, 1)
	sub, err := js.Conn.Subscribe(subject, func(msg *nats.Msg) {
		requests <- msg.Data
		_ = msg.Respond([]byte(`{"ok":true,"source":"worker","lines":["live worker log"]}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := js.Conn.Flush(); err != nil {
		t.Fatal(err)
	}
	got, err = FetchExtensionLogs(ctx, cfg, nil, pool, "relay", 7)
	if err != nil || got["source"] != "worker" || !reflect.DeepEqual(got["lines"], []any{"live worker log"}) {
		t.Fatalf("live extension logs = %v, %v", got, err)
	}
	var request struct {
		Lines int `json:"lines"`
	}
	if err := json.Unmarshal(<-requests, &request); err != nil || request.Lines != 7 {
		t.Fatalf("live request = %+v, %v; want limit 7", request, err)
	}
}

func TestExtensionPausePersistsWithoutNats(t *testing.T) {
	ctx := t.Context()
	cfg := &config.Config{Raw: map[string]any{"root": t.TempDir()}}
	for _, paused := range []bool{true, false} {
		if err := SetExtensionPaused(ctx, cfg, nil, nil, "relay", paused); err != nil {
			t.Fatal(err)
		}
		store := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
		got, err := store.IsPaused(ctx, "relay")
		_ = store.Close()
		if err != nil || got != paused {
			t.Fatalf("persisted pause = %v, %v; want %v", got, err, paused)
		}
	}
}

func TestExtensionPauseUpdatesSharedCheckpoint(t *testing.T) {
	ctx := t.Context()
	route := conversationBroker(t)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
	}}
	js, cc, release, err := OpenNatsJS(ctx, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	buckets, err := natsutil.ExtensionPackageBuckets(cc.Namespace)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint, err := extensions.NewKVExtensionStore(ctx, extensions.KVStoreOptions{
		Client: js, ClientConfig: cc, Bucket: buckets.Checkpoint, DLQBucket: buckets.DLQ, Prefix: "ext",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = checkpoint.Close() })
	pool := natsutil.NewConnectionPool()
	t.Cleanup(pool.CloseAll)

	for _, step := range []struct {
		name      string
		paused    bool
		wantRelay bool
		wantAudit bool
	}{
		{"ALL", true, true, true},
		{"relay", true, true, true},
		{"ALL", false, true, false},
		{"relay", false, false, false},
	} {
		if err := SetExtensionPaused(ctx, cfg, nil, pool, step.name, step.paused); err != nil {
			t.Fatal(err)
		}
		for name, want := range map[string]bool{"relay": step.wantRelay, "audit": step.wantAudit} {
			got, err := checkpoint.IsPaused(ctx, name)
			if err != nil || got != want {
				t.Fatalf("after setting %q pause=%v, remote %q pause = %v, %v; want %v",
					step.name, step.paused, name, got, err, want)
			}
		}
	}
}

func TestExtensionDeadLettersMergeAndPurgeAcrossStores(t *testing.T) {
	ctx := t.Context()
	route := conversationBroker(t)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
		"extensions": map[string]any{"relay": map[string]any{}, "audit": map[string]any{}},
	}}
	pool := natsutil.NewConnectionPool()
	t.Cleanup(pool.CloseAll)
	remote, release, err := openNatsKVExtensionStore(ctx, cfg, nil, pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	local := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
	t.Cleanup(func() { _ = local.Close() })
	add := func(store extensions.Store, name, id string) {
		t.Helper()
		if _, err := store.AddDeadLetter(ctx, name, extensions.DeadLetterRecord{
			ID: id, Extension: name, Attempts: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	add(local, "relay", "shared")
	add(remote, "relay", "shared")
	add(remote, "relay", "remote")
	add(local, "audit", "shared")

	check := func(name string, limit int, want []string) {
		t.Helper()
		rows, err := ListExtensionDeadLetters(ctx, cfg, nil, pool, name, limit)
		if err != nil {
			t.Fatal(err)
		}
		got := make([]string, 0, len(rows))
		for _, row := range rows {
			got = append(got, row.Extension+"/"+row.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("list %q (limit %d) = %v; want %v", name, limit, got, want)
		}
	}
	check("", 0, []string{"audit/shared", "relay/shared", "relay/remote"})
	check("relay", 1, []string{"relay/shared"})
	if _, err := PurgeExtensionDeadLetters(ctx, cfg, nil, pool, "relay"); err != nil {
		t.Fatal(err)
	}
	check("relay", 0, []string{})
	check("", 0, []string{"audit/shared"})
}

func TestExtensionDeadLetterReplayUsesActiveSupervisor(t *testing.T) {
	ctx := t.Context()
	route := conversationBroker(t)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
	}}
	js, cc, release, err := OpenNatsJS(ctx, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	subject, err := natsutil.ExtensionControlSubject(cc.Namespace, "relay", "dlq_replay")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := js.Conn.Subscribe(subject, func(msg *nats.Msg) {
		if len(msg.Data) == 0 {
			_ = msg.Respond([]byte(`{"ok":true,"queued":true}`))
			return
		}
		var request struct {
			ID    string `json:"id"`
			Limit int    `json:"limit"`
		}
		if err := json.Unmarshal(msg.Data, &request); err != nil || request.ID != "selected" || request.Limit != 2 {
			_ = msg.Respond([]byte(`{"ok":false,"error":"wrong replay selection"}`))
			return
		}
		_ = msg.Respond([]byte(`{"ok":true,"result":{"replayed":1}}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := js.Conn.Flush(); err != nil {
		t.Fatal(err)
	}

	got, err := ReplayExtensionDeadLetters(ctx, cfg, nil, nil, nil, nil, nil, "relay", "selected", 2)
	if err != nil || got["source"] != "supervisor" || got["replayed"] != float64(1) {
		t.Fatalf("selected replay = %v, %v; want supervisor result", got, err)
	}
	got, err = ReplayExtensionDeadLetters(ctx, cfg, nil, nil, nil, nil, nil, "relay", "", 0)
	if err != nil || got["queued"] != true {
		t.Fatalf("unfiltered replay = %v, %v; want queued response", got, err)
	}
	got, err = ReplayExtensionDeadLetters(ctx, cfg, nil, nil, nil, nil, nil, "relay", "missing", 2)
	if err == nil || err.Error() != "wrong replay selection" || got != nil {
		t.Fatalf("rejected replay = %v, %v; want supervisor error", got, err)
	}
}

func TestExtensionDeadLetterPurgeCountsSupervisorAndLocalRecords(t *testing.T) {
	ctx := t.Context()
	route := conversationBroker(t)
	cfg := &config.Config{Raw: map[string]any{
		"root": t.TempDir(),
		"adapters": map[string]any{"nats": map[string]any{
			"servers": route.Servers, "namespace": route.Namespace, "provision": true,
		}},
	}}
	local := extensions.NewFileExtensionStore(filepath.Join(cfg.Root(), "state"), false)
	t.Cleanup(func() { _ = local.Close() })
	if _, err := local.AddDeadLetter(ctx, "relay", extensions.DeadLetterRecord{
		ID: "failed-delivery", Extension: "relay", Attempts: 1,
	}); err != nil {
		t.Fatal(err)
	}

	js, cc, release, err := OpenNatsJS(ctx, cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	subject, err := natsutil.ExtensionControlSubject(cc.Namespace, "relay", "dlq_purge")
	if err != nil {
		t.Fatal(err)
	}
	sub, err := js.Conn.Subscribe(subject, func(msg *nats.Msg) {
		_ = msg.Respond([]byte(`{"ok":true,"purged":2}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sub.Unsubscribe() })
	if err := js.Conn.Flush(); err != nil {
		t.Fatal(err)
	}

	total, err := PurgeExtensionDeadLetters(ctx, cfg, nil, nil, "relay")
	if err != nil || total != 3 {
		t.Fatalf("purged %d records, %v; want one local record and two supervisor records", total, err)
	}
	rows, err := local.ListDeadLetters(ctx, "relay", 0)
	if err != nil || len(rows) != 0 {
		t.Fatalf("local records after purge = %v, %v; want none", rows, err)
	}
}
