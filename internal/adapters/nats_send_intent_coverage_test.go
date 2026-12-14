package adapters

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

type legacySendIntentFixture struct {
	Envelope   *envelope.Envelope `json:"envelope"`
	Recipients *[]string          `json:"recipients,omitempty"`
	System     bool               `json:"system,omitempty"`
}

func TestNatsSendRequestKeepsExplicitEmptyAudienceDistinctFromDefault(t *testing.T) {
	const stampedAt = "2026-03-04T05:06:07.000000123Z"
	room := "review"
	post, err := envelope.CreateEnvelope(envelope.CreateInput{
		From: "writer", To: room, Room: &room, TS: stampedAt, Marker: "PROGRESS", Subject: "Status", Body: "ready",
	})
	if err != nil {
		t.Fatal(err)
	}
	instant, err := time.Parse(time.RFC3339Nano, stampedAt)
	if err != nil {
		t.Fatal(err)
	}
	empty := []string{}
	one := []string{"reader"}
	for _, tc := range []struct {
		name, shape string
		audience    *[]string
		system      bool
	}{
		{"omitted audience", "pointer", nil, false},
		{"empty explicit audience", "value", &empty, false},
		{"named audience and routed flag", "legacy", &one, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := natsInputAsMap(legacySendIntentFixture{Envelope: post, Recipients: tc.audience, System: tc.system})
			switch tc.shape {
			case "pointer":
				payload["envelope"] = post
			case "value":
				payload["envelope"] = *post
			}
			request, canonical, err := buildProtoRPCRequest("send", payload, nil)
			if err != nil || request.GetSend() == nil {
				t.Fatalf("send translation failed: %v (%v)", request, err)
			}
			send := request.GetSend()
			if send.GetEnvelope().GetId() != post.ID || send.GetEnvelope().GetTsUnixNs() != instant.UnixNano() ||
				send.HasRecipients != (tc.audience != nil) || send.System != tc.system {
				t.Fatalf("send envelope lost identity, timestamp, or delivery intent: %+v", send)
			}
			recipients, exists := canonical["recipients"]
			if exists != (tc.audience != nil) {
				t.Fatalf("explicit empty audience became default or vice versa: %+v", canonical)
			}
			if tc.audience != nil {
				audience, typed := recipients.([]string)
				if !typed || audience == nil || !slices.Equal(audience, *tc.audience) {
					t.Fatalf("canonical audience changed names: %+v", canonical)
				}
			}
			translated, typed := canonical["envelope"].(*envelope.Envelope)
			if !typed || translated == nil || translated.Room == nil || *translated.Room != room || translated.Body != post.Body {
				t.Fatalf("canonical input lost the message body or room: %+v", canonical)
			}
		})
	}
}

func TestNatsSendRequestPropagatesProtocolFieldEncodingFailure(t *testing.T) {
	var post envelope.Envelope
	// Decode a legacy runtime envelope with an unsupported protocol field.
	// The request builder must preserve that validation error.
	if err := json.Unmarshal([]byte(`{"id":"fixture","protocol_fields":{"count":1.5}}`), &post); err != nil {
		t.Fatal(err)
	}
	request, projected, err := buildProtoRPCRequest("send", legacySendIntentFixture{Envelope: &post}, nil)
	if request != nil || projected != nil || !buserr.HasCode(err, "invalid_envelope") {
		t.Fatalf("invalid protocol scalar became a transport request: %v %+v (%v)", request, projected, err)
	}
}
