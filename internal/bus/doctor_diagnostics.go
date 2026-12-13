package bus

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Helms-AI/agent-bus/internal/adapters"
	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/enroll"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/spi"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// HarnessInfo summarizes whether an AI coding harness is installed on the host
// and whether agent-bus MCP or plugin wiring is configured for it.
type HarnessInfo struct {
	Name              string `json:"name"`
	Installed         bool   `json:"installed"`
	Configured        bool   `json:"configured"`
	ConfigPath        string `json:"config_path,omitempty"`
	Details           string `json:"details,omitempty"`
	Fix               string `json:"fix,omitempty"`
	InstalledVersion  string `json:"installed_version,omitempty"`
	CachedPluginCount int    `json:"cached_plugin_count,omitempty"`
}

// StaleProcess describes a running legacy Node or older-version agent-bus
// background process discovered during read-only runtime diagnostics.
type StaleProcess struct {
	PID     int    `json:"pid"`
	Kind    string `json:"kind"` // legacy_node | stale_version_mcp | stale_version_service
	Summary string `json:"summary"`
	Fix     string `json:"fix"`
}

type processEntry struct {
	PID     int
	Command string
}

// Package-level injectable hooks so unit tests stay 100% hermetic without
// touching real host processes.
var (
	listProcessesFn = defaultListProcesses
	isPIDAliveFn    = defaultIsPIDAlive
)

var (
	cachedPluginVerRe = regexp.MustCompile(`(?i)[/\\]agent-bus[/\\]v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)(?:[/\\]|$)`)
	inlineLaunchVerRe = regexp.MustCompile(`--\s+v?(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)\s+[0-9a-fA-F]{16,}`)
	semverCoreRe      = regexp.MustCompile(`^v?(\d+)\.(\d+)\.(\d+)(?:-(.+))?$`)
)

// DetectInstalledHarnesses consults harness-discovery@1 SPI first (honoring
// bindings.json, HARNESS_SPI_HOME, ^1.0.0) with a fail-open built-in fallback
// when zero SPI providers exist.
func DetectInstalledHarnesses(env map[string]string) []HarnessInfo {
	return DetectInstalledHarnessesWithContext(context.Background(), env)
}

// DetectInstalledHarnessesWithContext runs SPI-first harness detection using ctx.
func DetectInstalledHarnessesWithContext(ctx context.Context, env map[string]string) []HarnessInfo {
	if env == nil {
		env = envFromOS()
	}
	home := resolveDiagnosticHome(env)
	consumer := spi.NewDiscoveryConsumer(spi.NewContainer(spi.ContainerOptions{
		Env:    env,
		Caller: "agent-bus/doctor",
	}))
	spiRes, tier, provID := consumer.Detect(ctx, "global", nil, func() spi.DiscoveryDetectResult {
		return spi.DiscoveryDetectResult{}
	})
	if tier != spi.TierFallback && (len(spiRes.DetectedIDs) > 0 || len(spiRes.Harnesses) > 0) {
		return buildHarnessesFromSPI(env, home, spiRes, provID)
	}
	return detectInstalledHarnessesBuiltin(env, home)
}

func detectInstalledHarnessesBuiltin(env map[string]string, home string) []HarnessInfo {
	detectors := []func(map[string]string, string) (HarnessInfo, bool){
		detectClaudeHarness,
		detectCodexHarness,
		detectAntigravityHarness,
		detectCursorHarness,
		detectOpenCodeHarness,
	}
	out := make([]HarnessInfo, 0, len(detectors))
	for _, fn := range detectors {
		if info, ok := fn(env, home); ok {
			info.Details = secrets.ScrubText(info.Details)
			info.Fix = secrets.ScrubText(info.Fix)
			out = append(out, info)
		}
	}
	return out
}

func buildHarnessesFromSPI(env map[string]string, home string, res spi.DiscoveryDetectResult, providerID string) []HarnessInfo {
	idSet := make(map[string]bool)
	var ids []string
	addID := func(id string) {
		norm := strings.ToLower(strings.TrimSpace(id))
		if norm == "" || idSet[norm] {
			return
		}
		idSet[norm] = true
		ids = append(ids, norm)
	}
	for _, id := range res.DetectedIDs {
		addID(id)
	}
	for id, h := range res.Harnesses {
		if h.Detected || h.ConfigDir != nil || h.Adapter != nil {
			addID(id)
		}
	}
	sort.Strings(ids)

	out := make([]HarnessInfo, 0, len(ids))
	for _, id := range ids {
		dh := res.Harnesses[id]
		if dh.ConfigDir != nil && strings.TrimSpace(*dh.ConfigDir) != "" && !dh.Detected && !slices.Contains(res.DetectedIDs, id) {
			continue
		}
		envCopy := cloneStringMap(env)
		if dh.ConfigDir != nil && strings.TrimSpace(*dh.ConfigDir) != "" {
			expanded := spi.ExpandTilde(*dh.ConfigDir, env)
			switch id {
			case "claude":
				envCopy["CLAUDE_CONFIG_DIR"] = expanded
			case "codex":
				envCopy["CODEX_HOME"] = expanded
			case "cursor":
				envCopy["CURSOR_CONFIG_DIR"] = expanded
			case "opencode":
				envCopy["OPENCODE_CONFIG_DIR"] = expanded
			case "antigravity":
				envCopy["GEMINI_CONFIG_DIR"] = expanded
			}
		}
		var info HarnessInfo
		var matched bool
		switch id {
		case "claude":
			info, matched = detectClaudeHarness(envCopy, home)
		case "codex":
			info, matched = detectCodexHarness(envCopy, home)
		case "antigravity":
			info, matched = detectAntigravityHarness(envCopy, home)
		case "cursor":
			info, matched = detectCursorHarness(envCopy, home)
		case "opencode":
			info, matched = detectOpenCodeHarness(envCopy, home)
		}
		if !matched {
			cfgPath := ""
			if dh.ConfigDir != nil {
				cfgPath = spi.ExpandTilde(*dh.ConfigDir, env)
			}
			ver := ""
			if dh.Version != nil && *dh.Version != "" {
				ver = *dh.Version
			} else if dh.BinaryVersion != nil && *dh.BinaryVersion != "" {
				ver = *dh.BinaryVersion
			}
			info = HarnessInfo{
				Name:             id,
				Installed:        true,
				Configured:       false,
				ConfigPath:       cfgPath,
				InstalledVersion: ver,
				Details:          fmt.Sprintf("discovered via harness-discovery@1 (%s); no agent-bus wiring detected", providerID),
			}
		} else if info.InstalledVersion == "" {
			if dh.Version != nil && *dh.Version != "" {
				info.InstalledVersion = *dh.Version
			} else if dh.BinaryVersion != nil && *dh.BinaryVersion != "" {
				info.InstalledVersion = *dh.BinaryVersion
			}
		}
		info.Details = secrets.ScrubText(info.Details)
		info.Fix = secrets.ScrubText(info.Fix)
		out = append(out, info)
	}
	return out
}

