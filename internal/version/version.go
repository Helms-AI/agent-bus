// Package version defines release metadata, wire compatibility versioning,
// and sender plugin version stamping rules.
package version

import (
	"os"
	"regexp"
	"slices"
	"strings"
)

// Build-time variables optionally overridden via -ldflags "-X github.com/Helms-AI/agent-bus/internal/version.Version=...".
var (
	Version          = "2.20.2"
	WireVersion      = "1.4.0"
	WireVersions     = []string{"1.4.0", "2.0.0"}
	DefaultWireCodec = "auto"
	MinPluginVersion = "2.0.0"
	Commit           = ""
	Channel          = "stable"
)

// OperatorContract versions the operator-facing MCP surface (tools, resources
// and their typed answers) that clients such as the Console and Workshop use.
// 1.0.0 is the 2.14.x surface. 1.1.0 adds the team features below, additively.
// 1.2.0 adds incremental inbox delivery and verified sent-note recovery.
// A minor bump only adds; clients feature-detect with OperatorFeatures.
const OperatorContract = "1.2.0"

// OperatorFeatures lists optional operator-contract features this build offers.
var OperatorFeatures = []string{
	"room-updates",          // room_updates on a live inbox subscription
	"room-receipts",         // room_submission_status and room_sent
	"participant-ownership", // room_roster owner field
	"activity",              // identity_set_activity and agent-bus://operator/team-activity
	"operator-contact",      // message_operator
	"typed-mentions",        // send/reply mention_addresses
	"invite-candidates",     // room_invite_candidates
}

var hexVerRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// SenderTag resolves the 12-char envelope `v` tag (respecting AGENT_BUS_VERSION=none|<hex>).
func SenderTag(env map[string]string) string {
	v := ""
	if env != nil {
		v = env["AGENT_BUS_VERSION"]
	} else {
		v = os.Getenv("AGENT_BUS_VERSION")
	}
	if v == "none" {
		return ""
	}
	low := strings.ToLower(strings.TrimSpace(v))
	if hexVerRe.MatchString(low) {
		if len(low) > 12 {
			return low[:12]
		}
		return low
	}
	c := strings.ToLower(strings.TrimSpace(Commit))
	if hexVerRe.MatchString(c) {
		if len(c) > 12 {
			return c[:12]
		}
		return c
	}
	return ""
}

// Info is shared by --version and the MCP version tool.
type Info struct {
	Version          string   `json:"version"`
	WireVersion      string   `json:"wire_version"`
	WireVersions     []string `json:"wire_versions"`
	DefaultWireCodec string   `json:"default_wire_codec"`
	MinPluginVersion string   `json:"min_plugin_version"`
	Channel          string   `json:"channel"`
	Commit           string   `json:"commit"`
	OperatorContract string   `json:"operator_contract"`
	OperatorFeatures []string `json:"operator_features"`
}

func Descriptor() Info {
	return Info{
		Version: Version, WireVersion: WireVersion, WireVersions: slices.Clone(WireVersions),
		DefaultWireCodec: DefaultWireCodec, MinPluginVersion: MinPluginVersion,
		Channel: Channel, Commit: Commit,
		OperatorContract: OperatorContract, OperatorFeatures: slices.Clone(OperatorFeatures),
	}
}
