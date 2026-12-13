package authority

import (
	"context"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/wire"
)

func TestAuthorityPrivateRoomCreateLeaveAndProtocolAdmitBarrier(t *testing.T) {
	url, stopBroker := startTestJetStreamServer(t)
	defer stopBroker()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	dir := identity.NewFileDirectory(t.TempDir())
	protoRoot := t.TempDir()
	if _, err := protocol.InitKeys(protoRoot, nil); err != nil {
		t.Fatalf("InitKeys: %v", err)
	}
	authProtoReg, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root:       protoRoot,
		Publishers: []string{"admin"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer authProtoReg.Close()
	protoRT := protocol.OpenRuntime(authProtoReg)

	authJS, err := natsutil.OpenJetStream(ctx, natsutil.ClientConfig{
		Servers:   []string{url},
		Namespace: "hardbus",
		Provision: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer authJS.Close()

	alphaID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "claude", Principal: "alpha", Session: "s-alpha", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	outsiderID, err := identity.EnsureIdentity(ctx, identity.EnsureOptions{
		Root: t.TempDir(), CWD: t.TempDir(), Host: "codex", Principal: "outsider", Session: "s-outsider", Directory: dir,
	})
	if err != nil {
		t.Fatal(err)
	}
	regMap := map[string]any{
		"agents": map[string]any{
			"alpha":    map[string]any{"may_send": "*", "identity_devices": []string{alphaID.Device}},
			"outsider": map[string]any{"may_send": "*", "identity_devices": []string{outsiderID.Device}},
		},
	}

	readyCh := make(chan struct{})
	auth, err := New(authJS, Options{
		Client:          natsutil.ClientConfig{Servers: []string{url}, Namespace: "hardbus"},
		Provision:       true,
		Directory:       dir,
		Registry:        regMap,
		ProtocolRuntime: protoRT,
		OnReady:         func() { close(readyCh) },
	})
	if err != nil {
		t.Fatal(err)
	}
	serveErr := make(chan error, 1)
	go func() { serveErr <- auth.Serve(ctx) }()
	select {
	case <-readyCh:
	case err := <-serveErr:
		t.Fatalf("authority Serve failed early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("authority did not become ready")
	}

	alphaAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: "hardbus"},
		Agent:     alphaID.Address,
		Principal: "alpha",
		Identity:  alphaID,
		WireCodec: wire.CodecProtobufV2,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer alphaAd.Close()

	outsiderAd, err := adapters.NewNatsAdapter(adapters.NatsOptions{
		Config:    natsutil.ClientConfig{Servers: []string{url}, Namespace: "hardbus"},
		Agent:     outsiderID.Address,
		Principal: "outsider",
		Identity:  outsiderID,
		WireCodec: wire.CodecJSONV1,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer outsiderAd.Close()

	// 1. Alpha creates a private room.
	created, err := alphaAd.CreateRoom(ctx, adapters.CreateRoomInput{
		Name:    "vault-room",
		Purpose: "Confidential",
		Private: true,
		Refs:    []string{"doc:secret/plan"},
	})
	if err != nil || !created.Created {
		t.Fatalf("alpha CreateRoom failed: res=%+v err=%v", created, err)
	}

	// Idempotent CreateRoom by existing member alpha succeeds with Created=false.
	again, err := alphaAd.CreateRoom(ctx, adapters.CreateRoomInput{Name: "vault-room", Private: true})
	if err != nil || again.Created {
		t.Fatalf("expected member idempotent CreateRoom Created=false, got res=%+v err=%v", again, err)
	}

	// Uninvited outsider probing via CreateRoom receives room_conflict (no metadata leaked).
	if _, err := outsiderAd.CreateRoom(ctx, adapters.CreateRoomInput{Name: "vault-room", Private: true}); !buserr.HasCode(err, "room_conflict") {
		t.Fatalf("expected room_conflict for uninvited outsider CreateRoom, got %v", err)
	}

	// Uninvited outsider probing via Leave receives no_room (identical to nonexistent room; no metadata leaked).
	if _, err := outsiderAd.Leave(ctx, "vault-room"); !buserr.HasCode(err, "no_room") {
		t.Fatalf("expected no_room for uninvited outsider Leave on private room, got %v", err)
	}

	// 2. Publish a seq=1 protocol with closed marker vocabulary (only PROGRESS allowed, not QUESTION)
	//    and wire BeforeActivate to invoke alphaAd.ProtocolBarrier!
	barrierCalled := false
	pubReg, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root:       protoRoot,
		Publishers: []string{"admin"},
		BeforeActivate: func(ctx context.Context, prev, next *protocol.ActivationRecord, staged map[string]any) error {
			res, bErr := alphaAd.ProtocolBarrier(ctx, prev, next, staged)
			if bErr != nil {
				return bErr
			}
			if res["ok"] != true {
				t.Errorf("expected barrier ok=true, got %+v", res)
			}
			barrierCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pubReg.Close()

	bundle := map[string]any{
		"schema":              1,
		"id":                  "strict-v1",
		"title":               "Strict protocol",
		"allow_other_markers": false,
		"wire_codec":          wire.CodecProtobufV2,
		"capabilities":        []string{"wire-protobuf-v2"},
		"rules": map[string]any{
			"PROGRESS": map[string]any{"description": "Allowed progress update"},
		},
	}
	pubRes, err := pubReg.Publish(ctx, bundle, protocol.PublishOptions{Actor: "admin"})
	if err != nil {
		t.Fatalf("Publish seq=1 with ProtocolBarrier failed: %v", err)
	}
	if pubRes.Sequence != 1 || !barrierCalled {
		t.Fatalf("expected published sequence 1 and barrierCalled=true, got seq=%d barrier=%v", pubRes.Sequence, barrierCalled)
	}

	// 3. Authority.execSend must reject a genesis-stamped (seq=0) envelope attempting to bypass seq=1 rules!
	genesisHead, err := protocol.BuiltinGenesis(protocol.BuiltinProtocol())
	if err != nil {
		t.Fatal(err)
	}
	staleEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		From:    alphaID.Address,
		To:      outsiderID.Address,
		Marker:  "QUESTION",
		Subject: "Bypass attempt",
		Body:    "Trying to bypass active protocol using genesis.",
		Protocol: &envelope.ProtocolRef{
			ID:       genesisHead.Bundle.ID,
			Sequence: genesisHead.Sequence,
			Revision: genesisHead.Revision,
			Digest:   genesisHead.Digest,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	staleSigned, err := alphaID.SignEnvelope(staleEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alphaAd.Send(ctx, staleSigned, adapters.SendOptions{Recipients: []string{outsiderID.Address}}); !buserr.HasCode(err, "protocol_stale") {
		t.Fatalf("expected authority to reject genesis-stamped bypass with protocol_stale, got %v", err)
	}

	// 4. An envelope prepared against active seq=1 with allowed marker PROGRESS succeeds cleanly!
	goodEnv, err := envelope.CreateEnvelope(envelope.CreateInput{
		From:    alphaID.Address,
		To:      outsiderID.Address,
		Marker:  "PROGRESS",
		Subject: "Compliant update",
		Body:    "Prepared against the active protocol revision.",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := protoRT.Reload(ctx); err != nil {
		t.Fatal(err)
	}
	goodPrep, err := protoRT.Prepare(ctx, goodEnv)
	if err != nil {
		t.Fatalf("Prepare compliant envelope: %v", err)
	}
	goodSigned, err := alphaID.SignEnvelope(goodPrep)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := alphaAd.Send(ctx, goodSigned, adapters.SendOptions{Recipients: []string{outsiderID.Address}}); err != nil {
		t.Fatalf("expected compliant active-protocol send to succeed, got %v", err)
	}
}