func cloneStringMap(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func resolveDiagnosticHome(env map[string]string) string {
	if env != nil {
		if h := strings.TrimSpace(env["HOME"]); h != "" {
			return h
		}
		if h := strings.TrimSpace(env["USERPROFILE"]); h != "" {
			return h
		}
	}
	h, _ := os.UserHomeDir()
	return h
}

func resolveHarnessDir(env map[string]string, envKey, home string, defaultParts ...string) string {
	if env != nil {
		if v := strings.TrimSpace(env[envKey]); v != "" {
			return filepath.Clean(v)
		}
	}
	if home == "" {
		return ""
	}
	parts := append([]string{home}, defaultParts...)
	return filepath.Join(parts...)
}

func dirExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

func readJSONMap(path string) map[string]any {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil
	}
	return m
}

func detectClaudeHarness(env map[string]string, home string) (HarnessInfo, bool) {
	dir := resolveHarnessDir(env, "CLAUDE_CONFIG_DIR", home, ".claude")
	if !dirExists(dir) {
		return HarnessInfo{}, false
	}
	info := HarnessInfo{
		Name:       "claude",
		Installed:  true,
		ConfigPath: filepath.Join(dir, "settings.json"),
	}

	var sources []string
	var configPath string
	installedVersion := ""

	settingsPath := filepath.Join(dir, "settings.json")
	if doc := readJSONMap(settingsPath); doc != nil {
		enabledInSettings := false
		if ep, ok := doc["enabledPlugins"].(map[string]any); ok {
			for k, v := range ep {
				if isAgentBusPluginKey(k) {
					if b, ok := v.(bool); ok && b {
						enabledInSettings = true
						break
					}
				}
			}
		}
		if !enabledInSettings && mcpMapHasAgentBus(doc["mcpServers"]) {
			enabledInSettings = true
		}
		if enabledInSettings {
			sources = append(sources, "settings.json")
			if configPath == "" {
				configPath = settingsPath
			}
		}
	}

	installedPluginsPath := filepath.Join(dir, "plugins", "installed_plugins.json")
	if doc := readJSONMap(installedPluginsPath); doc != nil {
		found, ver := inspectInstalledPluginsDoc(doc)
		if found {
			sources = append(sources, "installed_plugins.json")
			if configPath == "" {
				configPath = installedPluginsPath
			}
			if ver != "" {
				installedVersion = ver
			}
		}
	}

	cacheDir := filepath.Join(dir, "plugins", "cache")
	cachedVersions, latestCached, firstCacheDir := inspectPluginCache(cacheDir)
	if len(cachedVersions) > 0 {
		info.CachedPluginCount = len(cachedVersions)
		sources = append(sources, "plugins/cache")
		if configPath == "" {
			configPath = firstCacheDir
		}
		if installedVersion == "" && latestCached != "" {
			installedVersion = latestCached
		}
	}

	directPluginDir := filepath.Join(dir, "plugins", "agent-bus")
	if dirExists(directPluginDir) {
		sources = append(sources, "plugins/agent-bus")
		if configPath == "" {
			configPath = directPluginDir
		}
		if installedVersion == "" {
			installedVersion = readPluginManifestVersion(directPluginDir)
		}
	}

	for _, mcpName := range []string{".mcp.json", "mcp.json"} {
		p := filepath.Join(dir, mcpName)
		if mcpJSONHasAgentBus(p) {
			sources = append(sources, mcpName)
			if configPath == "" {
				configPath = p
			}
		}
	}

	info.InstalledVersion = installedVersion
	if len(sources) > 0 {
		info.Configured = true
		info.ConfigPath = configPath
		details := append([]string{}, sources...)
		if installedVersion != "" {
			details = append(details, "version="+installedVersion)
		}
		if info.CachedPluginCount > 1 {
			details = append(details, fmt.Sprintf("%d cached plugin dirs", info.CachedPluginCount))
		}
		info.Details = strings.Join(details, ", ")
	} else {
		info.Details = "no agent-bus plugin or MCP server entry found"
		info.Fix = fmt.Sprintf("install the agent-bus Claude plugin or add agent-bus to %s", filepath.Join(dir, "mcp.json"))
	}
	return info, true
}

