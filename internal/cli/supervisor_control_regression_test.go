package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/nats-io/nats.go"
)

func TestCLISupervisorDiagnosticsUseExactControlTarget(t *testing.T) {
	broker, stop := startEmbeddedTestNats(t)
	t.Cleanup(stop)
	const ns = "cli-control"
	const name = "fixture-worker"
	f := newAdminFixture(t, map[string]map[string]any{
		"local": {"type": "local"},
		"nats":  {"type": "nats", "servers": []string{broker}, "namespace": ns, "provision": true},
	})
	js, err := natsutil.OpenJetStream(t.Context(), natsutil.ClientConfig{Servers: []string{broker}, Namespace: ns}, f.Env)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(js.Close)
	buckets, err := js.ProvisionExtensionBuckets(ns)
	if err != nil {
		t.Fatal(err)
	}
	kv, err := js.KV(buckets.State, false)
	if err != nil {
		t.Fatal(err)
	}
	node := extensions.SupervisorNodeInfo{SupervisorID: "fixture-supervisor", Namespace: ns, ActiveLeases: []string{name}}
	state := extensions.SupervisedExtensionState{Name: name, SupervisorID: node.SupervisorID,
		FSMState: extensions.FSMReady, RecentStderr: []string{"early snapshot", "latest snapshot"}}
	for key, raw := range map[string][]byte{
		"_supervisor." + node.SupervisorID: mustCLIFixtureJSON(t, node),
		name:                               mustCLIFixtureJSON(t, state),
	} {
		if _, err := kv.Put(key, raw); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := adminJSON[struct {
		Nodes      []extensions.SupervisorNodeInfo                `json:"nodes"`
		Extensions map[string]extensions.SupervisedExtensionState `json:"extensions"`
	}](t, f, "extension", "supervisor")
	if len(snapshot.Nodes) != 1 || snapshot.Nodes[0].SupervisorID != node.SupervisorID ||
		snapshot.Extensions[name].FSMState != extensions.FSMReady {
		t.Fatalf("supervisor inventory did not report the selected namespace: %+v", snapshot)
	}

	logs := adminJSON[struct {
		Lines  []string `json:"lines"`
		Source string   `json:"source"`
	}](t, f, "extension", "logs", name, "--lines", "1")
	if logs.Source != "state_snapshot" || !slices.Equal(logs.Lines, []string{"latest snapshot"}) {
		t.Fatalf("offline controller did not use the last stored log line: %+v", logs)
	}

	calls := make(chan string, 3)
	for op, reply := range map[string]cliControlReply{
		"restart": {OK: true}, "unquarantine": {OK: false}, "logs": {OK: true, Lines: []string{"live stderr fixture"}},
	} {
		subject, err := natsutil.ExtensionControlSubject(ns, name, op)
		if err != nil {
			t.Fatal(err)
		}
		payload := mustCLIFixtureJSON(t, reply)
		sub, err := js.Conn.Subscribe(subject, func(msg *nats.Msg) {
			if op == "logs" {
				var params struct {
					Lines int `json:"lines"`
				}
				if err := json.Unmarshal(msg.Data, &params); err != nil || params.Lines != 2 {
					t.Errorf("log request ignored its requested bound: %+v (%v)", params, err)
				}
			}
			calls <- op
			if err := msg.Respond(payload); err != nil {
				t.Errorf("responding to fixture controller: %v", err)
			}
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sub.Unsubscribe() })
	}
	if err := js.Conn.Flush(); err != nil {
		t.Fatal(err)
	}
	if reply := adminJSON[cliControlReply](t, f, "extension", "restart", name); !reply.OK {
		t.Fatalf("restart did not return acknowledgment: %+v", reply)
	}
	code, stdout, stderr := runCLITest(t, f.Root, f.Env, "", "extension", "unquarantine", name, "--json")
	if code != ExitError || !strings.Contains(stdout, `"ok": false`) || stderr != "" {
		t.Fatalf("negative control receipt did not cause failure: %d %q %q", code, stdout, stderr)
	}
	code, stdout, stderr = runCLITest(t, f.Root, f.Env, "", "extension", "logs", name, "--lines", "2")
	if code != ExitOK || stdout != "live stderr fixture\n" || stderr != "" {
		t.Fatalf("live logs did not replace snapshot fallback: %d %q %q", code, stdout, stderr)
	}
	for _, op := range []string{"restart", "unquarantine", "logs"} {
		select {
		case got := <-calls:
			if got != op {
				t.Fatalf("control command reached %s, expected %s", got, op)
			}
		default:
			t.Fatalf("missing expected operation %s", op)
		}
	}
}

type cliControlReply struct {
	OK    bool     `json:"ok"`
	Lines []string `json:"lines,omitempty"`
}

type cliFixtureJSON interface {
	extensions.SupervisorNodeInfo | extensions.SupervisedExtensionState | cliControlReply
}

func mustCLIFixtureJSON[T cliFixtureJSON](t *testing.T, value T) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
