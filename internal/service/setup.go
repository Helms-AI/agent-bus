package service

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	kservice "github.com/kardianos/service"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// OnboardingRecord persists the user's completed first-run setup mode under `<root>/onboarding.json`.
type OnboardingRecord struct {
	Version        string `json:"version"`
	WireVersion    string `json:"wire_version"`
	Mode           string `json:"mode"` // service | local | external | slack | preserved
	Profile        string `json:"profile,omitempty"`
	ConfigPath     string `json:"config_path,omitempty"`
	NATSURL        string `json:"nats_url,omitempty"`
	FallbackReason string `json:"fallback_reason,omitempty"`
	CompletedAt    string `json:"completed_at"`
}

// SetupOptions configures the idempotent `agent-bus setup` workflow.
type SetupOptions struct {
	Service        Options
	Mode           string // auto | service | local | external
	NonInteractive bool
	PortExplicit   bool
	HealthTimeout  time.Duration
	PollInterval   time.Duration

	// Injectable hooks for deterministic testing without mutating host launchd/systemd/SCM.
	ServiceStatusFn  func(opts Options) (string, error)
	ServiceControlFn func(opts Options, action string) error
	StartDetachedFn  func(opts Options) (int, error)
	StopDetachedFn   func(root string) error
	ReadDescriptorFn func(root string) map[string]any
	VerifyBusFn      func(ctx context.Context, opts Options, mode string) (identity string, routes []string, err error)
	ProbePortFn      func(host string, port int) error
}

// SetupResult summarizes the outcome of `agent-bus setup`.
type SetupResult struct {
	OK             bool     `json:"ok"`
	Ready          bool     `json:"ready"`
	Connected      bool     `json:"connected"`
	Message        string   `json:"message"`
	Mode           string   `json:"mode"`
	FallbackReason string   `json:"fallback_reason,omitempty"`
	Version        string   `json:"version"`
	WireVersion    string   `json:"wire_version"`
	ConfigPath     string   `json:"config_path,omitempty"`
	OnboardingPath string   `json:"onboarding_path"`
	Root           string   `json:"root"`
	NATSURL        string   `json:"nats_url,omitempty"`
	Routes         []string       `json:"routes"`
	Identity       string         `json:"identity,omitempty"`
	Operator       map[string]any `json:"operator,omitempty"`
	ServiceHealthy bool           `json:"service_healthy"`
	Steps          []string       `json:"steps"`
}

// OnboardingPath returns the canonical onboarding marker path inside a bus state root.
func OnboardingPath(root string) string {
	return filepath.Join(root, "onboarding.json")
}

// ReadOnboarding loads `<root>/onboarding.json` if present and valid.
func ReadOnboarding(root string) *OnboardingRecord {
	if root == "" {
		return nil
	}
	raw, err := os.ReadFile(OnboardingPath(root))
	if err != nil {
		return nil
	}
	var rec OnboardingRecord
	if err := json.Unmarshal(raw, &rec); err != nil || rec.Mode == "" {
		return nil
	}
	return &rec
}

func targetUserConfigPath(opts Options) (string, error) {
	env := opts.Env
	if env == nil {
		env = map[string]string{}
	}
	userCfg := config.DefaultConfigPath(env, env["HOME"])
	if opts.Profile == "" {
		return userCfg, nil
	}
	if err := config.ValidateProfileName(opts.Profile); err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(userCfg), "profiles", opts.Profile+".json"), nil
}

// WriteLocalProfile atomically writes a trusted user config configured for zero-daemon local mode.
func WriteLocalProfile(opts Options) (string, error) {
	wireCodec, err := normalizeWireCodecOption(opts.WireCodec)
	if err != nil {
		return "", err
	}
	target, err := targetUserConfigPath(opts)
	if err != nil {
		return "", err
	}
	doc := map[string]any{}
	if raw, err := os.ReadFile(target); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}
	if _, ok := doc["agent"]; !ok && opts.Agent != "" {
		doc["agent"] = opts.Agent
	}
	doc["root"] = opts.Root
	doc["routes"] = []string{"local"}
	if wireCodec != "" {
		doc["wire_codec"] = wireCodec
	}
	ads, _ := doc["adapters"].(map[string]any)
	if ads == nil {
		ads = map[string]any{}
	}
	delete(ads, "nats")
	ads["local"] = map[string]any{"type": "local"}
	doc["adapters"] = ads
	delete(doc, "directory")
	doc["mailbox"] = map[string]any{"type": "filesystem"}
	if protoDoc, ok := doc["protocol"].(map[string]any); ok {
		for _, key := range []string{"store", "registry"} {
			if subDoc, ok := protoDoc[key].(map[string]any); ok {
				if tp, _ := subDoc["type"].(string); tp == "nats" {
					delete(protoDoc, key)
				}
			}
		}
		if len(protoDoc) == 0 {
			delete(doc, "protocol")
		} else {
			doc["protocol"] = protoDoc
		}
	}
	if _, err := backupConfigIfModified(target, doc); err != nil {
		return "", err
	}
	if err := writeJSONAtomic(target, doc, 0o600); err != nil {
		return "", err
	}
	return target, nil
}

func isLoopbackNATSURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return true
	}
	h := strings.ToLower(u.Hostname())
	return h == "" || h == "127.0.0.1" || h == "localhost" || h == "::1"
}

