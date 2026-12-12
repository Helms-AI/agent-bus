package spi

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Compare the typed Go port against the pinned producer schema offline. Runtime
// messaging must never depend on the catalogue or a code generator being online.
type contractShape struct {
	Properties map[string]json.RawMessage
}
type operationShape struct {
	InputSchema  contractShape
	OutputSchema contractShape
}
type pinnedContract struct {
	ID         string
	Version    string
	Operations map[string]operationShape
	Models     map[string]contractShape
}
type lockedVersion struct {
	ResolvedVersion string
	ContractSHA256  string
}
type contractLock struct {
	Contracts map[string]lockedVersion
}

func checkFields(t *testing.T, name string, typ reflect.Type, spec contractShape) {
	t.Helper()
	fields := make([]string, 0, typ.NumField())
	for field := range typ.Fields() {
		tag, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		fields = append(fields, tag)
	}
	slices.Sort(fields)
	if want := slices.Sorted(maps.Keys(spec.Properties)); !slices.Equal(fields, want) {
		t.Errorf("%s has %v, contract requires %v", name, fields, want)
	}
}

func TestMessagingContractParity(t *testing.T) {
	data, err := os.ReadFile("../../testdata/spi/agent-messaging.json")
	if err != nil {
		t.Fatal(err)
	}
	lockJSON, err := os.ReadFile("../../harness-spi.lock.json")
	if err != nil {
		t.Fatal(err)
	}
	var lock contractLock
	if err := json.Unmarshal(lockJSON, &lock); err != nil {
		t.Fatal(err)
	}
	var schema pinnedContract
	if err := json.Unmarshal(data, &schema); err != nil {
		t.Fatal(err)
	}
	pin := lock.Contracts[ContractAgentMessaging]
	if schema.ID != ContractAgentMessaging || schema.Version != ContractAgentMessagingVersion || pin.ResolvedVersion != schema.Version || fmt.Sprintf("%x", sha256.Sum256(data)) != pin.ContractSHA256 {
		t.Fatal("messaging version or digest drifted from the lockfile")
	}
	bindings := maps.Clone(schema.Operations)
	check := func(op string, input, output reflect.Type) {
		spec, ok := bindings[op]
		if !ok {
			t.Fatalf("%s missing from %s", op, schema.ID)
		}
		checkFields(t, op+" input", input, spec.InputSchema)
		checkFields(t, op+" output", output, spec.OutputSchema)
		delete(bindings, op)
	}
	check("status", reflect.TypeFor[MessagingStatusParams](), reflect.TypeFor[MessagingStatusResult]())
	for _, op := range []string{"send", "ask", "reply"} {
		check(op, reflect.TypeFor[MessagingSendParams](), reflect.TypeFor[MessagingSendResult]())
	}
	check("inbox", reflect.TypeFor[MessagingInboxParams](), reflect.TypeFor[MessagingInboxResult]())
	check("rooms", reflect.TypeFor[MessagingRoomsParams](), reflect.TypeFor[MessagingRoomsResult]())
	check("peers", reflect.TypeFor[MessagingPeersParams](), reflect.TypeFor[MessagingPeersResult]())
	check("ack", reflect.TypeFor[MessagingAckParams](), reflect.TypeFor[MessagingAckResult]())
	check("outstanding", reflect.TypeFor[MessagingOutstandingParams](), reflect.TypeFor[MessagingOutstandingResult]())
	check("webhook-verify", reflect.TypeFor[MessagingWebhookVerifyParams](), reflect.TypeFor[MessagingWebhookVerifyResult]())
	if len(bindings) > 0 {
		t.Fatalf("untested operations: %v", slices.Sorted(maps.Keys(bindings)))
	}
	checkFields(t, "message", reflect.TypeFor[AgentMessage](), schema.Models["AgentMessage"])
	checkFields(t, "room", reflect.TypeFor[AgentMessagingRoom](), schema.Models["AgentMessagingRoom"])
	checkFields(t, "peer", reflect.TypeFor[AgentMessagingPeer](), schema.Models["AgentMessagingPeer"])
}
