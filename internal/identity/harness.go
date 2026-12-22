// Package identity implements harness adapter descriptors, collision policies,
// session/device Ed25519 identity issuance, directory CAS storage, advisory metadata,
// signed bus operations, and shared mailbox ACK claims.
package identity

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/spi"
)

// ConfigDirSpec describes where a harness stores plugin/session configuration on disk.
type ConfigDirSpec struct {
	HomeEnv      string
	DefaultParts []string
	Layouts      []string
}

// HarnessAdapter declares first-class session detection rules for an AI coding harness.
type HarnessAdapter struct {
	ID                string
	Aliases           []string
	EnvSessionKeys    []string
	EnvTitleKeys      []string
	MetaSessionKeys   []string
	EnvVars           []string
	PluginRootEnvVars []string
	ConfigDirs        []ConfigDirSpec
	MCPClientPattern  *regexp.Regexp
	ProcessPattern    *regexp.Regexp
}

// HarnessAdapters defines canonical descriptors for all 6 supported harnesses.
var HarnessAdapters = map[string]*HarnessAdapter{
	"claude": {
		ID:                "claude",
		Aliases:           []string{"claude-code"},
		EnvSessionKeys:    []string{"CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID"},
		EnvTitleKeys:      []string{"CLAUDE_CODE_SESSION_NAME"},
		MetaSessionKeys:   []string{"claude/session-id", "claude/sessionId"},
		EnvVars:           []string{"CLAUDE_CODE_SESSION_ID", "CLAUDE_SESSION_ID", "CLAUDE_CODE_SESSION_NAME", "CLAUDE_CONFIG_DIR"},
		PluginRootEnvVars: []string{"CLAUDE_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "CLAUDE_CONFIG_DIR", DefaultParts: []string{".claude"}, Layouts: []string{"cache", "direct"}},
		},
		MCPClientPattern: regexp.MustCompile(`^(?:claude[-_ ]code|claude[-_ ]cli|claude[-_ ]ai)$`),
		ProcessPattern:   regexp.MustCompile(`^claude(?:-code)?$`),
	},
	"codex": {
		ID:                "codex",
		Aliases:           []string{"codex-cli"},
		EnvSessionKeys:    []string{"CODEX_THREAD_ID"},
		EnvTitleKeys:      []string{},
		MetaSessionKeys:   []string{"codex/thread-id", "codex/threadId"},
		EnvVars:           []string{"CODEX_HOME", "CODEX_THREAD_ID"},
		PluginRootEnvVars: []string{"CODEX_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "CODEX_HOME", DefaultParts: []string{".codex"}, Layouts: []string{"cache", "direct"}},
		},
		MCPClientPattern: regexp.MustCompile(`^(?:codex|codex[-_ ](?:cli|mcp[-_ ]client))$`),
		ProcessPattern:   regexp.MustCompile(`^codex(?:-cli)?$`),
	},
	"antigravity": {
		ID:                "antigravity",
		Aliases:           []string{"agy"},
		EnvSessionKeys:    []string{"ANTIGRAVITY_CONVERSATION_ID"},
		EnvTitleKeys:      []string{"ANTIGRAVITY_CONVERSATION_TITLE"},
		MetaSessionKeys:   []string{"antigravity/conversation-id", "antigravity/conversationId"},
		EnvVars:           []string{"ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_CONVERSATION_TITLE", "GEMINI_CONFIG_DIR"},
		PluginRootEnvVars: []string{"ANTIGRAVITY_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "GEMINI_CONFIG_DIR", DefaultParts: []string{".gemini", "config"}, Layouts: []string{"direct", "config-direct", "cache"}},
		},
		MCPClientPattern: regexp.MustCompile(`^antigravity(?:[-_ ](?:cli|mcp[-_ ]client))?$`),
		ProcessPattern:   regexp.MustCompile(`^antigravity$`),
	},
	"cursor": {
		ID:                "cursor",
		Aliases:           []string{"cursor-ide", "cursor-agent"},
		EnvSessionKeys:    []string{"CURSOR_SESSION_ID", "CURSOR_CHAT_ID"},
		EnvTitleKeys:      []string{"CURSOR_SESSION_TITLE"},
		MetaSessionKeys:   []string{"cursor/session-id", "cursor/sessionId", "cursor/chat-id"},
		EnvVars:           []string{"CURSOR_SESSION_ID", "CURSOR_CHAT_ID", "CURSOR_SESSION_TITLE", "CURSOR_CONFIG_DIR"},
		PluginRootEnvVars: []string{"CURSOR_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "CURSOR_CONFIG_DIR", DefaultParts: []string{".cursor"}, Layouts: []string{"direct", "cache"}},
		},
		MCPClientPattern: regexp.MustCompile(`^cursor(?:[-_ ](?:ide|cli|agent|mcp[-_ ]client))?$`),
		ProcessPattern:   regexp.MustCompile(`^cursor(?:-agent)?$`),
	},
	"opencode": {
		ID:                "opencode",
		Aliases:           []string{"open-code"},
		EnvSessionKeys:    []string{"OPENCODE_SESSION_ID"},
		EnvTitleKeys:      []string{"OPENCODE_SESSION_TITLE"},
		MetaSessionKeys:   []string{"opencode/session-id", "opencode/sessionId"},
		EnvVars:           []string{"OPENCODE_SESSION_ID", "OPENCODE_SESSION_TITLE", "OPENCODE_CONFIG_DIR", "XDG_DATA_HOME"},
		PluginRootEnvVars: []string{"OPENCODE_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "OPENCODE_CONFIG_DIR", DefaultParts: []string{".opencode"}, Layouts: []string{"direct", "cache"}},
			{HomeEnv: "XDG_DATA_HOME", DefaultParts: []string{".local", "share"}, Layouts: []string{"opencode-direct", "direct"}},
		},
		MCPClientPattern: regexp.MustCompile(`^open[-_ ]?code(?:[-_ ](?:cli|mcp[-_ ]client))?$`),
		ProcessPattern:   regexp.MustCompile(`^opencode$`),
	},
	"gemini": {
		ID:                "gemini",
		Aliases:           []string{"gemini-cli"},
		EnvSessionKeys:    []string{"GEMINI_SESSION_ID"},
		EnvTitleKeys:      []string{"GEMINI_SESSION_TITLE"},
		MetaSessionKeys:   []string{"gemini/session-id", "gemini/sessionId"},
		EnvVars:           []string{"GEMINI_SESSION_ID", "GEMINI_SESSION_TITLE", "GEMINI_CONFIG_DIR"},
		PluginRootEnvVars: []string{"GEMINI_PLUGIN_ROOT"},
		ConfigDirs: []ConfigDirSpec{
			{HomeEnv: "GEMINI_CONFIG_DIR", DefaultParts: []string{".gemini", "config"}, Layouts: []string{"direct", "config-direct", "cache"}},
		},
		MCPClientPattern: regexp.MustCompile(`^gemini(?:[-_ ](?:cli|code|mcp[-_ ]client))?$`),
		ProcessPattern:   regexp.MustCompile(`^gemini(?:-cli)?$`),
	},
}

