package bus

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"sync"

	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/extensions"
	"github.com/ryanhelms/agent-bus/internal/identity"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/router"
	"github.com/ryanhelms/agent-bus/internal/secrets"
	"github.com/ryanhelms/agent-bus/internal/state"
	"github.com/ryanhelms/agent-bus/internal/version"
)

// BackboneSummary inspects configured routes/adapters and describes the canonical transport backbone.
func BackboneSummary(cfg *config.Config) map[string]any {
	adMap, _ := cfg.Raw["adapters"].(map[string]any)
	routes := cfg.Routes()
	for name, rawAd := range adMap {
		m, _ := rawAd.(map[string]any)
		if m == nil {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = name
		}
		if tp == "nats" {
			cc := natsutil.ClientConfigFromMap(m)
			paths, _ := natsutil.Subjects(cc.Namespace)
			srvs := cc.Servers
			if len(srvs) == 0 {
				srvs = []string{"nats://127.0.0.1:4222"}
			}
			return secrets.RedactDeep(map[string]any{
				"type":           "nats",
				"adapter":        name,
				"namespace":      paths.Namespace,
				"stream":         paths.Stream,
				"servers":        srvs,
				"primary_routes": routes,
			}).(map[string]any)
		}
	}
	var primary any = nil
	first := "local"
	if len(routes) > 0 {
		primary = routes[0]
		first = routes[0]
	}
	return secrets.RedactDeep(map[string]any{
		"type":           first,
		"adapter":        primary,
		"namespace":      nil,
		"stream":         nil,
		"servers":        nil,
		"primary_routes": routes,
	}).(map[string]any)
}

// ExtensionSummary returns configured and installed extension metadata, checkpoints, pause flags, and DLQ counts.
func ExtensionSummary(ctx context.Context, cfg *config.Config, stateDir string, env map[string]string, nameFilter string) (map[string]any, error) {
	return ExtensionSummaryWithPool(ctx, cfg, stateDir, env, nil, nameFilter)
}

// ExtensionSummaryWithPool merges static config extensions with persisted JetStream/filesystem installed packages.
func ExtensionSummaryWithPool(ctx context.Context, cfg *config.Config, stateDir string, env map[string]string, pool *natsutil.ConnectionPool, nameFilter string) (map[string]any, error) {
	extCfg, _ := cfg.Raw["extensions"].(map[string]any)
	var installed []*extensions.InstalledExtensionRecord
	storageBackend := ""
	if pm, pmClose, pmErr := OpenPackageManager(ctx, cfg, env, pool); pmErr == nil && pm != nil {
		storageBackend = pm.Store.Backend()
		if recs, lErr := pm.Store.ListRecords(ctx); lErr == nil {
			installed = recs
		}
		pmClose()
	}
	supStates := map[string]extensions.SupervisedExtensionState{}
	if js, cc, rel, jsErr := OpenNatsJS(ctx, cfg, env, pool); jsErr == nil {
		if _, stMap, sErr := extensions.ListSupervisorSnapshots(ctx, js, cc.Namespace); sErr == nil {
			supStates = stMap
		}
		rel()
	}

	if nameFilter != "" {
		foundStatic := extCfg != nil && extCfg[nameFilter] != nil
		foundInstalled := false
		for _, r := range installed {
			if r.Name == nameFilter {
				foundInstalled = true
				break
			}
		}
		if !foundStatic && !foundInstalled {
			return nil, buserr.New("not_found", "unknown extension "+nameFilter)
		}
	}
	store := extensions.NewFileExtensionStore(stateDir, true)
	defer func() { _ = store.Close() }()

	names := make([]string, 0, len(extCfg))
	for n := range extCfg {
		if nameFilter == "" || n == nameFilter {
			names = append(names, n)
		}
	}
	sort.Strings(names)

	admins := resolveRoomAdmins(cfg.Raw)
	out := make(map[string]any, len(names)+len(installed))
	for _, n := range names {
		rawCfg, _ := extCfg[n].(map[string]any)
		ext, err := extensions.CreateExtension(n, rawCfg, extensions.FactoryDeps{
			Agent:  cfg.Agent(),
			Admins: admins,
			Env:    env,
		})
		if err != nil {
			return nil, err
		}
		cp, _ := store.GetCheckpoint(ctx, n)
		paused, _ := store.IsPaused(ctx, n)
		dlq, _ := store.ListDeadLetters(ctx, n, 0)
		out[n] = secrets.RedactDeep(map[string]any{
			"type":         ext.Type(),
			"mode":         ext.Mode(),
			"enabled":      ext.Enabled(),
			"paused":       paused,
			"capabilities": ext.Capabilities(),
			"rooms":        ext.RoomFilters(),
			"markers":      ext.MarkerFilters(),
			"checkpoint":   cp,
			"dlq_count":    len(dlq),
		})
	}
	for _, rec := range installed {
		if nameFilter != "" && rec.Name != nameFilter {
			continue
		}
		if _, exists := out[rec.Name]; exists {
			continue
		}
		cp, _ := store.GetCheckpoint(ctx, rec.Name)
		paused, _ := store.IsPaused(ctx, rec.Name)
		dlq, _ := store.ListDeadLetters(ctx, rec.Name, 0)
		mode := rec.Mode
		if mode == "" {
			mode = rec.Manifest.DefaultMode
		}
		row := map[string]any{
			"type":              rec.Manifest.Type,
			"mode":              mode,
			"enabled":           rec.Enabled,
			"paused":            paused,
			"capabilities":      rec.Manifest.Capabilities,
			"rooms":             rec.Rooms,
			"markers":           rec.Markers,
			"checkpoint":        cp,
			"dlq_count":         len(dlq),
			"installed":         true,
			"version":           rec.Version,
			"repository":        rec.Repository,
			"release_tag":       rec.ReleaseTag,
			"storage":           storageBackend,
			"tarball_sha256":    rec.TarballSHA256,
			"entrypoint_sha256": rec.EntrypointSHA256,
			"install_dir":       extensions.PackageInstallDir(stateDir, rec.Name, rec.Version, rec.TarballSHA256),
			"data_dir":          extensions.PackageDataDir(stateDir, rec.Name),
		}
		if ss, ok := supStates[rec.Name]; ok {
			row["fsm_state"] = ss.FSMState
			row["supervisor_id"] = ss.SupervisorID
			row["driver"] = ss.Driver
			row["runtime"] = ss.Runtime
			row["pid"] = ss.PID
			row["started_at"] = ss.StartedAt
			row["restarts_total"] = ss.RestartsTotal
			row["consecutive_failures"] = ss.ConsecutiveFailures
			if ss.NextRetryAt != "" {
				row["next_retry_at"] = ss.NextRetryAt
			}
			if ss.LastError != "" {
				row["last_error"] = ss.LastError
			}
			if ss.Health != nil {
				row["health"] = ss.Health
			}
			if ss.LastSeq > 0 {
				row["last_seq"] = ss.LastSeq
			}
			if ss.DLQCount > len(dlq) {
				row["dlq_count"] = ss.DLQCount
			}
			if ss.Paused {
				row["paused"] = true
			}
		}
		out[rec.Name] = secrets.RedactDeep(row)
	}
	return out, nil
}

