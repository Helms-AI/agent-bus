package backup

import (
	"bytes"
	"compress/gzip"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/base64"
	"encoding/json"
	"io"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

// A backup is sealed with a public key, so the computer that makes it cannot open it again.
var (
	kem  = hpke.DHKEM(ecdh.X25519())
	kdf  = hpke.HKDFSHA256()
	aead = hpke.AES256GCM()
)

// maxOpened limits what a compressed file may grow to.
const maxOpened = 2 << 30

// NewKey returns a private key and the public key that belongs to it, both as text.
func NewKey() (private, public string, err error) {
	k, err := kem.GenerateKey()
	if err != nil {
		return "", "", err
	}
	raw, err := k.Bytes()
	if err != nil {
		return "", "", err
	}
	return base64.StdEncoding.EncodeToString(raw), base64.StdEncoding.EncodeToString(k.PublicKey().Bytes()), nil
}

func publicKey(text string) (hpke.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, err
	}
	return kem.NewPublicKey(raw)
}

func privateKey(text string) (hpke.PrivateKey, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil {
		return nil, err
	}
	return kem.NewPrivateKey(raw)
}

// seal ties the data to its place, so a file that somebody moved does not open.
func seal(to hpke.PublicKey, key string, v any) ([]byte, error) {
	var packed bytes.Buffer
	zip := gzip.NewWriter(&packed)
	if err := json.NewEncoder(zip).Encode(v); err != nil {
		return nil, err
	}
	if err := zip.Close(); err != nil {
		return nil, err
	}
	return hpke.Seal(to, kdf, aead, place(key), packed.Bytes())
}

func open(with hpke.PrivateKey, key string, sealed []byte, v any) error {
	packed, err := hpke.Open(with, kdf, aead, place(key), sealed)
	if err != nil {
		return errors.New("backup_invalid", "this private key does not open "+key)
	}
	zip, err := gzip.NewReader(bytes.NewReader(packed))
	if err == nil {
		err = json.NewDecoder(io.LimitReader(zip, maxOpened)).Decode(v)
	}
	if err != nil {
		return errors.Wrap("backup_invalid", "read "+key, err)
	}
	return nil
}

func place(key string) []byte { return []byte("agent-bus backup v1\n" + key) }
