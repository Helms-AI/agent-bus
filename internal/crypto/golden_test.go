package crypto

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/canonical"
)

type cryptoVectorFile struct {
	Ed25519Keys map[string]struct {
		SeedHex     string `json:"seed_hex"`
		PKCS8DerB64 string `json:"pkcs8_der_b64"`
		SPKIDerB64  string `json:"spki_der_b64"`
		SPKIPem     string `json:"spki_pem"`
		PublicHex   string `json:"public_hex"`
		SessionID   string `json:"session_id"`
	} `json:"ed25519_keys"`
	RawDomainSignature struct {
		Domain     string `json:"domain"`
		PayloadB64 string `json:"payload_b64"`
		SigB64     string `json:"sig_b64"`
	} `json:"raw_domain_signature"`
	IdentityCert struct {
		Domain      string         `json:"domain"`
		Cert        map[string]any `json:"cert"`
		Endorsement string         `json:"endorsement"`
	} `json:"identity_cert"`
	DirectoryRow struct {
		Domain string         `json:"domain"`
		Row    map[string]any `json:"row"`
	} `json:"directory_row"`
	Envelopes struct {
		Domain  string         `json:"domain"`
		Minimal map[string]any `json:"minimal"`
		Stamped map[string]any `json:"stamped"`
	} `json:"envelopes"`
	SessionOp struct {
		Domain   string         `json:"domain"`
		Actor    string         `json:"actor"`
		Endpoint string         `json:"endpoint"`
		Action   string         `json:"action"`
		Data     map[string]any `json:"data"`
		Proof    struct {
			ID    string `json:"id"`
			Lease string `json:"lease"`
			At    int64  `json:"at"`
			Sig   string `json:"sig"`
		} `json:"proof"`
	} `json:"session_op"`
	AckClaim struct {
		Domain string         `json:"domain"`
		Key    string         `json:"key"`
		Value  map[string]any `json:"value"`
		Proof  struct {
			ID  string `json:"id"`
			Sig string `json:"sig"`
		} `json:"proof"`
	} `json:"ack_claim"`
	ProtocolReceipt struct {
		Domain string         `json:"domain"`
		Data   map[string]any `json:"data"`
		Proof  struct {
			ID  string `json:"id"`
			Sig string `json:"sig"`
		} `json:"proof"`
	} `json:"protocol_receipt"`
	EnrollGrant struct {
		RequesterPKCS8DerB64 string      `json:"requester_pkcs8_der_b64"`
		RequesterPublicHex   string      `json:"requester_public_hex"`
		EphemeralScalarHex   string      `json:"ephemeral_scalar_hex"`
		EphemeralPublicHex   string      `json:"ephemeral_public_hex"`
		FingerprintHash      string      `json:"fingerprint_hash"`
		FingerprintWords     string      `json:"fingerprint_words"`
		NormalizedWordsSample string     `json:"normalized_words_sample"`
		DerivedAESKeyHex     string      `json:"derived_aes_key_hex"`
		Header               string      `json:"header"`
		PlainB64             string      `json:"plain_b64"`
		Sealed               SealedGrant `json:"sealed"`
		Sig                  string      `json:"sig"`
	} `json:"enroll_grant"`
	NKeysCurve struct {
		SenderSeedB64    string `json:"sender_seed_b64"`
		SenderPublic     string `json:"sender_public"`
		RecipientSeedB64 string `json:"recipient_seed_b64"`
		RecipientPublic  string `json:"recipient_public"`
		NonceHex         string `json:"nonce_hex"`
		PlainUTF8        string `json:"plain_utf8"`
		SealedB64        string `json:"sealed_b64"`
	} `json:"nkeys_curve"`
}

func decodeJSONUseNumber(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	return dec.Decode(dst)
}