func detectCodexHarness(env map[string]string, home string) (HarnessInfo, bool) {
	dir := resolveHarnessDir(env, "CODEX_HOME", home, ".codex")
	if !dirExists(dir) {
		return HarnessInfo{}, false
	}
	configToml := filepath.Join(dir, "config.toml")
	info := HarnessInfo{
		Name:       "codex",
		Installed:  true,
		ConfigPath: configToml,
	}

	var sources []string
	var configPath string
	installedVersion := ""

	if tomlMentionsAgentBus(configToml) {
		sources = append(sources, "config.toml")
		configPath = configToml
	}

	cacheDir := filepath.Join(dir, "plugins", "cache")
	cachedVersions, latestCached, firstCacheDir := inspectPluginCache(cacheDir)
	if len(cachedVersions) > 0 {
		info.CachedPluginCount = len(cachedVersions)
		sources = append(sources, "plugins/cache")
		if configPath == "" {
			configPath = firstCacheDir
		}
		if latestCached != "" {
			installedVersion = latestCached
		}
	}

	directPluginDir := filepath.Join(dir, "plugins", "agent-bus")
	if dirExists(directPluginDir) {
		sources = append(sources, "plugins/agent-bus")
		if configPath == "" {
			configPath = directPluginDir
		}
		if installedVersion == "" {
			installedVersion = readPluginManifestVersion(directPluginDir)
		}
	}

	info.InstalledVersion = installedVersion
	if len(sources) > 0 {
		info.Configured = true
		info.ConfigPath = configPath
		details := append([]string{}, sources...)
		if installedVersion != "" {
			details = append(details, "version="+installedVersion)
		}
		if info.CachedPluginCount > 1 {
			details = append(details, fmt.Sprintf("%d cached plugin dirs", info.CachedPluginCount))
		}
		info.Details = strings.Join(details, ", ")
	} else {
		info.Details = "no agent-bus entry in config.toml or plugins directory"
		info.Fix = fmt.Sprintf("add [mcp_servers.agent-bus] to %s or install the agent-bus Codex plugin", configToml)
	}
	return info, true
}

func detectAntigravityHarness(env map[string]string, home string) (HarnessInfo, bool) {
	geminiCfgDir := resolveHarnessDir(env, "GEMINI_CONFIG_DIR", home, ".gemini", "config")
	var agyDir string
	if env != nil && strings.TrimSpace(env["GEMINI_CONFIG_DIR"]) != "" {
		cleanCfg := filepath.Clean(strings.TrimSpace(env["GEMINI_CONFIG_DIR"]))
		sibling := filepath.Join(filepath.Dir(cleanCfg), "antigravity")
		nested := filepath.Join(cleanCfg, "antigravity")
		switch {
		case dirExists(sibling):
			agyDir = sibling
		case dirExists(nested):
			agyDir = nested
		case filepath.Base(cleanCfg) == "config":
			agyDir = sibling
		case home != "":
			agyDir = filepath.Join(home, ".gemini", "antigravity")
		default:
			agyDir = sibling
		}
	} else if home != "" {
		agyDir = filepath.Join(home, ".gemini", "antigravity")
	}

	if !dirExists(agyDir) && !dirExists(geminiCfgDir) {
		return HarnessInfo{}, false
	}

	mcpConfigPath := filepath.Join(agyDir, "mcp_config.json")
	if agyDir == "" {
		mcpConfigPath = filepath.Join(geminiCfgDir, "mcp_config.json")
	}

	info := HarnessInfo{
		Name:       "antigravity",
		Installed:  true,
		ConfigPath: mcpConfigPath,
	}

	var sources []string
	var configPath string
	installedVersion := ""

	if mcpJSONHasAgentBus(mcpConfigPath) {
		sources = append(sources, "mcp_config.json")
		configPath = mcpConfigPath
	}

	for _, base := range []struct {
		dir   string
		label string
	}{
		{geminiCfgDir, "config/plugins"},
		{agyDir, "antigravity/plugins"},
	} {
		if base.dir == "" {
			continue
		}
		direct := filepath.Join(base.dir, "plugins", "agent-bus")
		if dirExists(direct) {
			sources = append(sources, base.label+"/agent-bus")
			if configPath == "" {
				configPath = direct
			}
			if installedVersion == "" {
				installedVersion = readPluginManifestVersion(direct)
			}
		}
		cachedVersions, latestCached, firstCacheDir := inspectPluginCache(filepath.Join(base.dir, "plugins", "cache"))
		if len(cachedVersions) > 0 {
			info.CachedPluginCount += len(cachedVersions)
			sources = append(sources, base.label+"/cache")
			if configPath == "" {
				configPath = firstCacheDir
			}
			if installedVersion == "" && latestCached != "" {
				installedVersion = latestCached
			}
		}
	}

	info.InstalledVersion = installedVersion
	if len(sources) > 0 {
		info.Configured = true
		info.ConfigPath = configPath
		details := append([]string{}, sources...)
		if installedVersion != "" {
			details = append(details, "version="+installedVersion)
		}
		if info.CachedPluginCount > 1 {
			details = append(details, fmt.Sprintf("%d cached plugin dirs", info.CachedPluginCount))
		}
		info.Details = strings.Join(details, ", ")
	} else {
		if fileExists(mcpConfigPath) {
			info.Details = "mcp_config.json has no agent-bus entry under mcpServers and no plugin installed"
		} else {
			info.Details = "no agent-bus entry in mcp_config.json and no plugin installed"
		}
		pluginTarget := filepath.Join(geminiCfgDir, "plugins", "agent-bus")
		info.Fix = fmt.Sprintf("add an \"agent-bus\" entry under mcpServers in %s or install the agent-bus plugin under %s", mcpConfigPath, pluginTarget)
	}
	return info, true
}

