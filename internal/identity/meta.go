package identity

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/errors"
)

const MetaMaxKeys = 8

var (
	MetaKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,31}$`)
	MetaValRe = regexp.MustCompile(`^[A-Za-z0-9._:,/@+-]{1,64}$`)
)

// ParseMetadataList parses repeatable `key=value` CLI flags into validated metadata.
func ParseMetadataList(items []string) (map[string]string, error) {
	raw := make(map[string]string, len(items))
	for _, item := range items {
		k, v, ok := strings.Cut(item, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, errors.New("bad_metadata", fmt.Sprintf("Metadata entry %q must be formatted as key=value.", item))
		}
		raw[k] = v
	}
	return NormalizeMetadata(raw)
}

// NormalizeMetadata validates key/value patterns and enforces MetaMaxKeys.
func NormalizeMetadata(raw any) (map[string]string, error) {
	if raw == nil {
		return map[string]string{}, nil
	}
	out := make(map[string]string)
	switch tm := raw.(type) {
	case map[string]string:
		for k, v := range tm {
			out[k] = v
		}
	case map[string]any:
		for k, v := range tm {
			s, ok := v.(string)
			if !ok {
				return nil, errors.New("bad_metadata", fmt.Sprintf("Metadata %q value must be a string.", k))
			}
			out[k] = s
		}
	default:
		return nil, errors.New("bad_metadata", "Session metadata must be an object.")
	}

	if len(out) > MetaMaxKeys {
		return nil, errors.New("bad_metadata", fmt.Sprintf("Session metadata may contain at most %d keys.", MetaMaxKeys))
	}
	normalized := make(map[string]string, len(out))
	for _, k := range slices.Sorted(maps.Keys(out)) {
		if !MetaKeyRe.MatchString(k) {
			return nil, errors.New("bad_metadata", fmt.Sprintf("Invalid metadata key %q.", k))
		}
		v := out[k]
		if !MetaValRe.MatchString(v) {
			return nil, errors.New("bad_metadata", fmt.Sprintf("Metadata %q value must be 1-64 non-whitespace characters matching /^[A-Za-z0-9._:,/@+-]{1,64}$/.", k))
		}
		normalized[k] = v
	}
	return normalized, nil
}

// SessionListEntry captures the fields formatted by `identity list`.
type SessionListEntry struct {
	MixedOwners bool              `json:"-"`
	Legacy      bool              `json:"legacy,omitempty"`
	NeedsName   bool              `json:"needs_name,omitempty"`
	Address     string            `json:"address"`
	Alias       string            `json:"alias"`
	Host        string            `json:"host"`
	ActorKind   string            `json:"actor_kind"`
	Operator    *OperatorInfo     `json:"operator,omitempty"`
	Presence    string            `json:"presence,omitempty"`
	ViewingRoom string            `json:"viewing_room,omitempty"`
	Repository  *string           `json:"repository"`
	Mailbox     string            `json:"mailbox"`
	Principal   *string           `json:"principal"`
	LeaseActive bool              `json:"lease_active"`
	LeaseUntil  string            `json:"lease_until"`
	Metadata    map[string]string `json:"metadata"`
}

// FormatIdentityList renders human-readable `identity list` output matching Node `formatIdentityList`.
func FormatIdentityList(rows []SessionListEntry) string {
	lines := make([]string, 0, len(rows))
	for _, r := range rows {
		parts := []string{
			r.Address,
		}
		if r.ActorKind == ActorKindOperator {
			parts = append(parts, "kind=operator")
		}
		parts = append(parts,
			"alias="+r.Alias,
			"host="+r.Host,
		)
		if r.Operator != nil {
			parts = append(parts, fmt.Sprintf("operator=%s(%s)", r.Operator.Handle, r.Operator.Name))
		}
		if r.Presence != "" {
			parts = append(parts, "presence="+r.Presence)
		}
		if r.ViewingRoom != "" {
			parts = append(parts, "viewing="+r.ViewingRoom)
		}
		if r.Repository != nil && *r.Repository != "" {
			parts = append(parts, "repo="+*r.Repository)
		}
		parts = append(parts, "mailbox="+r.Mailbox)
		if r.Principal != nil && *r.Principal != "" {
			parts = append(parts, "principal="+*r.Principal)
		}
		if len(r.Metadata) > 0 {
			kvs := make([]string, 0, len(r.Metadata))
			for _, k := range slices.Sorted(maps.Keys(r.Metadata)) {
				kvs = append(kvs, k+"="+r.Metadata[k])
			}
			parts = append(parts, "meta="+strings.Join(kvs, ","))
		}
		leaseWord := "inactive"
		if r.LeaseActive {
			leaseWord = "active"
		}
		parts = append(parts, "lease="+leaseWord)
		if r.LeaseUntil != "" {
			parts = append(parts, "until="+r.LeaseUntil)
		}
		lines = append(lines, strings.Join(parts, "  "))
	}
	return strings.Join(lines, "\n")
}
