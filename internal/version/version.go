// Package version defines release metadata, wire compatibility versioning,
// and sender plugin version stamping rules.
package version

import (
	"os"
	"regexp"
	"slices"
	"strings"
)

// Build-time variables optionally overridden via -ldflags "-X github.com/ryanhelms/agent-bus/internal/version.Version=...".
var (
	Version          = "2.12.1"
	WireVersion      = "1.4.0"
	WireVersions     = []string{"1.4.0", "2.0.0"}
	DefaultWireCodec = "auto"
	MinPluginVersion = "2.0.0"
	Commit           = ""
	Channel          = "stable"
)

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
}

func Descriptor() Info {
	return Info{
		Version: Version, WireVersion: WireVersion, WireVersions: slices.Clone(WireVersions),
		DefaultWireCodec: DefaultWireCodec, MinPluginVersion: MinPluginVersion,
		Channel: Channel, Commit: Commit,
	}
}