func detectCursorHarness(env map[string]string, home string) (HarnessInfo, bool) {
	dir := resolveHarnessDir(env, "CURSOR_CONFIG_DIR", home, ".cursor")
	if !dirExists(dir) {
		return HarnessInfo{}, false
	}
	mcpPath := filepath.Join(dir, "mcp.json")
	info := HarnessInfo{
		Name:       "cursor",
		Installed:  true,
		ConfigPath: mcpPath,
	}

	var sources []string
	var configPath string
	installedVersion := ""

	if mcpJSONHasAgentBus(mcpPath) {
		sources = append(sources, "mcp.json")
		configPath = mcpPath
	}

	direct := filepath.Join(dir, "plugins", "agent-bus")
	if dirExists(direct) {
		sources = append(sources, "plugins/agent-bus")
		if configPath == "" {
			configPath = direct
		}
		installedVersion = readPluginManifestVersion(direct)
	}

	cachedVersions, latestCached, firstCacheDir := inspectPluginCache(filepath.Join(dir, "plugins", "cache"))
	if len(cachedVersions) > 0 {
		info.CachedPluginCount = len(cachedVersions)
		sources = append(sources, "plugins/cache")
		if configPath == "" {
			configPath = firstCacheDir
		}
		if installedVersion == "" && latestCached != "" {
			installedVersion = latestCached
		}
	}

	info.InstalledVersion = installedVersion
	if len(sources) > 0 {
		info.Configured = true
		info.ConfigPath = configPath
		details := append([]string{}, sources...)
		if installedVersion != "" {
			details = append(details, "version="+installedVersion)
		}
		info.Details = strings.Join(details, ", ")
	} else {
		info.Details = "no agent-bus entry in mcp.json or plugins directory"
		info.Fix = fmt.Sprintf("add an \"agent-bus\" entry under mcpServers in %s or install the agent-bus Cursor plugin", mcpPath)
	}
	return info, true
}

func detectOpenCodeHarness(env map[string]string, home string) (HarnessInfo, bool) {
	dir := resolveHarnessDir(env, "OPENCODE_CONFIG_DIR", home, ".opencode")
	if !dirExists(dir) {
		return HarnessInfo{}, false
	}
	opencodeJSON := filepath.Join(dir, "opencode.json")
	mcpJSON := filepath.Join(dir, "mcp.json")
	info := HarnessInfo{
		Name:       "opencode",
		Installed:  true,
		ConfigPath: opencodeJSON,
	}

	var sources []string
	var configPath string
	installedVersion := ""

	if mcpJSONHasAgentBus(opencodeJSON, "mcp", "servers") {
		sources = append(sources, "opencode.json")
		configPath = opencodeJSON
	}
	if mcpJSONHasAgentBus(mcpJSON, "mcp", "servers") {
		sources = append(sources, "mcp.json")
		if configPath == "" {
			configPath = mcpJSON
		}
	}

	direct := filepath.Join(dir, "plugins", "agent-bus")
	if dirExists(direct) {
		sources = append(sources, "plugins/agent-bus")
		if configPath == "" {
			configPath = direct
		}
		installedVersion = readPluginManifestVersion(direct)
	}

	cachedVersions, latestCached, firstCacheDir := inspectPluginCache(filepath.Join(dir, "plugins", "cache"))
	if len(cachedVersions) > 0 {
		info.CachedPluginCount = len(cachedVersions)
		sources = append(sources, "plugins/cache")
		if configPath == "" {
			configPath = firstCacheDir
		}
		if installedVersion == "" && latestCached != "" {
			installedVersion = latestCached
		}
	}

	info.InstalledVersion = installedVersion
	if len(sources) > 0 {
		info.Configured = true
		info.ConfigPath = configPath
		details := append([]string{}, sources...)
		if installedVersion != "" {
			details = append(details, "version="+installedVersion)
		}
		info.Details = strings.Join(details, ", ")
	} else {
		info.Details = "no agent-bus entry in opencode.json, mcp.json, or plugins directory"
		info.Fix = fmt.Sprintf("add an \"agent-bus\" MCP entry to %s (or %s) or install the agent-bus OpenCode plugin", opencodeJSON, mcpJSON)
	}
	return info, true
}

func isAgentBusPluginKey(k string) bool {
	low := strings.ToLower(strings.TrimSpace(k))
	return low == "agent-bus" || strings.HasPrefix(low, "agent-bus@")
}

func inspectInstalledPluginsDoc(doc map[string]any) (bool, string) {
	containers := []map[string]any{doc}
	if sub, ok := doc["plugins"].(map[string]any); ok && sub != nil {
		containers = append([]map[string]any{sub}, containers...)
	}
	found := false
	bestVer := ""
	for _, container := range containers {
		for k, v := range container {
			if !isAgentBusPluginKey(k) {
				continue
			}
			switch tv := v.(type) {
			case []any:
				if len(tv) == 0 {
					continue
				}
				found = true
				for _, item := range tv {
					if em, ok := item.(map[string]any); ok {
						if ver, _ := em["version"].(string); ver != "" {
							bestVer = pickHigherVersion(bestVer, ver)
						}
					}
				}
			case map[string]any:
				found = true
				if ver, _ := tv["version"].(string); ver != "" {
					bestVer = pickHigherVersion(bestVer, ver)
				}
			case bool:
				if tv {
					found = true
				}
			}
		}
		if found {
			break
		}
	}
	return found, bestVer
}