// StatusOptions selects the transport snapshot when optional inventories are
// collected separately by the caller.
type StatusOptions struct {
	TransportOnly bool
}

// BuildStatus produces the secret-scrubbed status shared by CLI and MCP.
func BuildStatus(ctx context.Context, bc *Context, options ...StatusOptions) (map[string]any, error) {
	transportOnly := len(options) > 0 && options[0].TransportOnly
	recMap := map[string]any{}
	pausedMap := map[string]state.PauseInfo{}
	pausedListOK := false
	openRooms := 0
	archRooms := 0
	activeCodec := ""

	var wg sync.WaitGroup
	if !transportOnly && bc.Sink != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			list, err := bc.Sink.List(ctx)
			if err != nil {
				recMap = map[string]any{"unavailable": true}
				return
			}
			counts := map[string]int{
				"pending": 0,
				"claimed": 0,
				"done":    0,
				"failed":  0,
			}
			for _, item := range list {
				stStr, _ := item["state"].(string)
				if stStr == "" {
					stStr, _ = item["status"].(string)
				}
				if _, tracked := counts[stStr]; tracked {
					counts[stStr]++
				}
			}
			recMap = map[string]any{
				"pending": counts["pending"],
				"claimed": counts["claimed"],
				"done":    counts["done"],
				"failed":  counts["failed"],
			}
		}()
	}
	if bc.State != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			raw, err := bc.State.PausedList(ctx)
			if err != nil {
				return
			}
			pausedListOK = true
			for k, v := range raw {
				pausedMap[k] = state.ParsePauseRecord(v)
			}
		}()
	}
	if !transportOnly && bc.Router != nil && bc.Router.Rooms != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rooms, err := bc.Router.Rooms.ListRooms(ctx, router.ListRoomsOptions{}); err == nil {
				for _, rm := range rooms {
					if stStr, _ := rm["state"].(string); stStr == "archived" {
						archRooms++
					} else {
						openRooms++
					}
				}
			}
		}()
	}
	if !transportOnly && bc.Protocol != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			activeCodec = bc.Protocol.ActiveWireCodec(ctx)
		}()
	}
	wg.Wait()

	allPause, pausedAll := pausedMap["ALL"]
	adInfo := make(map[string]any, len(bc.Adapters))
	for name, ad := range bc.Adapters {
		directInfo, directPaused := pausedMap[name]
		paused := directPaused || pausedAll
		if !paused && !pausedListOK && bc.State != nil {
			paused, _ = bc.State.IsPaused(ctx, name)
		}
		entry := map[string]any{
			"paused":       paused,
			"capabilities": ad.Capabilities(),
		}
		if paused {
			meta := directInfo
			if !directPaused && pausedAll {
				meta = allPause
				entry["paused_by_all"] = true
			} else if pausedAll {
				entry["paused_by_all"] = true
			}
			if meta.Reason != "" {
				entry["pause_reason"] = meta.Reason
			}
			if meta.PausedAt != "" {
				entry["paused_at"] = meta.PausedAt
			}
			if meta.PausedBy != "" {
				entry["paused_by"] = meta.PausedBy
			}
		}
		adInfo[name] = entry
	}
	regMode := "open (no agents registered: every sender allowed)"
	var agentNames []string
	if reg, _ := bc.Config.Raw["registry"].(map[string]any); reg != nil {
		if agMap, _ := reg["agents"].(map[string]any); len(agMap) > 0 {
			regMode = "closed (allowlist enforced)"
			for a := range agMap {
				agentNames = append(agentNames, a)
			}
			sort.Strings(agentNames)
		}
	}
	if agentNames == nil {
		agentNames = []string{}
	}

	info := map[string]any{
		"profile":        nullIfBlank(bc.Config.Profile),
		"agent":          bc.Agent,
		"version":        bc.Version,
		"wire_version":   version.WireVersion,
		"wire_versions":  slices.Clone(version.WireVersions),
		"wire_codec":     bc.Config.WireCodec(),
		"plain_language": bc.Config.PlainLanguagePolicy().ToMap(),
		"config_files":   bc.Config.Sources,
		"root":           bc.Config.Root(),
		"backbone":       BackboneSummary(bc.Config),
		"routes":         bc.Config.Routes(),
		"route_source":   "config",
		"paused":         pausedMap,
		"paused_all":     pausedAll,
		"adapters":       adInfo,
		"registry": map[string]any{
			"mode":   regMode,
			"agents": agentNames,
		},
	}
	if !transportOnly {
		info["extensions"], _ = ExtensionSummaryWithPool(ctx, bc.Config, filepath.Join(bc.Config.Root(), "state"), bc.Env, bc.Pool, "")
		info["records"] = recMap
		info["rooms"] = map[string]int{"open": openRooms, "archived": archRooms}
		info["service"] = ReadServiceDescriptor(bc.Config.Root())
	}
	if activeCodec != "" {
		info["active_wire_codec"] = activeCodec
	}
	if bc.Identity != nil {
		info["identity"] = identity.PublicIdentity(bc.Identity)
	}
	return secrets.RedactDeep(info).(map[string]any), nil
}

