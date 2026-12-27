package wire

import (
	"bytes"
	"crypto/ed25519"
	"fmt"

	"github.com/nats-io/nkeys"

	"github.com/Helms-AI/agent-bus/internal/crypto"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	agentbusv2 "github.com/Helms-AI/agent-bus/internal/gen/agentbus/v2"
)

const (
	DomainEnvelopeV2 = "agent-bus-envelope-v2"
	DomainProtocolV2 = "agent-bus-protocol-v2"
	DomainRPCV2      = "agent-bus-rpc-v2"
	DomainPresenceV2 = "agent-bus-presence-v2"
)

func domainSignBytes(domain string, payload []byte) []byte {
	out := make([]byte, len(domain)+1+len(payload))
	copy(out, domain)
	out[len(domain)] = 0x00
	copy(out[len(domain)+1:], payload)
	return out
}

// SignFrame signs raw serialized payload bytes with an Ed25519 private key over
// (domain || 0x00 || payload) for verify-before-parse framing.
func SignFrame(domain, keyID string, payload []byte, priv ed25519.PrivateKey) (*agentbusv2.SignedFrame, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, buserr.New("bad_key", "expected 64-byte Ed25519 private key")
	}
	return SignFrameWith(domain, keyID, payload, func(msg []byte) ([]byte, error) {
		return ed25519.Sign(priv, msg), nil
	})
}

// SignFrameWith signs raw serialized payload bytes over (domain || 0x00 || payload)
// using an encapsulated Ed25519 signer callback without exposing raw private keys.
func SignFrameWith(domain, keyID string, payload []byte, sign func(msg []byte) ([]byte, error)) (*agentbusv2.SignedFrame, error) {
	if domain == "" {
		return nil, buserr.New("bad_signature_domain", "signed frame domain must be non-empty")
	}
	if sign == nil {
		return nil, buserr.New("bad_key", "signer callback is required")
	}
	msg := domainSignBytes(domain, payload)
	sig, err := sign(msg)
	if err != nil {
		return nil, err
	}
	if len(sig) != ed25519.SignatureSize {
		return nil, buserr.New("identity", "signed frame signature must be 64 bytes")
	}
	return &agentbusv2.SignedFrame{
		WireVersion: 2,
		Domain:      domain,
		KeyId:       keyID,
		Payload:     bytes.Clone(payload),
		Signature:   sig,
	}, nil
}

// VerifyFrame performs fail-closed wire version, domain separation, and 64-byte Ed25519
// signature verification over (expectedDomain || 0x00 || frame.Payload), returning the
// verified raw payload bytes only on success.
func VerifyFrame(frame *agentbusv2.SignedFrame, expectedDomain string, pub ed25519.PublicKey) ([]byte, error) {
	if frame == nil {
		return nil, buserr.New("invalid_envelope", "signed frame cannot be nil")
	}
	if frame.WireVersion != 2 {
		return nil, buserr.New("bad_signature_domain", fmt.Sprintf("unsupported signed frame wire version %d", frame.WireVersion))
	}
	if expectedDomain == "" {
		return nil, buserr.New("bad_signature_domain", "expected signed frame domain must be non-empty")
	}
	if frame.Domain != expectedDomain {
		return nil, buserr.New("bad_signature_domain", fmt.Sprintf("signed frame domain mismatch: got %q, want %q", frame.Domain, expectedDomain))
	}
	if len(pub) != ed25519.PublicKeySize {
		return nil, buserr.New("bad_key", "expected 32-byte Ed25519 public key")
	}
	if len(frame.Signature) != ed25519.SignatureSize {
		return nil, buserr.New("identity", "signed frame signature must be 64 bytes")
	}
	msg := domainSignBytes(expectedDomain, frame.Payload)
	if !ed25519.Verify(pub, msg, frame.Signature) {
		return nil, buserr.New("identity", "signed frame signature verification failed")
	}
	return frame.Payload, nil
}

// MarshalSignedFrame encodes frame as MagicV2 (`AB2\x00`) followed by vtprotobuf wire bytes.
func MarshalSignedFrame(frame *agentbusv2.SignedFrame) ([]byte, error) {
	if frame == nil {
		return nil, buserr.New("invalid_envelope", "signed frame cannot be nil")
	}
	return marshalVTWithMagic(frame)
}