func inspectPluginCache(cacheDir string) (versions []string, latest string, firstDir string) {
	mkts, err := os.ReadDir(cacheDir)
	if err != nil {
		return nil, "", ""
	}
	for _, m := range mkts {
		if !m.IsDir() || strings.HasPrefix(m.Name(), ".") {
			continue
		}
		abDir := filepath.Join(cacheDir, m.Name(), "agent-bus")
		if !dirExists(abDir) {
			continue
		}
		if firstDir == "" {
			firstDir = abDir
		}
		ents, rErr := os.ReadDir(abDir)
		if rErr != nil {
			continue
		}
		subVerFound := false
		for _, e := range ents {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
				continue
			}
			name := e.Name()
			// Treat typical version subdirectories as cached plugin entries; ignore non-version source folders
			// if the plugin root itself was unpacked directly into agent-bus/.
			if _, ok := parseSemverParts(name); ok {
				subVerFound = true
				versions = append(versions, name)
				latest = pickHigherVersion(latest, name)
				continue
			}
			subPath := filepath.Join(abDir, name)
			if v := readPluginManifestVersion(subPath); v != "" {
				subVerFound = true
				versions = append(versions, v)
				latest = pickHigherVersion(latest, v)
			}
		}
		if !subVerFound && len(ents) > 0 {
			ver := readPluginManifestVersion(abDir)
			if ver == "" {
				ver = m.Name()
			}
			versions = append(versions, ver)
			if _, ok := parseSemverParts(ver); ok {
				latest = pickHigherVersion(latest, ver)
			}
		}
	}
	sort.Strings(versions)
	return versions, latest, firstDir
}

func readPluginManifestVersion(pluginDir string) string {
	candidates := []string{
		filepath.Join(pluginDir, ".claude-plugin", "plugin.json"),
		filepath.Join(pluginDir, ".codex-plugin", "plugin.json"),
		filepath.Join(pluginDir, "package.json"),
	}
	for _, p := range candidates {
		if doc := readJSONMap(p); doc != nil {
			if v, ok := doc["version"].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	return ""
}

func mcpJSONHasAgentBus(path string, extraSectionKeys ...string) bool {
	doc := readJSONMap(path)
	if doc == nil {
		return false
	}
	keys := append([]string{"mcpServers"}, extraSectionKeys...)
	for _, k := range keys {
		if mcpMapHasAgentBus(doc[k]) {
			return true
		}
	}
	return false
}

func mcpMapHasAgentBus(raw any) bool {
	servers, ok := raw.(map[string]any)
	if !ok || len(servers) == 0 {
		return false
	}
	for k, v := range servers {
		srv, isMap := v.(map[string]any)
		if isMap {
			if dis, ok := srv["disabled"].(bool); ok && dis {
				continue
			}
			if en, ok := srv["enabled"].(bool); ok && !en {
				continue
			}
		}
		lowKey := strings.ToLower(strings.TrimSpace(k))
		if lowKey == "agent-bus" || strings.Contains(lowKey, "agent-bus") {
			if v != nil {
				return true
			}
		}
		if isMap {
			if cmd, _ := srv["command"].(string); strings.Contains(strings.ToLower(cmd), "agent-bus") {
				return true
			}
			if args, ok := srv["args"].([]any); ok {
				for _, a := range args {
					if s, ok := a.(string); ok && strings.Contains(strings.ToLower(s), "agent-bus") {
						return true
					}
				}
			}
		}
	}
	return false
}

func tomlMentionsAgentBus(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	inAgentBusSection := false
	sectionFound := false
	sectionDisabled := false
	otherMention := false

	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		// Strip trailing comments outside quotes conservatively.
		active := stripTOMLComment(trimmed)
		if active == "" {
			continue
		}
		if strings.HasPrefix(active, "[") && strings.HasSuffix(active, "]") {
			if inAgentBusSection && !sectionDisabled {
				return true
			}
			lowSec := strings.ToLower(active)
			inAgentBusSection = strings.Contains(lowSec, "agent-bus")
			sectionDisabled = false
			if inAgentBusSection {
				sectionFound = true
			}
			continue
		}
		if inAgentBusSection {
			lowLine := strings.ToLower(strings.ReplaceAll(active, " ", ""))
			if lowLine == "enabled=false" || lowLine == "disabled=true" {
				sectionDisabled = true
			}
			continue
		}
		if strings.Contains(strings.ToLower(active), "agent-bus") {
			otherMention = true
		}
	}
	if inAgentBusSection && !sectionDisabled {
		return true
	}
	if sectionFound {
		return otherMention
	}
	return otherMention
}

func stripTOMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble && ch == '\\' {
			escaped = true
			continue
		}
		if ch == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if ch == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if ch == '#' && !inSingle && !inDouble {
			return strings.TrimSpace(line[:i])
		}
	}
	return strings.TrimSpace(line)
}

// DetectStaleProcesses inspects running OS processes in read-only, bounded-time
// mode to flag legacy Node agent-bus processes and outdated cached-version MCP
// or service daemons. Never runs when AGENT_BUS_DOCTOR_SKIP_PROCS=1.
func DetectStaleProcesses(env map[string]string, currentVersion string) []StaleProcess {
	if env != nil && env["AGENT_BUS_DOCTOR_SKIP_PROCS"] == "1" {
		return nil
	}
	curVer := strings.TrimSpace(currentVersion)
	if curVer == "" {
		curVer = version.Version
	}

	ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
	defer cancel()
	procs, err := listProcessesFn(ctx)
	if err != nil || len(procs) == 0 {
		return nil
	}

	selfPID := os.Getpid()
	var out []StaleProcess
	for _, p := range procs {
		if p.PID <= 0 || p.PID == selfPID {
			continue
		}
		cmd := strings.TrimSpace(p.Command)
		if cmd == "" {
			continue
		}
		if sp, stale := classifyStaleProcess(p.PID, cmd, curVer); stale {
			out = append(out, sp)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].PID < out[j].PID
	})
	return out
}

