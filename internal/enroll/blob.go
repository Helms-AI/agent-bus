package enroll

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/envelope"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
)

const (
	BlobVersion         = 2
	MaxInputBytes       = 64 * 1024
	DefaultMaxBlobBytes = 3000
	maxCTHex            = 16384
)

var (
	blobAnyRe     = regexp.MustCompile(`agent-bus-enroll-([a-z]+)/(\d+)[ \t]`)
	hexRe         = regexp.MustCompile(`^[0-9a-f]+$`)
	reqIDRe       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	blobAdapterRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

// RequestBlob is the decoded public enrollment request payload carried out-of-band.
type RequestBlob struct {
	ID          string   `json:"id"`
	Agent       string   `json:"agent"`
	PublicKey   string   `json:"public_key"`
	Fingerprint string   `json:"fingerprint"`
	To          string   `json:"to"`
	Adapters    []string `json:"adapters"`
	At          string   `json:"at"`
}

// GrantBlob is the decoded signed encrypted enrollment grant payload.
type GrantBlob struct {
	V     int    `json:"v"`
	H     string `json:"h"`
	EPK   string `json:"epk"`
	Nonce string `json:"nonce"`
	CT    string `json:"ct"`
	Tag   string `json:"tag"`
	Sig   string `json:"sig"`
}

func blobPrefix(kind string) string {
	return fmt.Sprintf("agent-bus-enroll-%s/%d ", kind, BlobVersion)
}

// EncodeBlob formats a single paste-safe one-line enrollment request or grant blob.
func EncodeBlob(kind string, obj any) (string, error) {
	if kind != "request" && kind != "grant" {
		return "", buserr.New("blob_kind", "unknown blob kind "+kind)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return "", buserr.Wrap("blob_malformed", "cannot encode enrollment blob", err)
	}
	raw := strings.TrimSuffix(buf.String(), "\n")
	return blobPrefix(kind) + raw, nil
}

func straightenQuotes(s string) string {
	r := strings.NewReplacer(
		"\u201c", `"`, "\u201d", `"`, "\u201e", `"`, "\u201f", `"`, "\u2033", `"`,
		"\u2018", `'`, "\u2019", `'`, "\u201a", `'`, "\u201b", `'`, "\u2032", `'`,
	)
	return r.Replace(s)
}

// FindBlob extracts and parses the single version-2 enrollment blob of kind from pasted text.
func FindBlob(text, kind string) (map[string]any, error) {
	if text == "" {
		return nil, buserr.New("blob_none", fmt.Sprintf("no enrollment line found: it starts with agent-bus-enroll-%s/%d", kind, BlobVersion))
	}
	if len(text) > MaxInputBytes {
		return nil, buserr.New("blob_too_large", fmt.Sprintf("the input is over %d bytes: paste only the enrollment line", MaxInputBytes))
	}
	flat := straightenQuotes(text)
	matches := blobAnyRe.FindAllStringSubmatchIndex(flat, -1)
	if len(matches) == 0 {
		return nil, buserr.New("blob_none", fmt.Sprintf("no enrollment line found: it starts with agent-bus-enroll-%s/%d", kind, BlobVersion))
	}
	var mine [][]int
	for _, m := range matches {
		if flat[m[2]:m[3]] == kind {
			mine = append(mine, m)
		}
	}
	if len(mine) == 0 {
		firstKind := flat[matches[0][2]:matches[0][3]]
		return nil, buserr.New("blob_wrong_kind", fmt.Sprintf("this is an enrollment %s, but a %s was expected", firstKind, kind))
	}
	if len(matches) > 1 {
		return nil, buserr.New("blob_ambiguous", fmt.Sprintf("found %d enrollment lines: give exactly one", len(matches)))
	}
	hit := mine[0]
	ver := flat[hit[4]:hit[5]]
	if ver != fmt.Sprintf("%d", BlobVersion) {
		return nil, buserr.New("blob_version", fmt.Sprintf("this is version %s; this agent-bus reads version %d", ver, BlobVersion))
	}
	rest := flat[hit[1]:]
	if nl := strings.IndexByte(rest, '\n'); nl != -1 {
		rest = rest[:nl]
	}
	trimmed := strings.TrimLeft(rest, " \t\r")
	closeIdx := strings.LastIndexByte(trimmed, '}')
	if closeIdx == -1 || !strings.HasPrefix(trimmed, "{") {
		return nil, buserr.New("blob_malformed", "the enrollment line is cut off or not JSON: copy the whole line")
	}
	dec := json.NewDecoder(strings.NewReader(trimmed[:closeIdx+1]))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, buserr.New("blob_malformed", "the enrollment line is not valid JSON: copy the whole line, with no line break inside it")
	}
	return obj, nil
}