func defaultServiceStatus(opts Options) (string, error) {
	if isIsolatedHomeEnv(opts.Env) {
		return "not_installed", nil
	}
	svc, err := kservice.New(&serviceProgram{opts: opts}, serviceConfig(opts))
	if err != nil {
		return "unsupported", err
	}
	st, err := svc.Status()
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not installed") {
			return "not_installed", nil
		}
		return "unsupported", err
	}
	return kserviceStatusString(st), nil
}

func defaultServiceControl(opts Options, action string) error {
	if isIsolatedHomeEnv(opts.Env) {
		return buserr.New("unavailable", "OS service control skipped under isolated HOME")
	}
	svc, err := kservice.New(&serviceProgram{opts: opts}, serviceConfig(opts))
	if err != nil {
		return err
	}
	return kservice.Control(svc, action)
}

func startDetachedDaemon(opts Options) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	args := append([]string(nil), serviceConfig(opts).Arguments...)
	args = append(args, "--foreground")
	cmd := exec.Command(exe, args...)
	// service.Run writes directly to <root>/logs/service.log; leave stdio detached to avoid duplicate log lines.
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil
	if len(opts.Env) > 0 {
		envList := make([]string, 0, len(opts.Env))
		for k, v := range opts.Env {
			envList = append(envList, k+"="+v)
		}
		cmd.Env = envList
	}
	setDetachedSysProcAttr(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	return pid, nil
}

func stopDetachedService(root string) error {
	desc := bus.ReadServiceDescriptor(root)
	pid := descriptorPID(desc)
	if pid <= 0 || !isPIDAlive(pid) {
		return nil
	}
	if err := signalTerminatePID(pid); err != nil {
		return err
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !isPIDAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

func descriptorPID(desc map[string]any) int {
	if desc == nil {
		return 0
	}
	switch v := desc["pid"].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		n, _ := strconv.Atoi(v)
		return n
	default:
		return 0
	}
}

func defaultVerifyBus(ctx context.Context, opts Options, mode string) (string, []string, error) {
	b, err := bus.Open(ctx, bus.OpenOptions{
		CWD:     opts.CWD,
		Env:     opts.Env,
		Profile: opts.Profile,
		Agent:   opts.Agent,
		Offline: mode == "local",
	})
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = b.Close() }()

	id := ""
	if b.Identity != nil {
		id = b.Identity.Address
		if id == "" {
			id = b.Identity.Mailbox
		}
		if id == "" {
			id = b.Identity.Agent
		}
	}
	routes := b.Config.Routes()
	rep := bus.RunDoctor(ctx, bus.DoctorOptions{
		CWD:     opts.CWD,
		Env:     opts.Env,
		Profile: opts.Profile,
		Agent:   opts.Agent,
		Offline: mode == "local",
	})
	if rep != nil && rep.Fail > 0 {
		for _, c := range rep.Checks {
			if c.Level == "fail" {
				return id, routes, buserr.New("setup_doctor_failed", c.Text)
			}
		}
	}
	return id, routes, nil
}

func isDescriptorHealthy(desc map[string]any) bool {
	if desc == nil {
		return false
	}
	running, _ := desc["running"].(bool)
	healthy, _ := desc["healthy"].(bool)
	draining, _ := desc["draining"].(bool)
	return running && healthy && !draining
}

func waitForHealthyDescriptor(ctx context.Context, root string, timeout, interval time.Duration, readFn func(string) map[string]any) (map[string]any, bool) {
	deadline := time.Now().Add(timeout)
	for {
		desc := readFn(root)
		if isDescriptorHealthy(desc) {
			return desc, true
		}
		if time.Now().After(deadline) {
			return desc, false
		}
		select {
		case <-ctx.Done():
			return desc, false
		case <-time.After(interval):
		}
	}
}

