// Package config implements layered trusted configuration loading, profile decorators,
// relative path resolution, project-file security sandboxing, provenance tracking,
// and trusted auto-update policy parsing.
package config

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/canonical"
	"github.com/Helms-AI/agent-bus/internal/envelope"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/markers"
	"github.com/Helms-AI/agent-bus/internal/plainenglish"
)

const ProjectFile = ".agent-bus.json"

var (
	ProfileRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	roomNamePrefixRe = regexp.MustCompile(`^[a-z0-9-]{0,32}$`)
	operatorHandleRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	operatorEmailRe  = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]{2,}$`)
)

// IgnoredProjectKeys tracks keys dropped from an untrusted project .agent-bus.json without recording values.
type IgnoredProjectKeys struct {
	File string   `json:"file"`
	Keys []string `json:"keys"`
}

// UpdateConfig holds trusted auto-update policy configuration (never readable from project files).
type UpdateConfig struct {
	Policy             string `json:"policy"`               // notify | stage | auto
	Channel            string `json:"channel"`              // stable | beta
	CheckIntervalHours int    `json:"check_interval_hours"` // e.g. 24
	Repo               string `json:"repo"`                 // owner/name override for testing
}

// LoadOptions parameterizes LoadConfig cleanly for tests and CLI usage.
type LoadOptions struct {
	CWD     string
	Env     map[string]string
	Profile string
	Scope   string
	Home    string
}

// Config encapsulates the resolved effective configuration and typed views.
type Config struct {
	Raw            map[string]any       `json:"-"`
	Provenance     map[string]string    `json:"provenance"`
	Sources        []string             `json:"sources"`
	Profile        string               `json:"profile,omitempty"`
	ProjectIgnored []IgnoredProjectKeys `json:"project_ignored"`
}

// BuiltinDefaults returns a fresh deep copy of built-in defaults matching Node v1.4.0 + update policy.
func BuiltinDefaults() map[string]any {
	return map[string]any{
		"agent":         nil,
		"operator":      nil,
		"root":          nil,
		"project_scope": "exact",
		"retention": map[string]any{
			"days":        nil,
			"replay_days": float64(30),
		},
		"routes":     []any{"local"},
		"wire_codec": "auto",
		"plain_language": map[string]any{
			"standard":            plainenglish.Standard,
			"mode":                plainenglish.ModeEnforce,
			"max_sentence_words":  float64(plainenglish.DefaultMaxSentenceWords),
			"max_paragraph_words": float64(plainenglish.DefaultMaxParagraphWords),
			"max_subject_words":   float64(plainenglish.DefaultMaxSubjectWords),
			"max_subject_chars":   float64(plainenglish.DefaultMaxSubjectChars),
		},
		"adapters": map[string]any{
			"local": map[string]any{"type": "local"},
		},
		"extensions":      map[string]any{},
		"mailbox":         map[string]any{"type": "filesystem"},
		"markers":         stringsToAny(markers.DefaultMarkers),
		"gate_markers":    stringsToAny(markers.DefaultGateMarkers),
		"urgent_markers":  stringsToAny(markers.DefaultUrgentMarkers),
		"receipt_markers": stringsToAny(markers.DefaultReceiptMarkers),
		"limits": map[string]any{
			"max_body_bytes": float64(16384),
		},
		"ttl_defaults": map[string]any{},
		"record": map[string]any{
			"markers":        stringsToAny(markers.DefaultRecordMarkers),
			"queue_dir":      nil,
			"ticket_pattern": envelope.MachineLineDefaultKeyPattern,
		},
		"registry": map[string]any{
			"agents": map[string]any{},
			"roles":  map[string]any{},
		},
		"registry_file": nil,
		"enroll": map[string]any{
			"to":               nil,
			"replace_after_s":  nil,
			"max_blob_bytes":   float64(3000),
			"default_may_send": []any{"ACK", "QUESTION", "ANSWER", "PROGRESS", "EVIDENCE", "BLOCKED"},
		},
		"rooms": map[string]any{
			"adapters":           nil,
			"create_by":          "*",
			"admins":             []any{},
			"name_prefix":        "",
			"name_pattern":       `^[a-z0-9][a-z0-9-]{0,79}$`,
			"max_open":           float64(20),
			"private_by_default": true,
			"archive_on_markers": []any{},
			"max_idle_hours":     nil,
		},
		"digest": map[string]any{
			"markers":          []any{},
			"interval_minutes": float64(15),
		},
		"poll_ms": float64(30000),
		"update": map[string]any{
			"policy":               "notify",
			"channel":              "stable",
			"check_interval_hours": float64(24),
			"repo":                 "Helms-AI/agent-bus",
		},
	}
}

func stringsToAny(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}
	return out
}

func getEnvMap(opts LoadOptions) (map[string]string, string) {
	out := make(map[string]string)
	if opts.Env != nil {
		for k, v := range opts.Env {
			out[k] = v
		}
	} else {
		for _, kv := range os.Environ() {
			if k, v, ok := strings.Cut(kv, "="); ok {
				out[k] = v
			}
		}
	}
	home := opts.Home
	if home == "" {
		home = out["HOME"]
	}
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return out, home
}

// DefaultConfigPath resolves the user configuration file path.
func DefaultConfigPath(env map[string]string, home string) string {
	if p := env["AGENT_BUS_CONFIG"]; p != "" {
		return p
	}
	if xdg := env["XDG_CONFIG_HOME"]; xdg != "" {
		return filepath.Join(xdg, "agent-bus", "config.json")
	}
	if runtime.GOOS == "windows" && env["APPDATA"] != "" {
		return filepath.Join(env["APPDATA"], "agent-bus", "config.json")
	}
	return filepath.Join(home, ".config", "agent-bus", "config.json")
}

// DefaultRoot resolves the fallback state root directory.
func DefaultRoot(env map[string]string, home string) string {
	if xdg := env["XDG_STATE_HOME"]; xdg != "" {
		return filepath.Join(xdg, "agent-bus")
	}
	if runtime.GOOS == "windows" {
		if lad := env["LOCALAPPDATA"]; lad != "" {
			return filepath.Join(lad, "agent-bus")
		}
		return filepath.Join(home, "AppData", "Local", "agent-bus")
	}
	return filepath.Join(home, ".local", "state", "agent-bus")
}

// ValidateProfileName validates a trusted profile slug.
func ValidateProfileName(name string) error {
	if !ProfileRe.MatchString(name) {
		return errors.New("bad_config", fmt.Sprintf("invalid profile name %q", name))
	}
	return nil
}

// ErrProfileNotFound distinguishes a profile that setup may create from a
// damaged, inaccessible or unsafe profile that must never trigger fallback.
var ErrProfileNotFound = stderrors.New("profile not found")

// ProfileConfigPath resolves a profile file strictly within `<configDir>/profiles/` and guards against symlink escapes.
func ProfileConfigPath(baseConfigPath, profile string) (string, error) {
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	profDir := filepath.Join(filepath.Dir(baseConfigPath), "profiles")
	candidate := filepath.Join(profDir, profile+".json")
	if info, err := os.Lstat(profDir); err == nil && !info.IsDir() {
		return "", errors.New("bad_config", fmt.Sprintf("profile %q requires a profiles directory at %s", profile, profDir))
	} else if err != nil && !os.IsNotExist(err) {
		return "", errors.Wrap("bad_config", "cannot inspect profile directory", err)
	}
	info, err := os.Lstat(candidate)
	if os.IsNotExist(err) {
		return "", errors.Wrap("bad_config", fmt.Sprintf("profile %q not found at %s", profile, candidate), ErrProfileNotFound)
	}
	if err != nil {
		return "", errors.Wrap("bad_config", "cannot inspect profile", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		realDir, errDir := filepath.EvalSymlinks(profDir)
		realTarget, errTarget := filepath.EvalSymlinks(candidate)
		if errDir != nil || errTarget != nil {
			return "", errors.New("bad_config", fmt.Sprintf("profile %q symlink cannot be resolved cleanly", profile))
		}
		rel, errRel := filepath.Rel(realDir, realTarget)
		if errRel != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
			return "", errors.New("bad_config", fmt.Sprintf("profile %q symlink escapes profiles directory", profile))
		}
	}
	return candidate, nil
}

// LoadConfig loads defaults -> adjacent registry -> user config -> profile -> project files -> env overrides.
func LoadConfig(opts LoadOptions) (*Config, error) {
	env, home := getEnvMap(opts)
	cwd := opts.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	raw := BuiltinDefaults()
	prov := make(map[string]string)
	markProvenance(raw, "", "built-in", prov)
	sources := []string{}
	projectIgnored := []IgnoredProjectKeys{}

	userPath := DefaultConfigPath(env, home)
	userDir := filepath.Dir(userPath)

	// Adjacent registry.json merges before user/config.json so inline registry keys take precedence.
	adjRegistryPath := filepath.Join(userDir, "registry.json")
	if _, err := os.Stat(adjRegistryPath); err == nil {
		regObj, err := readJSONObject(adjRegistryPath)
		if err != nil {
			return nil, err
		}
		raw["registry"] = canonical.DeepMerge(raw["registry"], regObj)
		markProvenance(regObj, "registry", adjRegistryPath, prov)
	}

	if _, err := os.Stat(userPath); err == nil {
		userObj, err := readJSONObject(userPath)
		if err != nil {
			return nil, err
		}
		delete(userObj, "env")
		resolveTrustedPaths(userObj, userDir)
		raw = canonical.DeepMerge(raw, userObj).(map[string]any)
		markProvenance(userObj, "", userPath, prov)
		sources = append(sources, userPath)

		// Support explicit trusted `registry_file` if specified in user config.
		if rf, ok := raw["registry_file"].(string); ok && rf != "" {
			if _, err := os.Stat(rf); err == nil {
				regObj, err := readJSONObject(rf)
				if err != nil {
					return nil, err
				}
				raw["registry"] = canonical.DeepMerge(raw["registry"], regObj)
				markProvenance(regObj, "registry", rf, prov)
			}
		}
	}

	profileName := opts.Profile
	profileSetExplicitly := opts.Profile != ""
	if !profileSetExplicitly {
		if envProf, hasEnv := env["AGENT_BUS_PROFILE"]; hasEnv && envProf != "" {
			profileName = envProf
			profileSetExplicitly = true
		}
	}
	if !profileSetExplicitly {
		if cfgProf, ok := raw["profile"].(string); ok && cfgProf != "" {
			profileName = cfgProf
		}
	}

	if profileSetExplicitly || profileName != "" {
		if profileName == "" {
			return nil, errors.New("bad_config", "profile name must be non-empty")
		}
		profPath, err := ProfileConfigPath(userPath, profileName)
		if err != nil {
			return nil, err
		}
		profObj, err := readJSONObject(profPath)
		if err != nil {
			return nil, err
		}
		// ApplyProfileEnvironment reads this block. It can hold credentials, so
		// keep it out of the effective configuration that commands print.
		delete(profObj, "env")
		resolveTrustedPaths(profObj, filepath.Dir(profPath))
		// Only a trusted profile may opt out of inheriting user credentials,
		// extensions and registry entries when connecting to another broker.
		if isolated, _ := profObj["isolated"].(bool); isolated {
			raw = BuiltinDefaults()
			clear(prov)
			markProvenance(raw, "", "built-in", prov)
			sources = nil
		}
		// Enrollment writes to this profile's own registry, never a sibling
		// profile named "registry" or an inherited user registry. Load it
		// before inline profile policy so local decisions remain authoritative.
		regPath, _ := profObj["registry_file"].(string)
		if regPath == "" {
			regDir := filepath.Join(filepath.Dir(profPath), "registries")
			if info, err := os.Lstat(regDir); err == nil && !info.IsDir() {
				return nil, errors.New("bad_config", "profile registries must be a directory")
			} else if err != nil && !os.IsNotExist(err) {
				return nil, err
			}
			regPath = filepath.Join(regDir, filepath.Base(profPath))
			profObj["registry_file"] = regPath
		}
		if info, err := os.Lstat(regPath); err == nil {
			if !info.Mode().IsRegular() {
				return nil, errors.New("bad_config", "profile registry must be a regular file")
			}
			registry, err := readJSONObject(regPath)
			if err != nil {
				return nil, err
			}
			raw["registry"] = canonical.DeepMerge(raw["registry"], registry)
			markProvenance(registry, "registry", regPath, prov)
		} else if !os.IsNotExist(err) {
			return nil, err
		}
		raw = canonical.DeepMerge(raw, profObj).(map[string]any)
		markProvenance(profObj, "", profPath, prov)
		sources = append(sources, profPath)
	}

	// Determine effective project scope before walking project configs.
	scope, _ := raw["project_scope"].(string)
	if scope == "" {
		scope = "exact"
	}
	if opts.Scope != "" {
		scope = opts.Scope
		prov["project_scope"] = "options"
	}
	if envScope := env["AGENT_BUS_PROJECT_SCOPE"]; envScope != "" {
		scope = envScope
		prov["project_scope"] = "environment"
	}
	if env["AGENT_BUS_NO_PROJECT_CONFIG"] == "1" {
		scope = "global"
		prov["project_scope"] = "environment"
	}
	raw["project_scope"] = scope

	projectFiles := findProjectFiles(cwd, scope)
	for _, pf := range projectFiles {
		projObj, err := readJSONObject(pf)
		if err != nil {
			return nil, err
		}
		allowed, ignored := FilterProjectLayer(projObj)
		if len(ignored) > 0 {
			sort.Strings(ignored)
			projectIgnored = append(projectIgnored, IgnoredProjectKeys{
				File: pf,
				Keys: ignored,
			})
		}
		raw = canonical.DeepMerge(raw, allowed).(map[string]any)
		markProvenance(allowed, "", pf, prov)
		sources = append(sources, pf)
	}

	// Environment variable overrides (strictly trusted runtime identity/root).
	if ag := env["AGENT_BUS_AGENT"]; ag != "" {
		raw["agent"] = ag
		prov["agent"] = "AGENT_BUS_AGENT"
	}
	if rt := env["AGENT_BUS_ROOT"]; rt != "" {
		absRoot := rt
		if !filepath.IsAbs(absRoot) {
			absRoot = filepath.Join(cwd, absRoot)
		}
		raw["root"] = filepath.Clean(absRoot)
		prov["root"] = "AGENT_BUS_ROOT"
	}
	if wc := strings.TrimSpace(env["AGENT_BUS_WIRE_CODEC"]); wc != "" {
		raw["wire_codec"] = strings.ToLower(wc)
		prov["wire_codec"] = "AGENT_BUS_WIRE_CODEC"
	}
	if plMode := strings.TrimSpace(env["AGENT_BUS_PLAIN_LANGUAGE"]); plMode != "" {
		plMap, _ := raw["plain_language"].(map[string]any)
		if plMap == nil {
			plMap = plainenglish.DefaultPolicy().ToMap()
		}
		plMap["mode"] = strings.ToLower(plMode)
		raw["plain_language"] = plMap
		prov["plain_language.mode"] = "AGENT_BUS_PLAIN_LANGUAGE"
	}

	// Fill dynamic fallback paths if unset.
	if raw["root"] == nil || raw["root"] == "" {
		raw["root"] = DefaultRoot(env, home)
	}
	rootStr, _ := raw["root"].(string)
	if rec, ok := raw["record"].(map[string]any); ok {
		if rec["queue_dir"] == nil || rec["queue_dir"] == "" {
			rec["queue_dir"] = filepath.Join(rootStr, "records")
		}
	}

	cfg := &Config{
		Raw:            raw,
		Provenance:     prov,
		Sources:        sources,
		Profile:        profileName,
		ProjectIgnored: projectIgnored,
	}
	if err := ValidateConfig(cfg.Raw); err != nil {
		return nil, err
	}
	if normWC, err := normalizeWireCodec(cfg.Raw["wire_codec"]); err == nil {
		cfg.Raw["wire_codec"] = normWC
	}
	return cfg, nil
}

func readJSONObject(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, errors.Wrap("bad_config", fmt.Sprintf("cannot read %s", path), err)
	}
	decoded, err := canonical.DecodeRaw(data)
	if err != nil {
		return nil, errors.Wrap("bad_config", fmt.Sprintf("%s is not valid JSON", path), err)
	}
	m, ok := decoded.(map[string]any)
	if !ok || m == nil {
		return nil, errors.New("bad_config", fmt.Sprintf("%s must contain a JSON object", path))
	}
	clean := canonical.DropUnsafeKeys(normalizeNumbers(m)).(map[string]any)
	return clean, nil
}

func normalizeNumbers(v any) any {
	switch tv := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(tv))
		for k, val := range tv {
			out[k] = normalizeNumbers(val)
		}
		return out
	case []any:
		out := make([]any, len(tv))
		for i, val := range tv {
			out[i] = normalizeNumbers(val)
		}
		return out
	default:
		return tv
	}
}

func resolveTrustedPaths(obj map[string]any, baseDir string) {
	resolveKey := func(m map[string]any, key string) {
		if s, ok := m[key].(string); ok && s != "" && !filepath.IsAbs(s) {
			m[key] = filepath.Clean(filepath.Join(baseDir, s))
		}
	}
	resolveKey(obj, "root")
	resolveKey(obj, "registry_file")
	if rec, ok := obj["record"].(map[string]any); ok {
		resolveKey(rec, "queue_dir")
	}
	if proto, ok := obj["protocol"].(map[string]any); ok {
		resolveKey(proto, "public_key_file")
		resolveKey(proto, "signing_key_file")
		if reg, ok := proto["registry"].(map[string]any); ok {
			resolveKey(reg, "directory")
		}
	}
	if adapters, ok := obj["adapters"].(map[string]any); ok {
		for _, aVal := range adapters {
			if am, ok := aVal.(map[string]any); ok {
				resolveKey(am, "root")
				resolveKey(am, "creds_file")
				resolveKey(am, "enrollment_credentials_dir")
				if tlsMap, ok := am["tls"].(map[string]any); ok {
					resolveKey(tlsMap, "ca_file")
					resolveKey(tlsMap, "cert_file")
					resolveKey(tlsMap, "key_file")
					resolveKey(tlsMap, "creds_file")
				}
			}
		}
	}
	if exts, ok := obj["extensions"].(map[string]any); ok {
		for _, eVal := range exts {
			if em, ok := eVal.(map[string]any); ok {
				resolveKey(em, "root")
				resolveKey(em, "sink")
				resolveKey(em, "checkpoint_file")
			}
		}
	}
}

func findProjectFiles(cwd, scope string) []string {
	if scope == "global" || cwd == "" {
		return nil
	}
	if scope == "exact" {
		p := filepath.Join(cwd, ProjectFile)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return []string{p}
		}
		return nil
	}
	// ancestors: collect from cwd upward, then reverse to outermost -> innermost.
	var list []string
	cur := filepath.Clean(cwd)
	for {
		p := filepath.Join(cur, ProjectFile)
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			list = append(list, p)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	slices.Reverse(list)
	return list
}

// FilterProjectLayer strips all non-allowlisted or out-of-bounds keys from an untrusted project .agent-bus.json.
func FilterProjectLayer(obj map[string]any) (map[string]any, []string) {
	allowed := map[string]any{}
	ignored := []string{}

	for k, v := range obj {
		switch k {
		case "poll_ms":
			if f, ok := numVal(v); ok && f >= 1000 {
				allowed["poll_ms"] = f
			} else {
				ignored = append(ignored, "poll_ms")
			}
		case "limits":
			lm, ok := v.(map[string]any)
			if !ok {
				ignored = append(ignored, "limits")
				continue
			}
			keep := map[string]any{}
			for lk, lv := range lm {
				if lk == "max_body_bytes" {
					if f, ok := numVal(lv); ok && f >= 1 && f <= 1048576 {
						keep["max_body_bytes"] = f
						continue
					}
				}
				ignored = append(ignored, "limits."+lk)
			}
			if len(keep) > 0 {
				allowed["limits"] = keep
			}
		case "rooms":
			rm, ok := v.(map[string]any)
			if !ok {
				ignored = append(ignored, "rooms")
				continue
			}
			keep := map[string]any{}
			for rk, rv := range rm {
				switch rk {
				case "max_open":
					if f, ok := numVal(rv); ok && math.Trunc(f) == f && f >= 1 && f <= 1000 {
						keep["max_open"] = f
						continue
					}
				case "name_prefix":
					if s, ok := rv.(string); ok && roomNamePrefixRe.MatchString(s) {
						keep["name_prefix"] = s
						continue
					}
				}
				ignored = append(ignored, "rooms."+rk)
			}
			if len(keep) > 0 {
				allowed["rooms"] = keep
			}
		case "adapters":
			if am, ok := v.(map[string]any); ok {
				for ak, av := range am {
					if nested, ok := av.(map[string]any); ok {
						for nk := range nested {
							ignored = append(ignored, fmt.Sprintf("adapters.%s.%s", ak, nk))
						}
					} else {
						ignored = append(ignored, "adapters."+ak)
					}
				}
			} else {
				ignored = append(ignored, "adapters")
			}
		case "wire_codec":
			// Trusted-only transport codec policy; never overridable from project files.
			ignored = append(ignored, k)
		default:
			ignored = append(ignored, k)
		}
	}
	return allowed, ignored
}

func numVal(v any) (float64, bool) {
	switch tv := v.(type) {
	case float64:
		return tv, !math.IsNaN(tv) && !math.IsInf(tv, 0)
	case int:
		return float64(tv), true
	case int64:
		return float64(tv), true
	default:
		if jn, ok := v.(interface{ Float64() (float64, error) }); ok {
			f, err := jn.Float64()
			return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
		}
		return 0, false
	}
}

func markProvenance(obj map[string]any, prefix, source string, prov map[string]string) {
	for k, v := range obj {
		path := k
		if prefix != "" {
			path = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok && len(sub) > 0 && !isDynamicMapContainer(path) {
			markProvenance(sub, path, source, prov)
		} else {
			prov[path] = source
		}
	}
}

func isDynamicMapContainer(path string) bool {
	return path == "adapters" || path == "extensions" || path == "ttl_defaults" ||
		path == "registry.agents" || path == "registry.roles" ||
		strings.HasPrefix(path, "adapters.") || strings.HasPrefix(path, "extensions.")
}

// ValidateConfig validates high-level configuration invariants.
func ValidateConfig(raw map[string]any) error {
	if ag, ok := raw["agent"].(string); ok && ag != "" {
		if !envelope.AgentRe.MatchString(ag) {
			return errors.New("bad_config", fmt.Sprintf("agent %q is not a valid agent id", ag))
		}
	}
	scope, _ := raw["project_scope"].(string)
	if scope != "exact" && scope != "ancestors" && scope != "global" {
		return errors.New("bad_config", fmt.Sprintf("invalid project_scope %q", scope))
	}

	adapters, _ := raw["adapters"].(map[string]any)
	routes, okRoutes := raw["routes"].([]any)
	if !okRoutes || len(routes) == 0 {
		return errors.New("bad_config", "routes must be a non-empty array")
	}
	for _, r := range routes {
		rs, ok := r.(string)
		if !ok || adapters == nil || adapters[rs] == nil {
			return errors.New("bad_config", fmt.Sprintf("route %q has no entry under adapters", fmt.Sprint(r)))
		}
	}

	if rawWC, exists := raw["wire_codec"]; exists && rawWC != nil {
		if _, err := normalizeWireCodec(rawWC); err != nil {
			return err
		}
	}
	if plRaw, exists := raw["plain_language"]; exists && plRaw != nil {
		plMap, ok := plRaw.(map[string]any)
		if !ok {
			return errors.New("bad_config", "plain_language must be an object")
		}
		if modeRaw, hasMode := plMap["mode"]; hasMode && modeRaw != nil {
			modeStr, okStr := modeRaw.(string)
			if !okStr {
				return errors.New("bad_config", "plain_language.mode must be a string (enforce, warn, or off)")
			}
			if _, err := plainenglish.NormalizeMode(modeStr); err != nil {
				return err
			}
		}
	}

	if upd, ok := raw["update"].(map[string]any); ok {
		pol, _ := upd["policy"].(string)
		if pol != "" && pol != "notify" && pol != "stage" && pol != "auto" {
			return errors.New("bad_config", fmt.Sprintf("invalid update.policy %q (expected notify, stage, or auto)", pol))
		}
	}
	if opRaw, exists := raw["operator"]; exists && opRaw != nil {
		opMap, ok := opRaw.(map[string]any)
		if !ok {
			return errors.New("bad_config", "operator must be an object")
		}
		if len(opMap) > 0 {
			handle, _ := opMap["handle"].(string)
			handle = strings.ToLower(strings.TrimSpace(handle))
			if !operatorHandleRe.MatchString(handle) {
				return errors.New("bad_config", fmt.Sprintf("invalid operator.handle %q", fmt.Sprint(opMap["handle"])))
			}
			name, _ := opMap["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" || len([]rune(name)) > 120 || strings.ContainsAny(name, "\r\n\t\x00") {
				return errors.New("bad_config", "operator.name must be 1..120 printable characters")
			}
			if emailRaw, hasEmail := opMap["email"]; hasEmail && emailRaw != nil {
				email, okEmail := emailRaw.(string)
				email = strings.TrimSpace(email)
				if !okEmail || (email != "" && (len(email) > 254 || !operatorEmailRe.MatchString(email))) {
					return errors.New("bad_config", fmt.Sprintf("invalid operator.email %q", fmt.Sprint(emailRaw)))
				}
			}
		}
	}
	return nil
}

// OperatorMap returns the raw configured operator identity map (or nil when unset).
func (c *Config) OperatorMap() map[string]any {
	if c == nil || c.Raw == nil {
		return nil
	}
	m, _ := c.Raw["operator"].(map[string]any)
	if len(m) == 0 {
		return nil
	}
	return m
}

// PlainLanguagePolicy returns the effective trusted ISO 24495-1:2023 plain-language policy.
func (c *Config) PlainLanguagePolicy() plainenglish.Policy {
	if c == nil || c.Raw == nil {
		return plainenglish.DefaultPolicy()
	}
	m, _ := c.Raw["plain_language"].(map[string]any)
	return plainenglish.PolicyFromMap(m)
}

// TargetUserConfigPath returns the trusted user config file path (or named profile path).
func TargetUserConfigPath(env map[string]string, profile string) (string, error) {
	resolvedEnv, home := getEnvMap(LoadOptions{Env: env})
	userCfg := DefaultConfigPath(resolvedEnv, home)
	if profile == "" {
		return userCfg, nil
	}
	if err := ValidateProfileName(profile); err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(userCfg), "profiles", profile+".json"), nil
}

// SaveUserOperator persists or removes the trusted `operator` object in the user's config file (0600).
// Passing nil deletes the `operator` key cleanly without disturbing any other config fields.
func SaveUserOperator(env map[string]string, profile string, opMap map[string]any) (string, error) {
	target, err := TargetUserConfigPath(env, profile)
	if err != nil {
		return "", err
	}
	dir, name, err := openConfigDirectory(target, profile)
	if err != nil {
		return "", err
	}
	defer dir.Close()

	// Preserve unrelated fields verbatim, including values from newer clients.
	doc := make(map[string]json.RawMessage)
	info, err := dir.Lstat(name)
	exists := err == nil
	if exists {
		if !info.Mode().IsRegular() {
			return "", errors.New("bad_config", "configuration must be a regular file")
		}
		raw, err := dir.ReadFile(name)
		if err != nil {
			return "", errors.Wrap("io_error", "read user config "+target, err)
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
				return "", errors.New("bad_config", "expected an object in user config "+target)
			}
		}
	} else if !os.IsNotExist(err) {
		return "", errors.Wrap("io_error", "inspect user config "+target, err)
	}
	if len(opMap) == 0 {
		delete(doc, "operator")
	} else {
		op, err := json.Marshal(opMap)
		if err != nil {
			return "", errors.Wrap("bad_config", "encode operator", err)
		}
		doc["operator"] = op
	}
	if err := writeUserConfig(dir, name, doc, exists); err != nil {
		return "", errors.Wrap("io_error", "commit user config", err)
	}
	return target, nil
}

// Agent returns the configured local agent ID or empty string.
func (c *Config) Agent() string {
	s, _ := c.Raw["agent"].(string)
	return s
}

// Root returns the resolved state directory path.
func (c *Config) Root() string {
	s, _ := c.Raw["root"].(string)
	return s
}

// Routes returns the configured delivery route names.
func (c *Config) Routes() []string {
	arr, _ := c.Raw["routes"].([]any)
	out := make([]string, 0, len(arr))
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// RecordQueueDir returns the resolved record sink queue directory.
func (c *Config) RecordQueueDir() string {
	if rec, ok := c.Raw["record"].(map[string]any); ok {
		if s, ok := rec["queue_dir"].(string); ok {
			return s
		}
	}
	return filepath.Join(c.Root(), "records")
}

// UpdatePolicy returns the trusted auto-update configuration.
func (c *Config) UpdatePolicy() UpdateConfig {
	out := UpdateConfig{
		Policy:             "notify",
		Channel:            "stable",
		CheckIntervalHours: 24,
		Repo:               "Helms-AI/agent-bus",
	}
	upd, _ := c.Raw["update"].(map[string]any)
	if upd == nil {
		return out
	}
	if s, ok := upd["policy"].(string); ok && s != "" {
		out.Policy = s
	}
	if s, ok := upd["channel"].(string); ok && s != "" {
		out.Channel = s
	}
	if n, ok := numVal(upd["check_interval_hours"]); ok && n > 0 {
		out.CheckIntervalHours = int(n)
	}
	if s, ok := upd["repo"].(string); ok && s != "" {
		out.Repo = s
	}
	return out
}

// PollMS returns the poll interval in milliseconds.
func (c *Config) PollMS() int {
	if f, ok := numVal(c.Raw["poll_ms"]); ok && f > 0 {
		return int(f)
	}
	return 30000
}

// MaxBodyBytes returns the configured envelope body size limit.
func (c *Config) MaxBodyBytes() int {
	if lm, ok := c.Raw["limits"].(map[string]any); ok {
		if f, ok := numVal(lm["max_body_bytes"]); ok && f > 0 {
			return int(f)
		}
	}
	return 16384
}

// WireCodec returns the normalized wire serialization codec ("auto", "protobuf-v2", or "json-v1"), defaulting to "auto".
func (c *Config) WireCodec() string {
	if c == nil || c.Raw == nil {
		return "auto"
	}
	if norm, err := normalizeWireCodec(c.Raw["wire_codec"]); err == nil {
		return norm
	}
	return "auto"
}

func normalizeWireCodec(v any) (string, error) {
	if v == nil {
		return "auto", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", errors.New("bad_config", fmt.Sprintf("invalid wire_codec %v (expected auto, protobuf-v2, or json-v1)", v))
	}
	norm := strings.ToLower(strings.TrimSpace(s))
	switch norm {
	case "", "auto":
		return "auto", nil
	case "protobuf-v2", "json-v1":
		return norm, nil
	default:
		return "", errors.New("bad_config", fmt.Sprintf("invalid wire_codec %q (expected auto, protobuf-v2, or json-v1)", s))
	}
}