// NormalizedHost resolves harness aliases to canonical IDs (falling back to sanitized lower-case).
func NormalizedHost(raw string) string {
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return "cli"
	}
	if _, ok := HarnessAdapters[low]; ok {
		return low
	}
	for id, ad := range HarnessAdapters {
		if slices.Contains(ad.Aliases, low) {
			return id
		}
		if ad.MCPClientPattern != nil && ad.MCPClientPattern.MatchString(low) {
			return id
		}
		if ad.ProcessPattern != nil && ad.ProcessPattern.MatchString(low) {
			return id
		}
	}
	return low
}

// ResolveHarnessAdapter returns the canonical HarnessAdapter for raw host/alias/MCP client name, or nil.
func ResolveHarnessAdapter(raw string) *HarnessAdapter {
	id := NormalizedHost(raw)
	return HarnessAdapters[id]
}

// DetectHarnessesWithSPI queries harness-discovery@1 SPI first (honoring bindings.json, HARNESS_SPI_HOME, ^1.0.0)
// and falls back fail-open to built-in HarnessAdapters when zero providers exist.
func DetectHarnessesWithSPI(ctx context.Context, env map[string]string, scope, repoRoot string) spi.DiscoveryDetectResult {
	if env == nil {
		env = envFromOS()
	}
	var rootPtr *string
	if strings.TrimSpace(repoRoot) != "" {
		r := repoRoot
		rootPtr = &r
	}
	consumer := spi.NewDiscoveryConsumer(spi.NewContainer(spi.ContainerOptions{
		Env:           env,
		WorkspaceRoot: repoRoot,
		Caller:        "agent-bus/identity",
	}))
	res, _, _ := consumer.Detect(ctx, scope, rootPtr, func() spi.DiscoveryDetectResult {
		return builtinDiscoveryFallback(env)
	})
	return res
}