// UnmarshalAndVerifyFrame strips MagicV2, unmarshals the outer SignedFrame, and verifies
// its Ed25519 signature and domain BEFORE returning the frame to the caller.
func UnmarshalAndVerifyFrame(raw []byte, expectedDomain string, pub ed25519.PublicKey) (*agentbusv2.SignedFrame, error) {
	return UnmarshalAndVerifyFrameWithLookup(raw, expectedDomain, func(string) (ed25519.PublicKey, error) {
		return pub, nil
	})
}

// UnmarshalAndVerifyFrameWithLookup strips MagicV2, unmarshals only the outer SignedFrame,
// resolves the signer's Ed25519 public key via lookup(frame.KeyId), and verifies the signature
// and domain BEFORE returning the frame to the caller.
func UnmarshalAndVerifyFrameWithLookup(raw []byte, expectedDomain string, lookup func(keyID string) (ed25519.PublicKey, error)) (*agentbusv2.SignedFrame, error) {
	if lookup == nil {
		return nil, buserr.New("bad_key", "key lookup function is required")
	}
	body, err := stripMagicV2(raw)
	if err != nil {
		return nil, err
	}
	frame := &agentbusv2.SignedFrame{}
	if err := frame.UnmarshalVT(body); err != nil {
		return nil, buserr.Wrap("invalid_envelope", "unmarshal protobuf-v2 signed frame", err)
	}
	if frame.WireVersion != 2 {
		return nil, buserr.New("bad_signature_domain", fmt.Sprintf("unsupported signed frame wire version %d", frame.WireVersion))
	}
	if expectedDomain == "" {
		return nil, buserr.New("bad_signature_domain", "expected signed frame domain must be non-empty")
	}
	if frame.Domain != expectedDomain {
		return nil, buserr.New("bad_signature_domain", fmt.Sprintf("signed frame domain mismatch: got %q, want %q", frame.Domain, expectedDomain))
	}
	if len(frame.Signature) != ed25519.SignatureSize {
		return nil, buserr.New("identity", "signed frame signature must be 64 bytes")
	}
	pub, err := lookup(frame.KeyId)
	if err != nil {
		return nil, err
	}
	if _, err := VerifyFrame(frame, expectedDomain, pub); err != nil {
		return nil, err
	}
	return frame, nil
}

// SealFrame encrypts plaintext to recipientPub (`X...`) using NKeys Curve (`xkv1`),
// storing raw binary Ciphertext with zero base64 overhead.
func SealFrame(senderKP nkeys.KeyPair, recipientPub string, plaintext []byte) (*agentbusv2.SealedFrame, error) {
	if senderKP == nil {
		return nil, buserr.New("bad_key", "sender curve keypair is required")
	}
	if err := crypto.ValidateCurvePublicKey(recipientPub); err != nil {
		return nil, err
	}
	senderPub, err := senderKP.PublicKey()
	if err != nil {
		return nil, buserr.Wrap("bad_key", "read sender curve public key", err)
	}
	if err := crypto.ValidateCurvePublicKey(senderPub); err != nil {
		return nil, buserr.New("bad_key", "sender keypair is not a valid NKeys curve keypair")
	}
	ct, err := crypto.CurveSeal(senderKP, plaintext, recipientPub)
	if err != nil {
		return nil, buserr.Wrap("bad_response_key", "seal frame with NKeys curve", err)
	}
	return &agentbusv2.SealedFrame{
		WireVersion:    2,
		SenderCurvePub: senderPub,
		Ciphertext:     ct,
	}, nil
}

// OpenFrame decrypts and authenticates a SealedFrame using recipientKP.
func OpenFrame(recipientKP nkeys.KeyPair, frame *agentbusv2.SealedFrame) ([]byte, error) {
	if recipientKP == nil {
		return nil, buserr.New("bad_key", "recipient curve keypair is required")
	}
	if frame == nil {
		return nil, buserr.New("bad_response", "sealed frame cannot be nil")
	}
	if frame.WireVersion != 2 && frame.WireVersion != 1 {
		return nil, buserr.New("bad_response", fmt.Sprintf("unsupported sealed frame wire version %d", frame.WireVersion))
	}
	if err := crypto.ValidateCurvePublicKey(frame.SenderCurvePub); err != nil {
		return nil, err
	}
	if len(frame.Ciphertext) == 0 {
		return nil, buserr.New("bad_response", "sealed frame ciphertext is empty")
	}
	pt, err := crypto.CurveOpen(recipientKP, frame.Ciphertext, frame.SenderCurvePub)
	if err != nil {
		return nil, buserr.Wrap("bad_response", "sealed frame failed authentication", err)
	}
	return pt, nil
}