func defaultListProcesses(ctx context.Context) ([]processEntry, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, "ps", "-ax", "-o", "pid=,command=")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, err
	}
	lines := strings.Split(stdout.String(), "\n")
	out := make([]processEntry, 0, len(lines))
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		idx := strings.IndexAny(line, " \t")
		if idx <= 0 {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(line[:idx]))
		if err != nil || pid <= 0 {
			continue
		}
		command := strings.TrimSpace(line[idx:])
		if command == "" {
			continue
		}
		out = append(out, processEntry{PID: pid, Command: command})
	}
	return out, nil
}

func classifyStaleProcess(pid int, rawCmd, currentVersion string) (StaleProcess, bool) {
	low := strings.ToLower(rawCmd)
	if !strings.Contains(low, "agent-bus") {
		return StaleProcess{}, false
	}
	if isTestRunnerOrInspector(low) {
		return StaleProcess{}, false
	}

	fields := strings.Fields(rawCmd)
	if len(fields) == 0 {
		return StaleProcess{}, false
	}
	exeBase := strings.ToLower(filepath.Base(fields[0]))
	isNode := exeBase == "node" || exeBase == "nodejs" || exeBase == "node.exe"
	isAgentBusBin := exeBase == "agent-bus" || exeBase == "agent-bus.exe"

	// Scrub BEFORE truncating or formatting into summary so partial secrets can never leak.
	scrubbed := secrets.ScrubText(rawCmd)
	excerpt := truncateSummary(scrubbed, 140)
	foundVer := extractCommandVersion(rawCmd)

	if isNode {
		// Current v2 MCP launcher shim (`scripts/mcp-launch.mjs`) is healthy unless it runs from an older cached version.
		if strings.Contains(low, "mcp-launch.mjs") {
			if foundVer != "" && isOlderVersion(foundVer, currentVersion) {
				return StaleProcess{
					PID:     pid,
					Kind:    "stale_version_mcp",
					Summary: fmt.Sprintf("MCP launcher running v%s (current v%s): %s", foundVer, currentVersion, excerpt),
					Fix:     fmt.Sprintf("restart the harness session using pid %d so it reloads agent-bus v%s", pid, currentVersion),
				}, true
			}
			return StaleProcess{}, false
		}

		// Legacy Node agent-bus watcher, CLI, or v0/v1 MCP runtime.
		hasLegacyScript := strings.Contains(low, "bin/agent-bus.mjs") ||
			strings.Contains(low, "scripts/agent-bus") ||
			strings.Contains(low, "lib/mcp.mjs") ||
			strings.Contains(low, "lib/cli.mjs") ||
			strings.Contains(low, "mcp-launch.cjs")
		hasSubcmd := hasCommandToken(fields[1:], "watch") || hasCommandToken(fields[1:], "mcp")
		if hasLegacyScript || hasSubcmd {
			verLabel := ""
			if foundVer != "" {
				verLabel = fmt.Sprintf(" (v%s)", foundVer)
			}
			fix := fmt.Sprintf("terminate legacy Node process (kill %d) and use the Go agent-bus runtime", pid)
			if hasCommandToken(fields[1:], "mcp") || strings.Contains(low, "mcp") {
				fix = fmt.Sprintf("restart the harness session (or kill %d) so it runs the Go agent-bus MCP server", pid)
			}
			return StaleProcess{
				PID:     pid,
				Kind:    "legacy_node",
				Summary: fmt.Sprintf("legacy Node agent-bus process%s: %s", verLabel, excerpt),
				Fix:     fix,
			}, true
		}
		return StaleProcess{}, false
	}

	if isAgentBusBin {
		isMCP := hasCommandToken(fields[1:], "mcp")
		isServiceRun := hasCommandSequence(fields[1:], "service", "run")
		if !isMCP && !isServiceRun {
			return StaleProcess{}, false
		}
		if foundVer != "" && isOlderVersion(foundVer, currentVersion) {
			if isServiceRun {
				return StaleProcess{
					PID:     pid,
					Kind:    "stale_version_service",
					Summary: fmt.Sprintf("agent-bus service running v%s (current v%s): %s", foundVer, currentVersion, excerpt),
					Fix:     fmt.Sprintf("run 'agent-bus service restart' to upgrade background service (pid %d) to v%s", pid, currentVersion),
				}, true
			}
			return StaleProcess{
				PID:     pid,
				Kind:    "stale_version_mcp",
				Summary: fmt.Sprintf("agent-bus MCP running v%s (current v%s): %s", foundVer, currentVersion, excerpt),
				Fix:     fmt.Sprintf("restart the harness session using pid %d so it reloads agent-bus v%s", pid, currentVersion),
			}, true
		}
	}

	return StaleProcess{}, false
}

func isTestRunnerOrInspector(lowCmd string) bool {
	fields := strings.Fields(lowCmd)
	if len(fields) == 0 {
		return true
	}
	exe := filepath.Base(fields[0])
	switch exe {
	case "ps", "grep", "egrep", "fgrep", "rg", "awk", "sed", "tail", "head", "less", "cat":
		return true
	}
	if exe == "go" && len(fields) > 1 && fields[1] == "test" {
		return true
	}
	if exe == "npm" && len(fields) > 1 && fields[1] == "test" {
		return true
	}
	if (exe == "node" || exe == "nodejs" || exe == "node.exe") && hasCommandToken(fields[1:], "--test") {
		return true
	}
	for _, tok := range fields {
		base := filepath.Base(tok)
		if base == "vitest" || base == "jest" || base == "mocha" || base == "pytest" {
			return true
		}
		if strings.HasSuffix(base, ".test") {
			return true
		}
	}
	return false
}