func builtinDiscoveryFallback(env map[string]string) spi.DiscoveryDetectResult {
	home := env["HOME"]
	if home == "" {
		home = env["USERPROFILE"]
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	out := spi.DiscoveryDetectResult{
		DetectedIDs: []string{},
		Harnesses:   make(map[string]spi.DiscoveredHarness),
	}
	for id, ad := range HarnessAdapters {
		var dir string
		for _, spec := range ad.ConfigDirs {
			if spec.HomeEnv != "" && env[spec.HomeEnv] != "" {
				dir = filepath.Clean(env[spec.HomeEnv])
				break
			}
			if home != "" && len(spec.DefaultParts) > 0 {
				parts := append([]string{home}, spec.DefaultParts...)
				cand := filepath.Join(parts...)
				if st, err := os.Stat(cand); err == nil && st.IsDir() {
					dir = cand
					break
				}
			}
		}
		if dir != "" {
			if st, err := os.Stat(dir); err == nil && st.IsDir() {
				out.DetectedIDs = append(out.DetectedIDs, id)
				d := dir
				adName := id
				out.Harnesses[id] = spi.DiscoveredHarness{
					ID:        id,
					ConfigDir: &d,
					Adapter:   &adName,
					Detected:  true,
				}
			}
		}
	}
	slices.Sort(out.DetectedIDs)
	return out
}

// ResolveHarnessAdaptersWithSPI overlays harnesses discovered via harness-discovery@1 SPI
// onto the built-in HarnessAdapters fallback map.
func ResolveHarnessAdaptersWithSPI(ctx context.Context, env map[string]string) map[string]*HarnessAdapter {
	merged := make(map[string]*HarnessAdapter, len(HarnessAdapters))
	for id, ad := range HarnessAdapters {
		merged[id] = ad
	}
	res := DetectHarnessesWithSPI(ctx, env, "global", "")
	for id, dh := range res.Harnesses {
		norm := strings.ToLower(strings.TrimSpace(id))
		if norm == "" {
			continue
		}
		if _, exists := merged[norm]; exists {
			continue
		}
		var cfgDirs []ConfigDirSpec
		if dh.ConfigDir != nil && strings.TrimSpace(*dh.ConfigDir) != "" {
			cfgDirs = []ConfigDirSpec{{DefaultParts: []string{*dh.ConfigDir}, Layouts: []string{"direct"}}}
		}
		merged[norm] = &HarnessAdapter{
			ID:         norm,
			ConfigDirs: cfgDirs,
		}
	}
	return merged
}

// ResolveHarnessAdapterWithSPI resolves a harness adapter using SPI-augmented descriptors with built-in fallback.
func ResolveHarnessAdapterWithSPI(ctx context.Context, raw string, env map[string]string) *HarnessAdapter {
	adapters := ResolveHarnessAdaptersWithSPI(ctx, env)
	low := strings.ToLower(strings.TrimSpace(raw))
	if low == "" {
		return nil
	}
	if ad, ok := adapters[low]; ok {
		return ad
	}
	return ResolveHarnessAdapter(raw)
}

// MCPHostEnvironment maps MCP clientInfo (`name`) into `AGENT_BUS_HOST` when unset.
func MCPHostEnvironment(clientInfo map[string]any, env map[string]string) map[string]string {
	out := cloneEnvMap(env)
	if out["AGENT_BUS_HOST"] == "" && clientInfo != nil {
		if name, ok := clientInfo["name"].(string); ok && strings.TrimSpace(name) != "" {
			if ad := ResolveHarnessAdapter(name); ad != nil {
				out["AGENT_BUS_HOST"] = ad.ID
			} else {
				out["AGENT_BUS_HOST"] = NormalizedHost(name)
			}
		}
	}
	return out
}

// IdentityEnvironment extracts harness host + session hints from MCP request `_meta` hints.
func IdentityEnvironment(meta map[string]any, env map[string]string) map[string]string {
	out := cloneEnvMap(env)
	if meta == nil {
		return out
	}
	for id, ad := range HarnessAdapters {
		for _, k := range ad.MetaSessionKeys {
			if v, ok := meta[k]; ok && fmt.Sprint(v) != "" {
				if out["AGENT_BUS_HOST"] == "" {
					out["AGENT_BUS_HOST"] = id
				}
				if out["AGENT_BUS_SESSION_ID"] == "" {
					out["AGENT_BUS_SESSION_ID"] = fmt.Sprint(v)
				}
				return out
			}
		}
	}
	return out
}

// LaunchOptions configures automatic harness session detection in LaunchIdentity.
type LaunchOptions struct {
	Root string
	CWD  string
	Env  map[string]string
}

// LaunchIdentityResult describes the detected host, session ID, alias, and standalone status.
type LaunchIdentityResult struct {
	Host       string `json:"host"`
	SessionID  string `json:"session_id"`
	Title      string `json:"title,omitempty"`
	Alias      string `json:"alias"`
	Standalone bool   `json:"standalone"`
}

// LaunchIdentity resolves host + session + title automatically from harness environment variables.
func LaunchIdentity(opts LaunchOptions) *LaunchIdentityResult {
	env := opts.Env
	if env == nil {
		env = envFromOS()
	}
	host := env["AGENT_BUS_HOST"]
	sessID := env["AGENT_BUS_SESSION_ID"]
	title := ""

	if host != "" {
		host = NormalizedHost(host)
	}
	// Check the selected harness first, then the rest in a fixed order. One
	// process can inherit session variables from more than one harness.
	order := slices.Sorted(maps.Keys(HarnessAdapters))
	if i := slices.Index(order, host); i > 0 {
		order = slices.Insert(slices.Delete(order, i, i+1), 0, host)
	}
	for _, id := range order {
		ad := HarnessAdapters[id]
		if sessID == "" {
			for _, ek := range ad.EnvSessionKeys {
				if v := env[ek]; v != "" {
					sessID = v
					if host == "" {
						host = id
					}
					break
				}
			}
		}
		if title == "" {
			for _, tk := range ad.EnvTitleKeys {
				if v := env[tk]; v != "" {
					title = v
					break
				}
			}
		}
	}
	if host == "" {
		host = "cli"
	}
	standalone := sessID == ""
	alias := ""
	if title != "" {
		alias = slugifyLabel(title)
	} else {
		base := repoOrFolderName(opts.CWD)
		alias = slugifyLabel(base + "-" + host)
	}
	return &LaunchIdentityResult{
		Host:       host,
		SessionID:  sessID,
		Title:      title,
		Alias:      alias,
		Standalone: standalone,
	}
}

func cloneEnvMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func envFromOS() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	return out
}

func repoOrFolderName(cwd string) (slug string) {
	if cwd == "" {
		return "workspace"
	}
	cur := filepath.Clean(cwd)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return slugifyLabel(filepath.Base(cur))
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return slugifyLabel(filepath.Base(filepath.Clean(cwd)))
}

func isRepoDir(cwd string) (string, string) {
	if cwd == "" {
		return "workspace", "folder"
	}
	clean := filepath.Clean(cwd)
	cur := clean
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return slugifyLabel(filepath.Base(cur)), "repository"
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	return slugifyLabel(filepath.Base(clean)), "folder"
}

func slugifyLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	prevDash := false
	for _, r := range s {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if isAlnum {
			b.WriteRune(r)
			prevDash = false
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 48 {
		out = strings.TrimRight(out[:48], "-")
	}
	if out == "" {
		return "session"
	}
	return out
}