// ReadServiceDescriptor reads `<root>/service.json` written by `agent-bus service run`.
func ReadServiceDescriptor(root string) map[string]any {
	p := filepath.Join(root, "service.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return map[string]any{
			"installed": false,
			"running":   false,
			"path":      p,
		}
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]any{"installed": false, "running": false, "path": p}
	}
	m["path"] = p
	return secrets.RedactDeep(m).(map[string]any)
}

// ReadUpdateDescriptor reads `<userConfigDir>/update-state.json` + policy from config.
func ReadUpdateDescriptor(cfg *config.Config, env map[string]string) map[string]any {
	pol := cfg.UpdatePolicy()
	cfgPath := config.DefaultConfigPath(env, "")
	statePath := filepath.Join(filepath.Dir(cfgPath), "update-state.json")
	out := map[string]any{
		"version":            version.Version,
		"wire_version":       version.WireVersion,
		"channel":            pol.Channel,
		"policy":             pol.Policy,
		"check_interval_h":   pol.CheckIntervalHours,
		"repo":               pol.Repo,
		"state_path":         statePath,
		"update_available":   false,
		"staged_version":     nil,
		"last_checked_at":    nil,
	}
	if b, err := os.ReadFile(statePath); err == nil {
		var saved map[string]any
		if json.Unmarshal(b, &saved) == nil {
			for k, v := range saved {
				out[k] = v
			}
		}
	}
	return secrets.RedactDeep(out).(map[string]any)
}

func nullIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// EnsureStateDir guarantees `<root>/state` is available and mode 0700.
func EnsureStateDir(root string) state.Store {
	return state.NewFileState(filepath.Join(root, "state"))
}