func hasCommandToken(tokens []string, want string) bool {
	for _, t := range tokens {
		if strings.EqualFold(strings.Trim(t, `"'`), want) {
			return true
		}
	}
	return false
}

func hasCommandSequence(tokens []string, first, second string) bool {
	for i := 0; i+1 < len(tokens); i++ {
		if strings.EqualFold(tokens[i], first) && strings.EqualFold(tokens[i+1], second) {
			return true
		}
	}
	return false
}

func extractCommandVersion(cmd string) string {
	if m := cachedPluginVerRe.FindStringSubmatch(cmd); len(m) == 2 {
		return m[1]
	}
	if m := inlineLaunchVerRe.FindStringSubmatch(cmd); len(m) == 2 {
		return m[1]
	}
	return ""
}

func truncateSummary(s string, maxLen int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= maxLen || maxLen <= 3 {
		return s
	}
	return s[:maxLen-3] + "..."
}

type semverParts struct {
	major int
	minor int
	patch int
	pre   string
}

func parseSemverParts(raw string) (semverParts, bool) {
	m := semverCoreRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 4 {
		return semverParts{}, false
	}
	maj, err1 := strconv.Atoi(m[1])
	min, err2 := strconv.Atoi(m[2])
	pat, err3 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || err3 != nil {
		return semverParts{}, false
	}
	return semverParts{major: maj, minor: min, patch: pat, pre: m[4]}, true
}

func compareSemver(a, b string) (int, bool) {
	pa, okA := parseSemverParts(a)
	pb, okB := parseSemverParts(b)
	if !okA || !okB {
		return 0, false
	}
	if pa.major != pb.major {
		if pa.major < pb.major {
			return -1, true
		}
		return 1, true
	}
	if pa.minor != pb.minor {
		if pa.minor < pb.minor {
			return -1, true
		}
		return 1, true
	}
	if pa.patch != pb.patch {
		if pa.patch < pb.patch {
			return -1, true
		}
		return 1, true
	}
	if pa.pre == pb.pre {
		return 0, true
	}
	// Release > prerelease.
	if pa.pre == "" {
		return 1, true
	}
	if pb.pre == "" {
		return -1, true
	}
	if pa.pre < pb.pre {
		return -1, true
	}
	return 1, true
}

func pickHigherVersion(cur, cand string) string {
	if cur == "" {
		return cand
	}
	if cmp, ok := compareSemver(cand, cur); ok {
		if cmp > 0 {
			return cand
		}
		return cur
	}
	if cand > cur {
		return cand
	}
	return cur
}

func isOlderVersion(found, current string) bool {
	if cmp, ok := compareSemver(found, current); ok {
		return cmp < 0
	}
	// If currentVersion is non-semver (e.g. "dev"), still flag legacy v0.x/v1.x runtimes.
	if pf, ok := parseSemverParts(found); ok && pf.major < 2 {
		return true
	}
	return false
}

// HasEnrolledAdapterCreds checks read-only local enrollment metadata and
// file-backed credential directories to determine whether credentials for
// adapterName appear to be enrolled via `agent-bus enroll`.
//
// CRITICAL macOS SAFETY: This function NEVER invokes `security` or touches OS
// Keychain items so `doctor` can never trigger an interactive Keychain GUI prompt.
func HasEnrolledAdapterCreds(cfg *config.Config, env map[string]string, adapterName string) (bool, string) {
	if strings.TrimSpace(adapterName) == "" {
		return false, ""
	}
	if env == nil {
		env = envFromOS()
	}

	// 1. Check file credential store directory (`<CredentialDir>/<adapterName>/*`) without reading secret contents.
	credDir := enroll.CredentialDir(env)
	adapterCredDir := filepath.Join(credDir, adapterName)
	if hasNonEmptyFiles(adapterCredDir) {
		return true, fmt.Sprintf("credential store %s", adapterCredDir)
	}

	// 2. Check read-only enroller metadata under `<root>/state/enroll/` (written on both Keychain and file stores).
	if cfg != nil && cfg.Root() != "" {
		stateDir := filepath.Join(cfg.Root(), "state")
		enrollDir := filepath.Join(stateDir, "enroll")
		agent := cfg.Agent()

		// 2a. `<stateDir>/enroll/holders.json` records enrolled agents and their adapters.
		holdersPath := filepath.Join(enrollDir, "holders.json")
		if holders := readJSONMap(holdersPath); len(holders) > 0 {
			if agent != "" && holderHasAdapter(holders[agent], adapterName) {
				return true, "enroll holders metadata"
			}
			for _, rawH := range holders {
				if holderHasAdapter(rawH, adapterName) {
					return true, "enroll holders metadata"
				}
			}
		}

		// 2b. `<stateDir>/enroll/used/<agent>/<grantID>` is written atomically on `enroll accept`,
		// including when credentials were stored in macOS Keychain.
		usedDir := filepath.Join(enrollDir, "used")
		if agent != "" && hasNonEmptyFiles(filepath.Join(usedDir, agent)) {
			return true, "enrolled grant record"
		}
		if entries, err := os.ReadDir(usedDir); err == nil {
			for _, e := range entries {
				if e.IsDir() && hasNonEmptyFiles(filepath.Join(usedDir, e.Name())) {
					return true, "enrolled grant record"
				}
			}
		}

		// 2c. `<stateDir>/enroll/transactions/<agent>.json` (in-progress accept transaction).
		if agent != "" && fileExists(filepath.Join(enrollDir, "transactions", agent+".json")) {
			return true, "enrollment transaction metadata"
		}

		// 2d. `<stateDir>/enroll.json` (legacy/custom enrollment metadata if present).
		if doc := readJSONMap(filepath.Join(stateDir, "enroll.json")); len(doc) > 0 {
			if rawAds, ok := doc["adapters"].(map[string]any); ok && rawAds[adapterName] != nil {
				return true, "enroll.json metadata"
			}
		}
	}

	// 3. Check in-memory registry enrollment metadata (`registry.agents.<agent>.enrolled`).
	if cfg != nil && cfg.Raw != nil {
		if reg, _ := cfg.Raw["registry"].(map[string]any); reg != nil {
			if agents, _ := reg["agents"].(map[string]any); agents != nil {
				if agent := cfg.Agent(); agent != "" {
					if ent, _ := agents[agent].(map[string]any); ent != nil {
						if en, _ := ent["enrolled"].(map[string]any); len(en) > 0 {
							return true, "registry enrollment metadata"
						}
					}
				}
			}
		}
	}

	return false, ""
}