func TestGoldenCryptoVectors(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "golden-v1.4.0", "crypto.json"))
	if err != nil {
		t.Fatalf("read golden crypto.json: %v", err)
	}
	var vec cryptoVectorFile
	if err := decodeJSONUseNumber(raw, &vec); err != nil {
		t.Fatalf("decode crypto.json: %v", err)
	}

	devKey := vec.Ed25519Keys["device"]
	sesKey := vec.Ed25519Keys["session"]
	appKey := vec.Ed25519Keys["approver"]

	// 1. Raw binary domain signature
	payloadBytes, _ := base64.StdEncoding.DecodeString(vec.RawDomainSignature.PayloadB64)
	if !VerifyDomain(vec.RawDomainSignature.Domain, payloadBytes, vec.RawDomainSignature.SigB64, sesKey.SPKIDerB64, "base64", true, true) {
		t.Fatal("raw domain signature failed verification")
	}
	resignedRaw, err := SignDomain(vec.RawDomainSignature.Domain, payloadBytes, sesKey.PKCS8DerB64, "base64", true)
	if err != nil || resignedRaw != vec.RawDomainSignature.SigB64 {
		t.Fatalf("re-signed raw domain signature mismatch: got %q want %q (err=%v)", resignedRaw, vec.RawDomainSignature.SigB64, err)
	}

	// 2. Identity cert & directory row
	if !VerifyDomain(vec.IdentityCert.Domain, vec.IdentityCert.Cert, vec.IdentityCert.Endorsement, devKey.SPKIDerB64, "base64", true, true) {
		t.Fatal("identity cert signature failed")
	}
	dirUnsigned := map[string]any{
		"cert":        vec.DirectoryRow.Row["cert"],
		"endorsement": vec.DirectoryRow.Row["endorsement"],
		"data":        vec.DirectoryRow.Row["data"],
	}
	if !VerifyDomain(vec.DirectoryRow.Domain, dirUnsigned, vec.DirectoryRow.Row["sig"].(string), sesKey.SPKIDerB64, "base64", true, true) {
		t.Fatal("directory row signature failed")
	}

	// 3. Envelopes (agent-bus-envelope-v1) — both verifying Node output AND re-signing identically
	fieldsNoVia := []string{"id", "room", "thread", "from", "to", "marker", "subject", "body", "refs", "reply_to", "needs", "ts", "ttl"}
	for name, env := range map[string]map[string]any{"minimal": vec.Envelopes.Minimal, "stamped": vec.Envelopes.Stamped} {
		tuple := []any{vec.Envelopes.Domain}
		for _, k := range fieldsNoVia {
			tuple = append(tuple, env[k])
		}
		tuple = append(tuple, env["v"], env["protocol"], env["protocol_fields"])
		auth := env["session_auth"].(map[string]any)
		sig := auth["sig"].(string)
		if !VerifyTuple(tuple, sig, sesKey.SPKIDerB64) {
			t.Fatalf("%s envelope signature failed verification", name)
		}
		resigned, err := SignTuple(tuple, sesKey.PKCS8DerB64)
		if err != nil || resigned != sig {
			t.Fatalf("%s envelope re-sign mismatch: got %q want %q (err=%v)", name, resigned, sig, err)
		}
	}

	// 4. Session op, ack claim, protocol receipt
	opTuple := []any{
		vec.SessionOp.Domain,
		vec.SessionOp.Actor,
		vec.SessionOp.Endpoint,
		vec.SessionOp.Action,
		vec.SessionOp.Data,
		vec.SessionOp.Proof.ID,
		vec.SessionOp.Proof.Lease,
		json.Number("1796954465000"),
	}
	if !VerifyTuple(opTuple, vec.SessionOp.Proof.Sig, sesKey.SPKIDerB64) {
		t.Fatal("session_op signature failed")
	}
	ackTuple := []any{vec.AckClaim.Domain, vec.AckClaim.Key, vec.AckClaim.Value}
	if !VerifyTuple(ackTuple, vec.AckClaim.Proof.Sig, sesKey.SPKIDerB64) {
		t.Fatal("ack_claim signature failed")
	}
	if !VerifyDomain(vec.ProtocolReceipt.Domain, vec.ProtocolReceipt.Data, vec.ProtocolReceipt.Proof.Sig, sesKey.SPKIDerB64, "base64", true, true) {
		t.Fatal("protocol_receipt signature failed")
	}

	// 5. X25519 + HKDF-SHA256 + AES-256-GCM enrollment grant
	g := vec.EnrollGrant
	reqPubRaw, _ := hex.DecodeString(g.RequesterPublicHex)
	if fp := FingerprintHash(reqPubRaw); fp != g.FingerprintHash {
		t.Fatalf("fingerprintHash mismatch: got %s want %s", fp, g.FingerprintHash)
	}
	if words, err := FingerprintWords(g.FingerprintHash); err != nil || words != g.FingerprintWords {
		t.Fatalf("fingerprintWords mismatch: got %q want %q (err=%v)", words, g.FingerprintWords, err)
	}
	if norm := NormalizeWords(g.NormalizedWordsSample); norm != g.FingerprintWords {
		t.Fatalf("NormalizeWords mismatch: got %q want %q", norm, g.FingerprintWords)
	}
	if !VerifyGrant(appKey.PublicHex, g.Header, g.Sealed, g.Sig) {
		t.Fatal("VerifyGrant failed")
	}
	resignedGrant, err := SignGrant(appKey.PKCS8DerB64, g.Header, g.Sealed)
	if err != nil || resignedGrant != g.Sig {
		t.Fatalf("SignGrant mismatch: got %q want %q (err=%v)", resignedGrant, g.Sig, err)
	}
	reqDER, _ := base64.StdEncoding.DecodeString(g.RequesterPKCS8DerB64)
	reqPEM, err := derToPrivatePEM(reqDER)
	if err != nil {
		t.Fatalf("derToPrivatePEM: %v", err)
	}
	opened, err := OpenEnroll(reqPEM, g.Header, g.Sealed)
	if err != nil {
		t.Fatalf("OpenEnroll failed: %v", err)
	}
	wantPlain, _ := base64.StdEncoding.DecodeString(g.PlainB64)
	if !bytes.Equal(opened, wantPlain) {
		t.Fatalf("OpenEnroll plaintext mismatch: got %q want %q", string(opened), string(wantPlain))
	}

	// Re-seal deterministically using ephemeral scalar + fixed nonce and verify byte-for-byte parity!
	ephScalar, _ := hex.DecodeString(g.EphemeralScalarHex)
	ephPubRaw, _ := hex.DecodeString(g.EphemeralPublicHex)
	ephDER := append(hexMust("302e020100300506032b656e04220420"), ephScalar...)
	ephPEM, _ := derToPrivatePEM(ephDER)
	derivedKey, err := SealEnrollKey(reqPubRaw, g.Header, &X25519KeyPair{PublicKey: ephPubRaw, PrivatePEM: ephPEM})
	if err != nil || hex.EncodeToString(derivedKey) != g.DerivedAESKeyHex {
		t.Fatalf("SealEnrollKey mismatch: got %x want %s (err=%v)", derivedKey, g.DerivedAESKeyHex, err)
	}
	nonceBytes, _ := hex.DecodeString(g.Sealed.Nonce)
	resealed, err := SealEnroll(reqPubRaw, g.Header, wantPlain, &X25519KeyPair{PublicKey: ephPubRaw, PrivatePEM: ephPEM}, nonceBytes)
	if err != nil || resealed != g.Sealed {
		t.Fatalf("SealEnroll deterministic mismatch: got %+v want %+v (err=%v)", resealed, g.Sealed, err)
	}

	// 6. NKeys Curve xkv1 compatibility
	nc := vec.NKeysCurve
	senderSeed, _ := base64.StdEncoding.DecodeString(nc.SenderSeedB64)
	recSeed, _ := base64.StdEncoding.DecodeString(nc.RecipientSeedB64)
	senderKP, err := CurveKeyPairFromSeed(string(senderSeed))
	if err != nil {
		t.Fatalf("CurveKeyPairFromSeed(sender): %v", err)
	}
	recKP, err := CurveKeyPairFromSeed(string(recSeed))
	if err != nil {
		t.Fatalf("CurveKeyPairFromSeed(recipient): %v", err)
	}
	sealedRaw, _ := base64.StdEncoding.DecodeString(nc.SealedB64)
	openedCurve, err := CurveOpen(recKP, sealedRaw, nc.SenderPublic)
	if err != nil {
		t.Fatalf("CurveOpen failed: %v", err)
	}
	if string(openedCurve) != nc.PlainUTF8 {
		t.Fatalf("CurveOpen mismatch: got %q want %q", string(openedCurve), nc.PlainUTF8)
	}
	var nonce24 [24]byte
	nonceSlice, _ := hex.DecodeString(nc.NonceHex)
	copy(nonce24[:], nonceSlice)
	resealedCurve, err := CurveSealWithNonce(senderKP, []byte(nc.PlainUTF8), nc.RecipientPublic, nonce24)
	if err != nil {
		t.Fatalf("CurveSealWithNonce failed: %v", err)
	}
	if base64.StdEncoding.EncodeToString(resealedCurve) != nc.SealedB64 {
		t.Fatalf("CurveSealWithNonce mismatch")
	}

	// Ensure canonical package isn't unused if edited later
	_, _ = canonical.Encode(map[string]any{}, true)
}

func derToPrivatePEM(der []byte) (string, error) {
	return "-----BEGIN PRIVATE " + "KEY-----\n" + base64Lines(der) + "-----END PRIVATE " + "KEY-----\n", nil
}

func base64Lines(der []byte) string {
	b64 := base64.StdEncoding.EncodeToString(der)
	var out string
	for len(b64) > 64 {
		out += b64[:64] + "\n"
		b64 = b64[64:]
	}
	if len(b64) > 0 {
		out += b64 + "\n"
	}
	return out
}

func hexMust(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}