func checkAllowedKeys(obj map[string]any, allowed []string) error {
	allow := make(map[string]struct{}, len(allowed))
	for _, k := range allowed {
		allow[k] = struct{}{}
	}
	for k := range obj {
		if _, ok := allow[k]; !ok {
			show := k
			if len(show) > 30 {
				show = show[:30]
			}
			return buserr.New("blob_malformed", "unexpected field "+show)
		}
	}
	return nil
}

// DecodeRequest parses and strictly validates an enrollment request blob.
func DecodeRequest(text string) (*RequestBlob, error) {
	obj, err := FindBlob(text, "request")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(obj, []string{"id", "agent", "public_key", "fingerprint", "to", "adapters", "at"}); err != nil {
		return nil, err
	}
	id, okID := obj["id"].(string)
	agent, okAg := obj["agent"].(string)
	pubHex, okPub := obj["public_key"].(string)
	fp, okFP := obj["fingerprint"].(string)
	to, okTo := obj["to"].(string)
	rawAdapters, okAd := obj["adapters"].([]any)
	at, okAt := obj["at"].(string)

	if !okID || !reqIDRe.MatchString(id) ||
		!okAg || !envelope.AgentRe.MatchString(agent) ||
		!okPub || len(pubHex) != 64 || !hexRe.MatchString(pubHex) ||
		!okFP || len(fp) > 200 ||
		!okTo || !envelope.AgentRe.MatchString(to) ||
		!okAd || len(rawAdapters) > 16 ||
		!okAt || !validISOTime(at) {
		return nil, buserr.New("blob_malformed", "the enrollment request has a field of the wrong form or size")
	}
	adapters := make([]string, len(rawAdapters))
	for i, a := range rawAdapters {
		as, ok := a.(string)
		if !ok || !blobAdapterRe.MatchString(as) {
			return nil, buserr.New("blob_malformed", "the enrollment request has a field of the wrong form or size")
		}
		adapters[i] = as
	}
	return &RequestBlob{
		ID:          id,
		Agent:       agent,
		PublicKey:   pubHex,
		Fingerprint: fp,
		To:          to,
		Adapters:    adapters,
		At:          at,
	}, nil
}

// DecodeGrant parses and strictly validates a signed sealed enrollment grant blob.
func DecodeGrant(text string) (*GrantBlob, error) {
	obj, err := FindBlob(text, "grant")
	if err != nil {
		return nil, err
	}
	if err := checkAllowedKeys(obj, []string{"v", "h", "epk", "nonce", "ct", "tag", "sig"}); err != nil {
		return nil, err
	}
	num, okV := obj["v"].(json.Number)
	vInt, vErr := num.Int64()
	h, okH := obj["h"].(string)
	epk, okEpk := obj["epk"].(string)
	nonce, okNonce := obj["nonce"].(string)
	ct, okCT := obj["ct"].(string)
	tag, okTag := obj["tag"].(string)
	sig, okSig := obj["sig"].(string)

	hexLen := func(s string, exact int) bool {
		if !hexRe.MatchString(s) {
			return false
		}
		if exact > 0 {
			return len(s) == exact
		}
		return len(s)%2 == 0 && len(s) <= maxCTHex
	}
	if !okV || vErr != nil || vInt != BlobVersion ||
		!okH || len(h) > 2048 ||
		!okEpk || !hexLen(epk, 64) ||
		!okNonce || !hexLen(nonce, 24) ||
		!okTag || !hexLen(tag, 32) ||
		!okSig || !hexLen(sig, 128) ||
		!okCT || !hexLen(ct, 0) {
		return nil, buserr.New("blob_malformed", "the enrollment grant has a field of the wrong form or size")
	}
	return &GrantBlob{
		V:     BlobVersion,
		H:     h,
		EPK:   epk,
		Nonce: nonce,
		CT:    ct,
		Tag:   tag,
		Sig:   sig,
	}, nil
}

func validISOTime(s string) bool {
	if _, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return true
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000Z07:00", s); err == nil {
		return true
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}
