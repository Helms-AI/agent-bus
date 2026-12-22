package bus

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/config"
	"github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/router"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// DoctorOptions configures RunDoctor.
type DoctorOptions struct {
	CWD     string
	Env     map[string]string
	Profile string
	Scope   string
	Agent   string
	Offline bool
	Read    bool
	// InheritedAgent is an agent name from the shell that the selected profile
	// does not replace.
	InheritedAgent string
}

// DoctorCheck represents a single diagnostic line in DoctorReport.
type DoctorCheck struct {
	Level string `json:"level"` // ok | warn | fail
	ID    string `json:"id"`
	Text  string `json:"text"`
	Fix   string `json:"fix,omitempty"`
}

// DoctorReport summarizes read-only health and configuration checks.
type DoctorReport struct {
	Exit           int            `json:"exit"`
	OK             int            `json:"ok"`
	Warn           int            `json:"warn"`
	Fail           int            `json:"fail"`
	Version        string         `json:"version"`
	WireVersion    string         `json:"wire_version"`
	Checks         []DoctorCheck  `json:"checks"`
	Harnesses      []HarnessInfo  `json:"harnesses,omitempty"`
	StaleProcesses []StaleProcess `json:"stale_processes,omitempty"`
}

// RunDoctor executes read-only configuration, filesystem, adapter, and protocol checks.
func RunDoctor(ctx context.Context, opts DoctorOptions) *DoctorReport {
	rep := &DoctorReport{
		Version:     version.Version,
		WireVersion: version.WireVersion,
	}
	add := func(level, id, text, fix string) {
		c := DoctorCheck{
			Level: level,
			ID:    id,
			Text:  secrets.ScrubText(text),
			Fix:   secrets.ScrubText(fix),
		}
		rep.Checks = append(rep.Checks, c)
		switch level {
		case "ok":
			rep.OK++
		case "warn":
			rep.Warn++
		case "fail":
			rep.Fail++
		}
	}

	env := opts.Env
	if env == nil {
		env = envFromOS()
	}
	cfg, err := config.LoadConfig(config.LoadOptions{
		CWD:     opts.CWD,
		Env:     env,
		Profile: opts.Profile,
		Scope:   opts.Scope,
	})
	if err != nil {
		add("fail", "config.load", err.Error(), "fix the configuration JSON or set AGENT_BUS_CONFIG")
		rep.Exit = errors.CLIExitError
		return rep
	}
	add("ok", "config.load", fmt.Sprintf("loaded config (%d sources), root=%s", len(cfg.Sources), cfg.Root()), "")

	if len(cfg.ProjectIgnored) > 0 {
		add("warn", "config.project_ignored", fmt.Sprintf("%d untrusted key group(s) ignored from project file", len(cfg.ProjectIgnored)), "")
	}

	agent := opts.Agent
	if agent == "" {
		agent = cfg.Agent()
	}
	if agent == "" {
		add("warn", "identity.agent", "no default agent id configured", "run `agent-bus init` or set AGENT_BUS_AGENT")
	} else {
		add("ok", "identity.agent", "agent="+agent, "")
	}
	if opts.InheritedAgent != "" && opts.Agent == "" {
		add("warn", "identity.inherited_agent",
			fmt.Sprintf("the selected profile names no agent, so this session uses %s from its shell", opts.InheritedAgent),
			"set AGENT_BUS_AGENT in the profile's env block, or unset it in the shell")
	}

	// Verify state directory existence/permissions
	stateDir := filepath.Join(cfg.Root(), "state")
	if st, err := os.Stat(stateDir); err == nil {
		if !st.IsDir() {
			add("fail", "state.dir", stateDir+" is not a directory", "remove or rename "+stateDir)
		} else if (st.Mode().Perm() & 0o077) != 0 {
			add("warn", "state.perms", fmt.Sprintf("%s permissions %o allow group/world access", stateDir, st.Mode().Perm()), "chmod 700 "+stateDir)
		} else {
			add("ok", "state.dir", stateDir+" mode 0700", "")
		}
	} else {
		add("ok", "state.dir", stateDir+" (will be created on first use)", "")
	}

	// Check onboarding fallback state (read-only local descriptor).
	onboard := ReadOnboardingDescriptor(cfg.Root())
	if onboard != nil {
		if fb, _ := onboard["fallback_reason"].(string); strings.TrimSpace(fb) != "" {
			fb = strings.TrimSpace(fb)
			mode, _ := onboard["mode"].(string)
			text := fmt.Sprintf("onboarding recorded fallback reason: %s", fb)
			if mode == "local" || slices.Contains(cfg.Routes(), "local") {
				text = fmt.Sprintf("setup fell back to local mode: %s", fb)
			}
			add("warn", "onboarding.fallback", text, "repair with 'agent-bus setup --mode service' or configure external NATS via 'agent-bus setup --external-nats <url>'")
		}
	}

	// Check background service descriptor health (read-only local descriptor).
	svcPath := filepath.Join(cfg.Root(), "service.json")
	if fileExists(svcPath) {
		svcDesc := ReadServiceDescriptor(cfg.Root())
		lastErr, _ := svcDesc["last_error"].(string)
		lastErr = strings.TrimSpace(lastErr)
		running, _ := svcDesc["running"].(bool)
		healthy, _ := svcDesc["healthy"].(bool)
		pid, _ := intFromAny(svcDesc["pid"])
		setupMode, _ := onboard["mode"].(string)
		serviceMode, _ := svcDesc["mode"].(string)
		installed, _ := svcDesc["installed"].(bool)
		if setupMode == "external" && serviceMode == "embedded" && (running || installed) {
			add("warn", "service.mode", "external setup still has an embedded broker service in this profile",
				"review 'agent-bus service status' and 'agent-bus service logs' before stopping an unused service")
		}

		var issues []string
		if lastErr != "" {
			issues = append(issues, "last_error: "+lastErr)
		}
		if running && pid > 0 && !isPIDAliveFn(pid) {
			issues = append(issues, fmt.Sprintf("service.json reports running=true but pid %d is not alive (stale PID)", pid))
		}
		if running && !healthy {
			issues = append(issues, "service.json reports running=true but healthy=false")
		}
		if len(issues) > 0 {
			add("warn", "service.health", "background service unhealthy: "+strings.Join(issues, "; "), "inspect with 'agent-bus service status' and 'agent-bus service logs', or reset with 'agent-bus service uninstall'")
		}
	}

	// Open context cleanly in read-only mode
	// Pass only an explicitly requested agent. Open resolves the configured one
	// itself, so an operator session keeps the mailbox other commands use.
	probeAgent := opts.Agent
	if agent == "" {
		probeAgent = "doctor-probe"
	}
	bc, oErr := Open(ctx, OpenOptions{
		CWD:          opts.CWD,
		Env:          env,
		Profile:      opts.Profile,
		Scope:        opts.Scope,
		Agent:        probeAgent,
		Config:       cfg,
		SkipIdentity: agent == "" || opts.Offline,
		ReadOnly:     true,
		NeedProtocol: !opts.Offline,
		Offline:      opts.Offline,
	})
	if oErr != nil {
		add("fail", "bus.open", oErr.Error(), "check adapter/directory configuration")
		rep.Exit = errors.CLIExitError
		return rep
	}
	defer func() { _ = bc.Close() }()

	if !opts.Offline {
		activeRoutes := make(map[string]bool, len(cfg.Routes()))
		for _, r := range cfg.Routes() {
			activeRoutes[r] = true
		}
		adapterNames := make([]string, 0, len(bc.Adapters))
		for name := range bc.Adapters {
			adapterNames = append(adapterNames, name)
		}
		sort.Strings(adapterNames)
		for _, name := range adapterNames {
			ad := bc.Adapters[name]
			h, hErr := ad.Health(ctx)
			if hErr != nil || h["ok"] == false {
				msg := "health check failed"
				if hErr != nil {
					msg = hErr.Error()
				} else if d, ok := h["detail"].(string); ok && d != "" {
					msg = d
				} else if e, ok := h["error"].(string); ok && e != "" {
					msg = e
				}
				level, text, fix := diagnoseAdapterFailure(cfg, env, name, ad, msg, activeRoutes[name])
				add(level, "adapter."+name, text, fix)
			} else {
				add("ok", "adapter."+name, fmt.Sprintf("%s healthy (%s)", name, ad.Type()), "")
			}
		}
	} else {
		add("ok", "adapters.offline", fmt.Sprintf("%d adapter(s) configured (offline mode)", len(bc.Adapters)), "")
	}

	if bc.Protocol != nil {
		if _, pErr := bc.Protocol.Registry().Current(ctx); pErr != nil {
			add("fail", "protocol.current", pErr.Error(), "verify protocol keys and registry storage")
		} else {
			add("ok", "protocol.current", "active signed protocol verified", "")
		}
	}

	if opts.Read && !opts.Offline && bc.Router.Self != "" {
		rcv, rErr := bc.Router.Receive(ctx, router.ReceiveFilter{DryRun: true})
		if rErr != nil {
			add("fail", "inbox.read", rErr.Error(), "check inbox connectivity")
		} else {
			add("ok", "inbox.read", fmt.Sprintf("read-only inbox check succeeded (%d message(s))", len(rcv.Messages)), "")
		}
	}

	if !opts.Offline {
		harnesses := DetectInstalledHarnesses(env)
		if len(harnesses) > 0 {
			rep.Harnesses = harnesses
			for _, h := range harnesses {
				if !h.Installed {
					continue
				}
				if h.Configured {
					text := h.Name + " configured"
					if h.Details != "" {
						text = fmt.Sprintf("%s configured (%s)", h.Name, h.Details)
					}
					add("ok", "harness."+h.Name, text, "")
				} else {
					text := fmt.Sprintf("%s detected on this machine but agent-bus MCP/plugin is not configured", h.Name)
					add("warn", "harness."+h.Name, text, h.Fix)
				}
			}
		}

		if env["AGENT_BUS_DOCTOR_SKIP_PROCS"] != "1" {
			stale := DetectStaleProcesses(env, version.Version)
			if len(stale) > 0 {
				rep.StaleProcesses = stale
				parts := make([]string, 0, len(stale))
				fixes := make([]string, 0, len(stale))
				for _, sp := range stale {
					parts = append(parts, fmt.Sprintf("pid %d [%s]: %s", sp.PID, sp.Kind, sp.Summary))
					if sp.Fix != "" && !slices.Contains(fixes, sp.Fix) {
						fixes = append(fixes, sp.Fix)
					}
				}
				fixText := strings.Join(fixes, "; ")
				if len(fixes) > 2 {
					fixText = "terminate legacy Node agent-bus watchers and restart harness sessions running older MCP versions"
				}
				add("warn", "runtime.processes", fmt.Sprintf("found %d stale/legacy agent-bus process(es): %s", len(stale), strings.Join(parts, "; ")), fixText)
			}
		}
	}

	if rep.Fail > 0 {
		rep.Exit = errors.CLIExitError
	} else if rep.Warn > 0 {
		rep.Exit = errors.CLIExitPartial
	} else {
		rep.Exit = errors.CLIExitOK
	}
	return rep
}

// FormatReport renders human-readable `doctor` diagnostic output.
func FormatReport(r *DoctorReport) string {
	var lines []string
	for _, c := range r.Checks {
		line := fmt.Sprintf("[%s] %s: %s", strings.ToUpper(c.Level), c.ID, c.Text)
		if c.Fix != "" {
			line += " -> " + c.Fix
		}
		lines = append(lines, line)
	}
	lines = append(lines, fmt.Sprintf("summary: %d ok, %d warn, %d fail (exit %d)", r.OK, r.Warn, r.Fail, r.Exit))
	return strings.Join(lines, "\n")
}