func hasNonEmptyFiles(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), ".tmp") {
			continue
		}
		info, iErr := e.Info()
		if iErr == nil && info.Size() > 0 {
			return true
		}
	}
	return false
}

func holderHasAdapter(rawHolder any, adapterName string) bool {
	hm, ok := rawHolder.(map[string]any)
	if !ok || hm == nil {
		return false
	}
	ads, ok := hm["adapters"].(map[string]any)
	return ok && ads != nil && ads[adapterName] != nil
}

// ReadOnboardingDescriptor reads `<root>/onboarding.json` if present and returns
// a secret-scrubbed map, or nil when absent or invalid.
func ReadOnboardingDescriptor(root string) map[string]any {
	if root == "" {
		return nil
	}
	m := readJSONMap(filepath.Join(root, "onboarding.json"))
	if len(m) == 0 {
		return nil
	}
	redacted, _ := secrets.RedactDeep(m).(map[string]any)
	return redacted
}

func isLinuxProcStatDead(stat string) bool {
	idx := strings.LastIndexByte(stat, ')')
	if idx < 0 || idx+1 >= len(stat) {
		return false
	}
	rest := strings.TrimSpace(stat[idx+1:])
	if len(rest) == 0 {
		return false
	}
	return rest[0] == 'Z' || rest[0] == 'X' || rest[0] == 'x'
}

func defaultIsPIDAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err != nil && !stderrors.Is(err, syscall.EPERM) {
		return false
	}
	if runtime.GOOS == "linux" {
		raw, rErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if rErr != nil {
			if os.IsNotExist(rErr) {
				return false
			}
			return true
		}
		if isLinuxProcStatDead(string(raw)) {
			return false
		}
	}
	return true
}

func missingAdapterCredEnvs(cfg *config.Config, ad adapters.Adapter, adapterName string, env map[string]string) []string {
	var candidates []string
	addCand := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !slices.Contains(candidates, name) {
			candidates = append(candidates, name)
		}
	}

	if cfg != nil && cfg.Raw != nil {
		if adMap, _ := cfg.Raw["adapters"].(map[string]any); adMap != nil {
			if rawCfg, _ := adMap[adapterName].(map[string]any); rawCfg != nil {
				for _, key := range []string{"token_env", "bot_token_env", "password_env", "user_env"} {
					if v, _ := rawCfg[key].(string); v != "" {
						addCand(v)
					}
				}
			}
		}
	}

	if ad != nil {
		for _, spec := range ad.CredentialSpec() {
			if spec.Required && spec.Env != "" {
				addCand(spec.Env)
			}
		}
	}

	var missing []string
	for _, envVar := range candidates {
		if env == nil || strings.TrimSpace(env[envVar]) == "" {
			missing = append(missing, envVar)
		}
	}
	return missing
}

func isAuthOrCredError(msg string) bool {
	low := strings.ToLower(msg)
	for _, kw := range []string{"missing ", "auth", "token", "credential", "unauthorized", "permission", "violation", "password"} {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}

func diagnoseAdapterFailure(cfg *config.Config, env map[string]string, name string, ad adapters.Adapter, msg string, active bool) (level, text, fix string) {
	level = "fail"
	text = fmt.Sprintf("%s unhealthy: %s", name, msg)
	if !active {
		level = "warn"
		text = fmt.Sprintf("%s unhealthy (inactive adapter, not in routes): %s", name, msg)
	}

	missingEnvs := missingAdapterCredEnvs(cfg, ad, name, env)
	hasEnrolled, _ := HasEnrolledAdapterCreds(cfg, env, name)

	if len(missingEnvs) > 0 {
		envList := strings.Join(missingEnvs, ", ")
		if hasEnrolled {
			fix = fmt.Sprintf("credential is stored via agent-bus enroll (not in current shell env); run 'agent-bus enroll exec -- agent-bus doctor' or export %s", envList)
		} else {
			fix = fmt.Sprintf("%s is not set in current shell env; export %s or run 'agent-bus enroll exec -- agent-bus doctor' if stored via agent-bus enroll", envList, envList)
		}
		return level, text, fix
	}

	if hasEnrolled && isAuthOrCredError(msg) {
		fix = "credential is stored via agent-bus enroll (not in current shell env); run 'agent-bus enroll exec -- agent-bus doctor'"
		return level, text, fix
	}

	return level, text, "check adapter connectivity/credentials"
}