// Setup runs the idempotent first-run / repair provisioning flow for Agent Bus.
// It logs human-readable progress lines to progressOut while building a structured SetupResult.
func Setup(ctx context.Context, opts SetupOptions, progressOut io.Writer) (*SetupResult, error) {
	if opts.Service.Env == nil {
		opts.Service.Env = map[string]string{}
	}
	if opts.HealthTimeout <= 0 {
		opts.HealthTimeout = 15 * time.Second
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 150 * time.Millisecond
	}
	if opts.ServiceStatusFn == nil {
		opts.ServiceStatusFn = defaultServiceStatus
	}
	if opts.ServiceControlFn == nil {
		opts.ServiceControlFn = defaultServiceControl
	}
	if opts.StartDetachedFn == nil {
		opts.StartDetachedFn = startDetachedDaemon
	}
	if opts.StopDetachedFn == nil {
		opts.StopDetachedFn = stopDetachedService
	}
	if opts.ReadDescriptorFn == nil {
		opts.ReadDescriptorFn = bus.ReadServiceDescriptor
	}
	if opts.VerifyBusFn == nil {
		opts.VerifyBusFn = defaultVerifyBus
	}
	if opts.ProbePortFn == nil {
		opts.ProbePortFn = probeTCPPort
	}

	var steps []string
	logStep := func(msg string) {
		steps = append(steps, msg)
		if progressOut != nil {
			_, _ = fmt.Fprintf(progressOut, "[agent-bus] %s\n", msg)
		}
	}

	explicitAgent := strings.TrimSpace(opts.Service.Agent)
	explicitHost := strings.TrimSpace(opts.Service.Host)
	portExplicit := opts.PortExplicit || opts.Service.Port > 0
	wireCodec, err := normalizeWireCodecOption(opts.Service.WireCodec)
	if err != nil {
		return nil, err
	}
	opts.Service.WireCodec = wireCodec
	cfg, err := resolveServicePaths(&opts.Service)
	if err != nil {
		return nil, err
	}
	// Preserve empty Agent unless explicitly requested so multi-harness sessions resolve their own identities.
	opts.Service.Agent = explicitAgent
	targetCfgPath, err := targetUserConfigPath(opts.Service)
	if err != nil {
		return nil, err
	}
	targetCfgExists := fileExists(targetCfgPath)
	existingOnboarding := ReadOnboarding(opts.Service.Root)

	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = "auto"
	}
	if opts.Service.ExternalNATS != "" && mode == "auto" {
		mode = "external"
	}
	switch mode {
	case "auto", "service", "local", "external":
	default:
		return nil, buserr.New("usage", "--mode must be one of auto, service, local, external")
	}

	effectiveMode := mode
	existingRoutes := cfg.Routes()
	hasNatsRoute, hasSlackRoute, nonLocalNonNatsRoutes := classifyConfigRoutes(cfg)
	existingExternalURL := ""
	existingLoopbackURL := ""
	var existingNatsAd map[string]any
	if natsAd := natsAdapterMap(cfg); natsAd != nil {
		existingNatsAd = natsAd
		cc := configToFirstServer(natsAd)
		if cc != "" {
			if !isLoopbackNATSURL(cc) {
				existingExternalURL = cc
			} else {
				existingLoopbackURL = cc
			}
		}
	}

	preferredPort := 0
	if mode == "auto" {
		if existingExternalURL != "" && (hasNatsRoute || len(nonLocalNonNatsRoutes) == 0) {
			effectiveMode = "external"
			opts.Service.ExternalNATS = existingExternalURL
			existingCC := natsutil.ClientConfigFromMap(existingNatsAd)
			if opts.Service.TokenEnv == "" && existingCC.TokenEnv != "" {
				opts.Service.TokenEnv = existingCC.TokenEnv
			}
			if opts.Service.UserEnv == "" && existingCC.UserEnv != "" {
				opts.Service.UserEnv = existingCC.UserEnv
			}
			if opts.Service.PasswordEnv == "" && existingCC.PasswordEnv != "" {
				opts.Service.PasswordEnv = existingCC.PasswordEnv
			}
			if opts.Service.CredsFile == "" && existingCC.CredsFile != "" {
				opts.Service.CredsFile = existingCC.CredsFile
			}
			if opts.Service.CAFile == "" && !opts.Service.NoTLS && existingCC.TLS != nil && existingCC.TLS.CAFile != "" &&
				!isManagedLocalCAFile(existingCC.TLS.CAFile, opts.Service.Root, opts.Service.TLSDir) {
				opts.Service.CAFile = existingCC.TLS.CAFile
			}
		} else if targetCfgExists && len(nonLocalNonNatsRoutes) > 0 && !hasNatsRoute {
			if hasSlackRoute {
				effectiveMode = "slack"
			} else {
				effectiveMode = "preserved"
			}
		} else if existingOnboarding != nil && existingOnboarding.Mode == "local" && len(existingRoutes) > 0 && existingRoutes[0] == "local" {
			effectiveMode = "local"
		} else {
			effectiveMode = "service"
			if targetCfgExists && hasNatsRoute && existingLoopbackURL != "" {
				if u, uErr := url.Parse(existingLoopbackURL); uErr == nil {
					if !portExplicit {
						if p, pErr := strconv.Atoi(u.Port()); pErr == nil && p > 0 {
							preferredPort = p
						}
					}
					if explicitHost == "" && u.Hostname() != "" && isLoopbackNATSURL(existingLoopbackURL) {
						opts.Service.Host = u.Hostname()
					}
					existingCC := natsutil.ClientConfigFromMap(existingNatsAd)
					if !opts.Service.NoTLS && opts.Service.CAFile == "" && strings.EqualFold(u.Scheme, "nats") && (existingCC.TLS == nil || existingCC.TLS.CAFile == "") {
						opts.Service.NoTLS = true
					}
				}
			}
		}
	} else if effectiveMode == "service" && !portExplicit && targetCfgExists && hasNatsRoute && existingLoopbackURL != "" {
		if p := parseURLPort(existingLoopbackURL); p > 0 {
			preferredPort = p
		}
	}

	var (
		configPath     string
		natsURL        string
		fallbackReason string
		serviceHealthy bool
	)

	if effectiveMode == "slack" || effectiveMode == "preserved" {
		configPath = targetCfgPath
		logStep(fmt.Sprintf("Preserving existing configured routes (%v) in %s; pass --mode service or --external-nats to switch.", existingRoutes, targetCfgPath))
	}

	if effectiveMode == "service" {
		opts.Service.WriteProfile = true
		desc := opts.ReadDescriptorFn(opts.Service.Root)
		descMode, _ := desc["mode"].(string)
		descURL, _ := desc["nats_url"].(string)
		descPort := parseURLPort(descURL)
		alreadyHealthy := isDescriptorHealthy(desc) &&
			(descMode == "" || descMode == "embedded") &&
			(descriptorPID(desc) <= 0 || isPIDAlive(descriptorPID(desc))) &&
			(!portExplicit || descPort == 0 || descPort == opts.Service.Port)

		caFile := ""
		if alreadyHealthy {
			serviceHealthy = true
			if descURL != "" {
				natsURL = descURL
			}
			if strings.HasPrefix(strings.ToLower(natsURL), "nats://") {
				opts.Service.NoTLS = true
			} else if c, ok := desc["tls_ca_file"].(string); ok && strings.TrimSpace(c) != "" {
				caFile = strings.TrimSpace(c)
			}
			if !opts.Service.NoTLS && caFile == "" {
				bundle, certErr := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{
					Dir:   opts.Service.TLSDir,
					Hosts: collectSANHosts(opts.Service),
				})
				if certErr == nil {
					caFile = bundle.CAFile
				}
			}
			if natsURL == "" {
				p := opts.Service.Port
				if p <= 0 {
					p = 4222
				}
				natsURL = formatEmbeddedNATSURL(opts.Service.Host, p, !opts.Service.NoTLS)
			}
			logStep(fmt.Sprintf("Local embedded NATS service is already running and healthy (%s).", natsURL))
		} else {
			chosenPort, conflictedPort, portErr := selectEmbeddedPort(opts.Service.Host, opts.Service.Port, portExplicit, preferredPort, opts.ProbePortFn)
			if portErr != nil {
				if !portExplicit && mode == "auto" {
					fallbackReason = portErr.Error()
					logStep(fmt.Sprintf("%s; falling back to zero-daemon local mode.", fallbackReason))
					effectiveMode = "local"
				} else {
					return nil, portErr
				}
			} else {
				if conflictedPort > 0 {
					opts.Service.Port = chosenPort
					logStep(fmt.Sprintf("Port %s is already in use by another process; using non-conflicting port %s for embedded NATS.",
						net.JoinHostPort(opts.Service.Host, strconv.Itoa(conflictedPort)),
						net.JoinHostPort(opts.Service.Host, strconv.Itoa(chosenPort))))
				} else if chosenPort != 4222 {
					opts.Service.Port = chosenPort
				}

				if !opts.Service.NoTLS {
					logStep("Generating/verifying pure-Go TLS CA and server certificates...")
					bundle, certErr := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{
						Dir:   opts.Service.TLSDir,
						Hosts: collectSANHosts(opts.Service),
					})
					if certErr != nil {
						if mode == "auto" {
							fallbackReason = fmt.Sprintf("TLS provisioning failed: %v", certErr)
							logStep(fmt.Sprintf("%s; falling back to zero-daemon local mode.", fallbackReason))
							effectiveMode = "local"
						} else {
							return nil, certErr
						}
					} else {
						caFile = bundle.CAFile
					}
				}
			}

			if effectiveMode == "service" {
				natsURL = formatEmbeddedNATSURL(opts.Service.Host, chosenPort, !opts.Service.NoTLS)
				installedByUs := false
				osState, statusErr := opts.ServiceStatusFn(opts.Service)
				svcErr := statusErr
				if svcErr == nil {
					if osState != "not_installed" && (conflictedPort > 0 || portExplicit) {
						if osState == "running" {
							_ = opts.ServiceControlFn(opts.Service, "stop")
						}
						logStep(fmt.Sprintf("Reinstalling OS user service for embedded NATS on %s...", net.JoinHostPort(opts.Service.Host, strconv.Itoa(chosenPort))))
						svcErr = opts.ServiceControlFn(opts.Service, "uninstall")
						if svcErr == nil {
							svcErr = opts.ServiceControlFn(opts.Service, "install")
							if svcErr == nil {
								installedByUs = true
							}
						}
						if svcErr == nil {
							logStep("Starting Agent Bus background service...")
							svcErr = opts.ServiceControlFn(opts.Service, "start")
						}
					} else {
						if osState == "not_installed" {
							logStep("Installing OS user service for embedded NATS JetStream + Authority...")
							svcErr = opts.ServiceControlFn(opts.Service, "install")
							if svcErr == nil {
								installedByUs = true
							}
						}
						if svcErr == nil && osState != "running" {
							logStep("Starting Agent Bus background service...")
							svcErr = opts.ServiceControlFn(opts.Service, "start")
						} else if svcErr == nil && osState == "running" {
							logStep("Restarting unhealthy Agent Bus background service...")
							svcErr = opts.ServiceControlFn(opts.Service, "restart")
						}
					}
				}
				startedVia := "os_service"
				if svcErr != nil {
					logStep(fmt.Sprintf("OS service manager unavailable (%v); starting detached local embedded NATS service...", svcErr))
					pid, detErr := opts.StartDetachedFn(opts.Service)
					if detErr != nil {
						cleanupFailedEmbeddedService(opts, installedByUs, logStep)
						if mode == "auto" {
							fallbackReason = fmt.Sprintf("embedded NATS daemon unavailable (%v)", detErr)
							logStep(fmt.Sprintf("%s; falling back to zero-daemon local mode.", fallbackReason))
							effectiveMode = "local"
						} else {
							return nil, buserr.Wrap("service_setup_failed", "failed to start Agent Bus local NATS service", detErr)
						}
					} else {
						startedVia = fmt.Sprintf("detached_pid_%d", pid)
						svcErr = nil
					}
				}
				if effectiveMode == "service" && svcErr == nil {
					logStep("Waiting for embedded NATS service health check...")
					readyDesc, ok := waitForHealthyDescriptor(ctx, opts.Service.Root, opts.HealthTimeout, opts.PollInterval, opts.ReadDescriptorFn)
					if ok {
						serviceHealthy = true
						if u, hasU := readyDesc["nats_url"].(string); hasU && u != "" {
							natsURL = u
						}
						if c, hasC := readyDesc["tls_ca_file"].(string); hasC && c != "" && caFile == "" {
							caFile = c
						}
						logStep(fmt.Sprintf("Local embedded NATS service is healthy (%s, %s).", natsURL, startedVia))
					} else {
						cleanupFailedEmbeddedService(opts, installedByUs, logStep)
						detail := strOrNone(readyDesc["last_error"])
						if mode == "auto" {
							if detail != "none" {
								fallbackReason = fmt.Sprintf("embedded NATS service failed to become healthy: %s", detail)
							} else {
								fallbackReason = "embedded NATS service did not become healthy before timeout"
							}
							logStep(fmt.Sprintf("%s; falling back to zero-daemon local mode.", fallbackReason))
							effectiveMode = "local"
						} else {
							if detail != "none" {
								return nil, buserr.New("service_unhealthy", fmt.Sprintf("Agent Bus service did not report healthy before timeout: %s", detail))
							}
							return nil, buserr.New("service_unhealthy", "Agent Bus service did not report healthy before timeout")
						}
					}
				}
			}
		}

		// Write trusted profile ONLY after embedded NATS is confirmed healthy so failed starts never clobber existing config.
		if effectiveMode == "service" && serviceHealthy {
			logStep(fmt.Sprintf("Writing trusted profile (%s -> %s)...", targetCfgPath, natsURL))
			writtenPath, wpErr := WriteTrustedProfile(opts.Service, natsURL, caFile)
			if wpErr != nil {
				return nil, wpErr
			}
			configPath = writtenPath
		}
	}

	if effectiveMode == "local" {
		stopLocalEmbeddedService(opts, logStep)
		if err := os.MkdirAll(opts.Service.Root, 0o700); err != nil {
			return nil, err
		}
		writtenPath, err := WriteLocalProfile(opts.Service)
		if err != nil {
			return nil, err
		}
		configPath = writtenPath
		natsURL = ""
		serviceHealthy = false
		logStep(fmt.Sprintf("Configured zero-daemon local filesystem mode (%s).", configPath))
	}

	if effectiveMode == "external" {
		ext := strings.TrimSpace(opts.Service.ExternalNATS)
		if ext == "" {
			ext = existingExternalURL
		}
		if ext == "" {
			return nil, buserr.New("usage", "--external-nats <url> is required when --mode external")
		}
		stopLocalEmbeddedService(opts, logStep)
		first := strings.TrimSpace(strings.Split(ext, ",")[0])
		natsURL = first
		caFile := strings.TrimSpace(opts.Service.CAFile)
		if caFile == "" {
			caFile = strings.TrimSpace(opts.Service.Env["AGENT_BUS_CA_FILE"])
		}
		writtenPath, err := WriteTrustedProfile(opts.Service, first, caFile)
		if err != nil {
			return nil, err
		}
		configPath = writtenPath
		logStep(fmt.Sprintf("Configured external NATS broker (%s -> %s).", configPath, first))
	}

	logStep("Verifying bus connectivity and agent identity...")
	ident, routes, verifyErr := opts.VerifyBusFn(ctx, opts.Service, effectiveMode)
	if verifyErr != nil {
		return nil, buserr.Wrap("setup_verify_failed", "bus connectivity verification failed: "+verifyErr.Error(), verifyErr)
	}

	rec := OnboardingRecord{
		Version:        version.Version,
		WireVersion:    version.WireVersion,
		Mode:           effectiveMode,
		Profile:        opts.Service.Profile,
		ConfigPath:     configPath,
		NATSURL:        natsURL,
		FallbackReason: fallbackReason,
		CompletedAt:    time.Now().UTC().Format(time.RFC3339),
	}
	onboardPath := OnboardingPath(opts.Service.Root)
	if err := writeJSONAtomic(onboardPath, rec, 0o600); err != nil {
		return nil, err
	}
	if _, spiErr := bus.RegisterDefaultSPIProviders(opts.Service.Env, "", nil, ""); spiErr == nil {
		// Best-effort registration; guarded against test environments without HARNESS_SPI_HOME.
	}

	summary := fmt.Sprintf("agent-bus is ready and connected (v%s, mode=%s", version.Version, effectiveMode)
	if natsURL != "" {
		summary += fmt.Sprintf(", nats=%s", natsURL)
	} else if len(routes) > 0 {
		summary += fmt.Sprintf(", routes=%s", strings.Join(routes, ","))
	}
	if ident != "" {
		summary += fmt.Sprintf(", identity=%s", ident)
	}
	summary += ")"
	logStep(summary)

	return &SetupResult{
		OK:             true,
		Ready:          true,
		Connected:      true,
		Message:        "agent-bus is ready and connected",
		Mode:           effectiveMode,
		FallbackReason: fallbackReason,
		Version:        version.Version,
		WireVersion:    version.WireVersion,
		ConfigPath:     configPath,
		OnboardingPath: onboardPath,
		Root:           opts.Service.Root,
		NATSURL:        natsURL,
		Routes:         routes,
		Identity:       ident,
		ServiceHealthy: serviceHealthy,
		Steps:          steps,
	}, nil
}

func configToFirstServer(natsAd map[string]any) string {
	if s, ok := natsAd["server"].(string); ok && strings.TrimSpace(s) != "" {
		return strings.TrimSpace(s)
	}
	switch v := natsAd["servers"].(type) {
	case []string:
		if len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func fileExists(path string) bool {
	if strings.TrimSpace(path) == "" {
		return false
	}
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func parseURLPort(raw string) int {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(u.Port())
	if err != nil || p <= 0 {
		return 0
	}
	return p
}

func formatEmbeddedNATSURL(host string, port int, useTLS bool) string {
	dh := dialableHost(host)
	if strings.Contains(dh, ":") && !strings.HasPrefix(dh, "[") {
		dh = "[" + dh + "]"
	}
	scheme := "tls"
	if !useTLS {
		scheme = "nats"
	}
	return fmt.Sprintf("%s://%s:%d", scheme, dh, port)
}

func classifyConfigRoutes(cfg *config.Config) (hasNats bool, hasSlack bool, nonLocalNonNats []string) {
	if cfg == nil {
		return false, false, nil
	}
	adapters, _ := cfg.Raw["adapters"].(map[string]any)
	for _, r := range cfg.Routes() {
		name := strings.ToLower(strings.TrimSpace(r))
		if name == "" {
			continue
		}
		adType := name
		if adapters != nil {
			if m, ok := adapters[r].(map[string]any); ok && m != nil {
				if tp, ok := m["type"].(string); ok && strings.TrimSpace(tp) != "" {
					adType = strings.ToLower(strings.TrimSpace(tp))
				}
			}
		}
		switch adType {
		case "nats":
			hasNats = true
		case "local":
			// built-in filesystem route
		default:
			nonLocalNonNats = append(nonLocalNonNats, r)
			if adType == "slack" || name == "slack" {
				hasSlack = true
			}
		}
	}
	return hasNats, hasSlack, nonLocalNonNats
}

func selectEmbeddedPort(host string, requestedPort int, portExplicit bool, preferredPort int, probeFn func(string, int) error) (chosenPort int, conflictedPort int, err error) {
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	if probeFn == nil {
		probeFn = probeTCPPort
	}
	if portExplicit {
		if requestedPort <= 0 {
			requestedPort = 4222
		}
		if probeErr := probeFn(host, requestedPort); probeErr != nil {
			suggested := 14222
			if requestedPort == suggested {
				suggested = 14223
			}
			for cand := 14222; cand <= 14242; cand++ {
				if cand == requestedPort {
					continue
				}
				if probeFn(host, cand) == nil {
					suggested = cand
					break
				}
			}
			return 0, requestedPort, buserr.New("port_in_use",
				fmt.Sprintf("cannot bind embedded NATS on %s: address already in use (another process is listening on this port). Re-run with --port %d or --external-nats <url>",
					net.JoinHostPort(host, strconv.Itoa(requestedPort)), suggested))
		}
		return requestedPort, 0, nil
	}

	candidates := make([]int, 0, 23)
	seen := map[int]bool{}
	addCand := func(p int) {
		if p > 0 && !seen[p] {
			seen[p] = true
			candidates = append(candidates, p)
		}
	}
	if preferredPort > 0 {
		addCand(preferredPort)
	}
	addCand(4222)
	for p := 14222; p <= 14242; p++ {
		addCand(p)
	}

	firstCand := candidates[0]
	for _, cand := range candidates {
		if probeFn(host, cand) == nil {
			if cand != firstCand {
				return cand, firstCand, nil
			}
			return cand, 0, nil
		}
	}
	return 0, firstCand, buserr.New("port_in_use",
		fmt.Sprintf("cannot bind embedded NATS on %s or fallback ports 14222-14242: all candidate ports are in use. Re-run with --port <free-port> or --external-nats <url>",
			net.JoinHostPort(host, strconv.Itoa(firstCand))))
}

func stopLocalEmbeddedService(opts SetupOptions, logStep func(string)) {
	desc := opts.ReadDescriptorFn(opts.Service.Root)
	descRunning := false
	descMode := ""
	descPID := 0
	if desc != nil {
		descRunning, _ = desc["running"].(bool)
		descMode, _ = desc["mode"].(string)
		descPID = descriptorPID(desc)
	}
	if descMode != "" && descMode != "embedded" {
		return
	}

	osState, stErr := opts.ServiceStatusFn(opts.Service)
	osRunning := stErr == nil && osState == "running"
	pidAlive := descPID > 0 && isPIDAlive(descPID)

	if !descRunning && !osRunning && !pidAlive {
		return
	}

	logStep("Stopping running local embedded NATS service...")
	osStopped := false
	if osRunning {
		if err := opts.ServiceControlFn(opts.Service, "stop"); err == nil {
			osStopped = true
		}
	}
	still := opts.ReadDescriptorFn(opts.Service.Root)
	stillRunning, _ := still["running"].(bool)
	stillPID := descriptorPID(still)
	if (!osStopped && (descRunning || pidAlive)) || stillRunning || (stillPID > 0 && isPIDAlive(stillPID)) {
		_ = opts.StopDetachedFn(opts.Service.Root)
	}
}

func cleanupFailedEmbeddedService(opts SetupOptions, installedByUs bool, logStep func(string)) {
	desc := opts.ReadDescriptorFn(opts.Service.Root)
	osState, stErr := opts.ServiceStatusFn(opts.Service)
	if stErr == nil && (osState == "running" || osState == "stopped") {
		if osState == "running" {
			logStep("Stopping unhealthy local embedded NATS OS service...")
			_ = opts.ServiceControlFn(opts.Service, "stop")
		}
		if installedByUs || !isDescriptorHealthy(desc) {
			logStep("Uninstalling failed local embedded NATS OS service so it does not crash-loop...")
			_ = opts.ServiceControlFn(opts.Service, "uninstall")
		}
	}
	still := opts.ReadDescriptorFn(opts.Service.Root)
	stillRunning, _ := still["running"].(bool)
	stillPID := descriptorPID(still)
	if stillRunning || (stillPID > 0 && isPIDAlive(stillPID)) {
		_ = opts.StopDetachedFn(opts.Service.Root)
	}
}

var mcpSetupOptionsHook func(*SetupOptions)

// MCPSetup runs non-interactive idempotent Agent Bus provisioning for MCP tool handlers.
func MCPSetup(ctx context.Context, cwd string, env map[string]string, args map[string]any) (any, error) {
	mode, err := mcpArgString(args, "mode")
	if err != nil {
		return nil, err
	}
	extNATS, err := mcpArgString(args, "external_nats")
	if err != nil {
		return nil, err
	}
	caFile, err := mcpArgString(args, "ca_file")
	if err != nil {
		return nil, err
	}
	tokenEnv, err := mcpArgString(args, "token_env")
	if err != nil {
		return nil, err
	}
	userEnv, err := mcpArgString(args, "user_env")
	if err != nil {
		return nil, err
	}
	passwordEnv, err := mcpArgString(args, "password_env")
	if err != nil {
		return nil, err
	}
	credsFile, err := mcpArgString(args, "creds_file")
	if err != nil {
		return nil, err
	}
	profile, err := mcpArgString(args, "profile")
	if err != nil {
		return nil, err
	}
	root, err := mcpArgString(args, "root")
	if err != nil {
		return nil, err
	}
	host, err := mcpArgString(args, "host")
	if err != nil {
		return nil, err
	}
	port, hasPort, err := mcpArgInt(args, "port")
	if err != nil {
		return nil, err
	}
	if hasPort && (port < 0 || port > 65535) {
		return nil, buserr.New("usage", "port must be between 0 and 65535")
	}
	namespace, err := mcpArgString(args, "namespace")
	if err != nil {
		return nil, err
	}
	noTLS, err := mcpArgBool(args, "no_tls")
	if err != nil {
		return nil, err
	}
	agent, err := mcpArgString(args, "agent")
	if err != nil {
		return nil, err
	}
	wireCodec, err := mcpArgString(args, "wire_codec")
	if err != nil {
		return nil, err
	}

	setupOpts := SetupOptions{
		Service: Options{
			CWD:          cwd,
			Env:          copyEnv(env),
			Profile:      profile,
			Root:         root,
			ExternalNATS: extNATS,
			Host:         host,
			Port:         port,
			Namespace:    namespace,
			CAFile:       caFile,
			TokenEnv:     tokenEnv,
			UserEnv:      userEnv,
			PasswordEnv:  passwordEnv,
			CredsFile:    credsFile,
			NoTLS:        noTLS,
			Agent:        agent,
			WireCodec:    wireCodec,
		},
		Mode:           mode,
		NonInteractive: true,
		PortExplicit:   hasPort && port > 0,
	}
	if mcpSetupOptionsHook != nil {
		mcpSetupOptionsHook(&setupOpts)
	}
	return Setup(ctx, setupOpts, io.Discard)
}

// SetupCLIHandler handles `agent-bus setup [--mode auto|service|local|external] ...`.
func SetupCLIHandler(ctx context.Context, rt *cli.Runtime, args []string, flags cli.ParsedFlags) (int, error) {
	port := 0
	portExplicit := false
	if flags.Has("port") {
		p, err := flags.PositiveInt("port")
		if err != nil {
			return cli.ExitUsage, err
		}
		port = p
		portExplicit = true
	}
	runEnv := map[string]string{}
	for k, v := range rt.Env {
		runEnv[k] = v
	}
	if cfg := flags.Str("config"); cfg != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfg
	}

	mode := flags.Str("mode")
	if mode == "" && len(args) > 0 {
		mode = args[0]
	}

	progressOut := rt.Stdout
	if flags.Bool("json") {
		progressOut = rt.Stderr
	}

	// Optional explicit or interactive human operator identity setup (pre-filled from git, email opt-in only).
	configuredOp, opErr := configureOperatorDuringSetup(rt, runEnv, flags, progressOut)
	if opErr != nil {
		return buserr.Classify(opErr).CLIExit, opErr
	}

	res, err := Setup(ctx, SetupOptions{
		Service: Options{
			CWD:          rt.CWD,
			Env:          runEnv,
			Profile:      flags.Str("profile"),
			Root:         flags.Str("root"),
			ExternalNATS: flags.Str("external-nats"),
			Host:         flags.Str("host"),
			Port:         port,
			Namespace:    flags.Str("namespace"),
			TLSDir:       flags.Str("tls-dir"),
			CAFile:       flags.Str("ca-file"),
			TokenEnv:     flags.Str("token-env"),
			UserEnv:      flags.Str("user-env"),
			PasswordEnv:  flags.Str("password-env"),
			CredsFile:    flags.Str("creds-file"),
			NoTLS:        flags.Bool("no-tls"),
			Agent:        flags.Str("agent"),
			WireCodec:    flags.Str("wire-codec"),
		},
		Mode:           mode,
		NonInteractive: flags.Bool("non-interactive"),
		PortExplicit:   portExplicit,
	}, progressOut)
	if err != nil {
		return buserr.Classify(err).CLIExit, err
	}
	if configuredOp != nil {
		res.Operator = identity.OperatorToMap(configuredOp)
	}

	if flags.Bool("json") {
		raw, _ := json.MarshalIndent(res, "", "  ")
		_, _ = fmt.Fprintln(rt.Stdout, string(raw))
	}
	return cli.ExitOK, nil
}

func configureOperatorDuringSetup(rt *cli.Runtime, runEnv map[string]string, flags cli.ParsedFlags, progressOut io.Writer) (*identity.OperatorInfo, error) {
	profile := flags.Str("profile")
	hasExplicit := flags.Has("operator-name") || flags.Has("operator-handle") || flags.Has("operator-email") || flags.Bool("operator-from-git")

	// Check existing trusted config so re-running setup does not re-prompt unless explicitly requested.
	var existingOp *identity.OperatorInfo
	if cfg, err := config.LoadConfig(config.LoadOptions{CWD: rt.CWD, Env: runEnv, Profile: profile}); err == nil && cfg != nil {
		if op, oErr := identity.OperatorFromMap(cfg.OperatorMap()); oErr == nil && op != nil {
			existingOp = op
		}
	}

	if !hasExplicit {
		if flags.Bool("non-interactive") || flags.Bool("json") || existingOp != nil || !isInteractiveStdin(rt.Stdin) {
			return existingOp, nil
		}
		// Interactive first-time setup: pre-fill any inferred git defaults and require validated values.
		gitDefs := identity.InferOperatorFromGit(rt.CWD, runEnv)
		reader := bufio.NewReader(rt.Stdin)
		readLine := func(prompt, defVal string) (string, error) {
			if defVal != "" {
				_, _ = fmt.Fprintf(progressOut, "%s [%s]: ", prompt, defVal)
			} else {
				_, _ = fmt.Fprintf(progressOut, "%s: ", prompt)
			}
			line, err := reader.ReadString('\n')
			if err != nil && err != io.EOF {
				return "", err
			}
			val := strings.TrimSpace(line)
			if val == "" {
				return defVal, nil
			}
			return val, nil
		}

		name, err := readLine("Operator display name", gitDefs.Name)
		if err != nil {
			return nil, err
		}
		suggestedHandle := identity.DeriveOperatorHandle(name, gitDefs.Email)
		if suggestedHandle == "" {
			suggestedHandle = gitDefs.Handle
		}
		handle, err := readLine("Operator handle", suggestedHandle)
		if err != nil {
			return nil, err
		}
		email := ""
		if gitDefs.HasGitEmail {
			ans, err := readLine(fmt.Sprintf("Share your git email (%s) with peers on the bus? [y/N]", gitDefs.Email), "n")
			if err != nil {
				return nil, err
			}
			low := strings.ToLower(strings.TrimSpace(ans))
			if low == "y" || low == "yes" {
				email = gitDefs.Email
			}
		}
		src := "explicit"
		if gitDefs.HasGitName && name == gitDefs.Name && handle == suggestedHandle {
			src = "git"
		}
		op, err := identity.ValidateOperator(&identity.OperatorInfo{
			Handle: handle,
			Name:   name,
			Email:  email,
			Source: src,
		})
		if err != nil {
			return nil, err
		}
		if _, err := config.SaveUserOperator(runEnv, profile, identity.OperatorToMap(op)); err != nil {
			return nil, err
		}
		return op, nil
	}

	gitDefs := identity.InferOperatorFromGit(rt.CWD, runEnv)
	name := strings.TrimSpace(flags.Str("operator-name"))
	handle := strings.TrimSpace(flags.Str("operator-handle"))
	email := strings.TrimSpace(flags.Str("operator-email"))
	source := "explicit"
	if flags.Bool("operator-from-git") {
		if name == "" {
			name = gitDefs.Name
		}
		if handle == "" {
			handle = identity.DeriveOperatorHandle(name, gitDefs.Email)
		}
		if flags.Bool("share-email") && email == "" {
			email = gitDefs.Email
		}
		source = "git"
	} else {
		if handle == "" && name != "" {
			handle = identity.DeriveOperatorHandle(name, email)
		}
		if flags.Bool("share-email") && email == "" && gitDefs.HasGitEmail {
			email = gitDefs.Email
		}
	}
	op, err := identity.ValidateOperator(&identity.OperatorInfo{
		Handle: handle,
		Name:   name,
		Email:  email,
		Source: source,
	})
	if err != nil {
		return nil, err
	}
	if _, err := config.SaveUserOperator(runEnv, profile, identity.OperatorToMap(op)); err != nil {
		return nil, err
	}
	return op, nil
}

func isInteractiveStdin(r io.Reader) bool {
	if r == nil {
		return false
	}
	f, ok := r.(*os.File)
	if !ok {
		// Non-file io.Reader (e.g. strings.Reader in unit tests) is treated as explicit interactive input.
		return true
	}
	if f.Name() == os.DevNull {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	if (info.Mode() & os.ModeCharDevice) == 0 {
		return false
	}
	if dn, err := os.Stat(os.DevNull); err == nil && os.SameFile(info, dn) {
		return false
	}
	return true
}
