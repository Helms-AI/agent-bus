// Package service manages the OS-agnostic Agent Bus daemon lifecycle
// (macOS launchd, Linux systemd --user, Windows SCM, and container foreground PID 1),
// embedding NATS JetStream with pure-Go TLS, auto-provisioning streams/buckets,
// running the Messaging Authority + ExtensionHost, and performing graceful barrier drains.
package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	kservice "github.com/kardianos/service"
	natsserver "github.com/nats-io/nats-server/v2/server"

	"github.com/Helms-AI/agent-bus/internal/authority"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/events"
	"github.com/Helms-AI/agent-bus/internal/extensions"
	"github.com/Helms-AI/agent-bus/internal/identity"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/protocol"
	"github.com/Helms-AI/agent-bus/internal/roomarchive"
	"github.com/Helms-AI/agent-bus/internal/secrets"
	"github.com/Helms-AI/agent-bus/internal/spi"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
	"github.com/Helms-AI/agent-bus/internal/version"
)

// Options configures the Agent Bus background service runner and lifecycle commands.
type Options struct {
	CWD          string
	Env          map[string]string
	Profile      string
	Root         string
	ExternalNATS string
	Host         string
	Port         int // 0 => default 4222, <0 => ephemeral free port
	Namespace    string
	TLSDir       string
	CAFile       string
	TokenEnv     string
	UserEnv      string
	PasswordEnv  string
	CredsFile    string
	NoTLS        bool
	Agent        string
	WireCodec    string
	WriteProfile bool
	Foreground   bool
	DrainTimeout time.Duration
	OnReady      func(desc map[string]any)
}

// Descriptor describes live service health persisted atomically at `<root>/service.json`.
type Descriptor struct {
	Installed     bool     `json:"installed"`
	Running       bool     `json:"running"`
	Healthy       bool     `json:"healthy"`
	Draining      bool     `json:"draining"`
	Mode          string   `json:"mode"` // embedded | external
	PID           int      `json:"pid"`
	Version       string   `json:"version"`
	WireVersion   string   `json:"wire_version"`
	WireVersions  []string `json:"wire_versions,omitempty"`
	WireCodec     string   `json:"wire_codec,omitempty"`
	Namespace     string   `json:"namespace"`
	NATSURL       string   `json:"nats_url"`
	ExternalNATS  string   `json:"external_nats,omitempty"`
	TLS           bool     `json:"tls"`
	TLSCAFile     string   `json:"tls_ca_file,omitempty"`
	CAFingerprint string   `json:"ca_fingerprint,omitempty"`
	Profile       string   `json:"profile,omitempty"`
	ProfilePath   string   `json:"profile_path,omitempty"`
	LogFile       string   `json:"log_file"`
	EventStream   string   `json:"event_stream,omitempty"`
	NonceStream   string   `json:"nonce_stream,omitempty"`
	StartedAt     string   `json:"started_at"`
	UpdatedAt     string   `json:"updated_at"`
	StoppedAt     string   `json:"stopped_at,omitempty"`
	LastError        string            `json:"last_error,omitempty"`
	Hosts            []string          `json:"hosts,omitempty"`
	LoadedExtensions []string          `json:"loaded_extensions,omitempty"`
	FailedExtensions map[string]string `json:"failed_extensions,omitempty"`
	SupervisorID     string            `json:"supervisor_id,omitempty"`
}

func probeTCPPort(host string, port int) error {
	if strings.TrimSpace(host) == "" {
		host = "127.0.0.1"
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	if err != nil {
		return err
	}
	_ = ln.Close()
	return nil
}

func isIsolatedHomeEnv(env map[string]string) bool {
	if env == nil {
		return false
	}
	envHome := strings.TrimSpace(env["HOME"])
	if envHome == "" {
		return false
	}
	var realHome string
	if u, err := user.Current(); err == nil && strings.TrimSpace(u.HomeDir) != "" {
		realHome = u.HomeDir
	} else if uh, err := os.UserHomeDir(); err == nil {
		realHome = uh
	}
	if strings.TrimSpace(realHome) == "" {
		return false
	}
	return filepath.Clean(envHome) != filepath.Clean(realHome)
}

func strOrNone(v any) string {
	if v == nil {
		return "none"
	}
	s := strings.TrimSpace(fmt.Sprint(v))
	if s == "" || s == "<nil>" {
		return "none"
	}
	return s
}

func backupConfigIfModified(target string, nextDoc map[string]any) (string, error) {
	existing, err := os.ReadFile(target)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	nextRaw, err := json.MarshalIndent(nextDoc, "", "  ")
	if err != nil {
		return "", err
	}
	nextRaw = append(nextRaw, '\n')
	if bytes.Equal(existing, nextRaw) {
		return "", nil
	}
	stamp := time.Now().UTC().Format("20060102150405")
	backupPath := fmt.Sprintf("%s.bak-%s", target, stamp)
	for i := 1; ; i++ {
		if _, statErr := os.Stat(backupPath); os.IsNotExist(statErr) {
			break
		}
		backupPath = fmt.Sprintf("%s.bak-%s-%d", target, stamp, i)
	}
	if err := os.WriteFile(backupPath, existing, 0o600); err != nil {
		return "", err
	}
	_ = os.Chmod(backupPath, 0o600)
	return backupPath, nil
}

func persistServiceFailure(opts Options, mode, logPath, errMsg string) {
	descPath := filepath.Join(opts.Root, "service.json")
	doc := map[string]any{}
	if raw, err := os.ReadFile(descPath); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	doc["installed"] = isServiceInstalled(opts)
	doc["running"] = false
	doc["healthy"] = false
	doc["draining"] = false
	if mode != "" {
		doc["mode"] = mode
	}
	if opts.Namespace != "" {
		doc["namespace"] = opts.Namespace
	}
	if logPath != "" {
		doc["log_file"] = logPath
	}
	doc["last_error"] = secrets.ScrubText(errMsg)
	doc["updated_at"] = nowStr
	_ = writeJSONAtomic(descPath, doc, 0o600)
}

func writeJSONAtomic(path string, v any, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp := fmt.Sprintf("%s.tmp.%d", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, mode); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Chmod(path, mode)
}

func resolveServicePaths(opts *Options) (*config.Config, error) {
	env := opts.Env
	if env == nil {
		env = map[string]string{}
	}
	cfg, err := config.LoadConfig(config.LoadOptions{
		CWD:     opts.CWD,
		Env:     env,
		Profile: opts.Profile,
	})
	if opts.Profile != "" && errors.Is(err, config.ErrProfileNotFound) {
		cfg, err = config.LoadConfig(config.LoadOptions{
			CWD: opts.CWD,
			Env: env,
		})
	}
	if err != nil {
		return nil, err
	}
	if opts.Root == "" {
		opts.Root = cfg.Root()
	}
	if opts.Namespace == "" {
		if ns := natsutil.ClientConfigFromMap(natsAdapterMap(cfg)).Namespace; ns != "" {
			opts.Namespace = ns
		} else {
			opts.Namespace = natsutil.DefaultNamespace
		}
	}
	if opts.Agent == "" {
		opts.Agent = cfg.Agent()
	}
	if opts.Agent == "" {
		opts.Agent = "agent-bus-authority"
	}
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	if opts.TLSDir == "" {
		opts.TLSDir = filepath.Join(opts.Root, "tls")
	}
	if opts.DrainTimeout <= 0 {
		opts.DrainTimeout = 10 * time.Second
	}
	return cfg, nil
}

func natsAdapterMap(cfg *config.Config) map[string]any {
	if cfg == nil {
		return nil
	}
	adMap, _ := cfg.Raw["adapters"].(map[string]any)
	for name, raw := range adMap {
		m, _ := raw.(map[string]any)
		if m == nil {
			continue
		}
		tp, _ := m["type"].(string)
		if tp == "" {
			tp = name
		}
		if tp == "nats" {
			return m
		}
	}
	return nil
}

func dialableHost(host string) string {
	switch strings.TrimSpace(host) {
	case "", "0.0.0.0":
		return "127.0.0.1"
	case "::", "[::]":
		return "::1"
	default:
		return host
	}
}

func collectSANHosts(opts Options) []string {
	var hosts []string
	seen := map[string]bool{}
	add := func(h string) {
		h = strings.TrimSpace(h)
		if h != "" && h != "0.0.0.0" && h != "::" && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	add(opts.Host)
	if opts.Host == "0.0.0.0" || opts.Host == "::" {
		if hn, err := os.Hostname(); err == nil {
			add(hn)
		}
	}
	if raw := opts.Env["AGENT_BUS_TLS_HOSTS"]; raw != "" {
		for _, part := range strings.Split(raw, ",") {
			add(part)
		}
	}
	return hosts
}

func normalizeWireCodecOption(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	switch norm {
	case "":
		return "", nil
	case "auto", "protobuf-v2", "json-v1":
		return norm, nil
	default:
		return "", buserr.New("usage", fmt.Sprintf("invalid wire_codec %q (expected auto, protobuf-v2, or json-v1)", raw))
	}
}

func isManagedLocalCAFile(caPath, root, tlsDir string) bool {
	caPath = strings.TrimSpace(caPath)
	if caPath == "" {
		return false
	}
	cleanCA := filepath.Clean(caPath)
	var dirs []string
	if r := strings.TrimSpace(root); r != "" {
		dirs = append(dirs, filepath.Clean(filepath.Join(r, "tls")))
	}
	if td := strings.TrimSpace(tlsDir); td != "" {
		dirs = append(dirs, filepath.Clean(td))
	}
	for _, dir := range dirs {
		if cleanCA == filepath.Join(dir, "ca.pem") || strings.HasPrefix(cleanCA, dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// WriteTrustedProfile atomically writes a trusted user config/profile pointing at the local or external NATS service.
// It never writes inside project directories and never persists literal credential values.
func WriteTrustedProfile(opts Options, natsURL, caFile string) (string, error) {
	wireCodec, err := normalizeWireCodecOption(opts.WireCodec)
	if err != nil {
		return "", err
	}
	env := opts.Env
	if env == nil {
		env = map[string]string{}
	}
	userCfg := config.DefaultConfigPath(env, env["HOME"])
	target := userCfg
	if opts.Profile != "" {
		if err := config.ValidateProfileName(opts.Profile); err != nil {
			return "", err
		}
		target = filepath.Join(filepath.Dir(userCfg), "profiles", opts.Profile+".json")
	}

	doc := map[string]any{}
	if raw, err := os.ReadFile(target); err == nil {
		_ = json.Unmarshal(raw, &doc)
	}

	var existingNats map[string]any
	if existingAds, ok := doc["adapters"].(map[string]any); ok && existingAds != nil {
		if nm, ok := existingAds["nats"].(map[string]any); ok && nm != nil {
			existingNats = nm
		}
	}
	existingCC := natsutil.ClientConfigFromMap(existingNats)
	existingURL := ""
	if len(existingCC.Servers) > 0 {
		existingURL = strings.TrimSpace(existingCC.Servers[0])
	}
	targetIsLoopback := isLoopbackNATSURL(natsURL)
	existingIsLoopback := existingURL != "" && isLoopbackNATSURL(existingURL)
	switchingExternalToLocal := existingURL != "" && !existingIsLoopback && targetIsLoopback && strings.TrimSpace(opts.ExternalNATS) == ""
	existingCA := ""
	if existingCC.TLS != nil {
		existingCA = strings.TrimSpace(existingCC.TLS.CAFile)
	}
	switchingLocalToExternal := !targetIsLoopback && (existingIsLoopback || isManagedLocalCAFile(existingCA, opts.Root, opts.TLSDir))
	targetUsesTLS := !opts.NoTLS && strings.HasPrefix(strings.ToLower(strings.TrimSpace(natsURL)), "tls://")

	namespace := strings.TrimSpace(opts.Namespace)
	if namespace == "" {
		namespace = strings.TrimSpace(existingCC.Namespace)
	}
	if namespace == "" {
		namespace = natsutil.DefaultNamespace
	}

	effectiveTokenEnv := strings.TrimSpace(opts.TokenEnv)
	if effectiveTokenEnv == "" && !switchingExternalToLocal {
		effectiveTokenEnv = strings.TrimSpace(existingCC.TokenEnv)
	}
	effectiveUserEnv := strings.TrimSpace(opts.UserEnv)
	if effectiveUserEnv == "" && !switchingExternalToLocal {
		effectiveUserEnv = strings.TrimSpace(existingCC.UserEnv)
	}
	effectivePasswordEnv := strings.TrimSpace(opts.PasswordEnv)
	if effectivePasswordEnv == "" && !switchingExternalToLocal {
		effectivePasswordEnv = strings.TrimSpace(existingCC.PasswordEnv)
	}
	effectiveCredsFile := strings.TrimSpace(opts.CredsFile)
	if effectiveCredsFile == "" && !switchingExternalToLocal {
		effectiveCredsFile = strings.TrimSpace(existingCC.CredsFile)
	}
	effectiveCAFile := strings.TrimSpace(caFile)
	if effectiveCAFile == "" {
		effectiveCAFile = strings.TrimSpace(opts.CAFile)
	}
	if effectiveCAFile == "" && targetUsesTLS && existingCA != "" && !switchingLocalToExternal && !switchingExternalToLocal {
		effectiveCAFile = existingCA
	}

	buildNatsBlock := func(provision bool) map[string]any {
		m := map[string]any{
			"type":      "nats",
			"servers":   []string{natsURL},
			"namespace": namespace,
			"provision": provision,
		}
		if effectiveCAFile != "" {
			m["tls"] = map[string]any{"ca_file": effectiveCAFile}
		}
		if effectiveTokenEnv != "" {
			m["token_env"] = effectiveTokenEnv
		}
		if effectiveUserEnv != "" {
			m["user_env"] = effectiveUserEnv
		}
		if effectivePasswordEnv != "" {
			m["password_env"] = effectivePasswordEnv
		}
		if effectiveCredsFile != "" {
			m["creds_file"] = effectiveCredsFile
		}
		return m
	}

	if _, ok := doc["agent"]; !ok && opts.Agent != "" && opts.Agent != "agent-bus-authority" {
		doc["agent"] = opts.Agent
	}
	doc["root"] = opts.Root
	doc["routes"] = []string{"nats"}
	if wireCodec != "" {
		doc["wire_codec"] = wireCodec
	}
	ads, _ := doc["adapters"].(map[string]any)
	if ads == nil {
		ads = map[string]any{}
	}
	ads["nats"] = buildNatsBlock(false)
	doc["adapters"] = ads

	doc["directory"] = buildNatsBlock(false)
	doc["mailbox"] = buildNatsBlock(true)

	protoDoc, _ := doc["protocol"].(map[string]any)
	if protoDoc == nil {
		protoDoc = map[string]any{}
	}
	delete(protoDoc, "store")
	protoDoc["registry"] = buildNatsBlock(false)
	doc["protocol"] = protoDoc

	if _, err := backupConfigIfModified(target, doc); err != nil {
		return "", err
	}
	if err := writeJSONAtomic(target, doc, 0o600); err != nil {
		return "", err
	}
	return target, nil
}

// Run starts the Agent Bus runtime service (embedded JetStream or external NATS,
// pure-Go TLS PKI, auto-provisioning, Messaging Authority, and ExtensionHost),
// writes `<root>/service.json`, and gracefully drains active RPCs on ctx cancellation.
func Run(ctx context.Context, opts Options, logOut io.Writer) error {
	wireCodecOpt, err := normalizeWireCodecOption(opts.WireCodec)
	if err != nil {
		return err
	}
	opts.WireCodec = wireCodecOpt
	cfg, err := resolveServicePaths(&opts)
	if err != nil {
		return err
	}
	if _, err := natsutil.ValidateNamespace(opts.Namespace); err != nil {
		return err
	}
	if err := os.MkdirAll(opts.Root, 0o700); err != nil {
		return err
	}
	logPath := filepath.Join(opts.Root, "logs", "service.log")
	_ = os.MkdirAll(filepath.Dir(logPath), 0o700)
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err == nil {
		defer func() { _ = logFile.Close() }()
		if logOut != nil {
			logOut = io.MultiWriter(logOut, logFile)
		} else {
			logOut = logFile
		}
	} else if logOut == nil {
		logOut = io.Discard
	}
	logLine := func(format string, a ...any) {
		_, _ = fmt.Fprintf(logOut, "%s [service] %s\n", time.Now().UTC().Format(time.RFC3339Nano), fmt.Sprintf(format, a...))
	}

	var tlsBundle *tlsutil.CertBundle
	var embeddedSrv *natsserver.Server
	mode := "embedded"
	var clientURLs []string
	var caFile string
	var caFP string
	tlsEnabled := false

	if opts.ExternalNATS != "" {
		mode = "external"
		for _, part := range strings.Split(opts.ExternalNATS, ",") {
			if u := strings.TrimSpace(part); u != "" {
				clientURLs = append(clientURLs, u)
			}
		}
		if len(clientURLs) == 0 {
			return buserr.New("usage", "--external-nats requires a non-empty URL")
		}
		if opts.CAFile != "" {
			caFile = opts.CAFile
			tlsEnabled = true
		} else if nm := natsAdapterMap(cfg); nm != nil {
			ccExisting := natsutil.ClientConfigFromMap(nm)
			if ccExisting.TLS != nil && ccExisting.TLS.CAFile != "" {
				caFile = ccExisting.TLS.CAFile
				tlsEnabled = true
			}
		}
		for _, u := range clientURLs {
			if strings.HasPrefix(strings.ToLower(u), "tls://") {
				tlsEnabled = true
			}
		}
	} else {
		port := opts.Port
		if port == 0 {
			port = 4222
		}
		if port > 0 {
			if probeErr := probeTCPPort(opts.Host, port); probeErr != nil {
				suggestPort := 14222
				if port == suggestPort {
					suggestPort = 14223
				}
				msg := fmt.Sprintf("cannot bind embedded NATS on %s: address already in use (another process such as a standalone nats-server is listening on this port). Re-run with --port %d or --external-nats <url>",
					net.JoinHostPort(opts.Host, strconv.Itoa(port)), suggestPort)
				logLine("ERROR: %s (%v)", msg, probeErr)
				persistServiceFailure(opts, mode, logPath, msg)
				return buserr.New("port_in_use", msg)
			}
		}

		sanHosts := collectSANHosts(opts)
		var natsTLS *tls.Config
		if !opts.NoTLS {
			tlsBundle, err = tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{
				Dir:   opts.TLSDir,
				Hosts: sanHosts,
			})
			if err != nil {
				return err
			}
			natsTLS, err = tlsutil.ServerTLSConfig(tlsBundle)
			if err != nil {
				return err
			}
			caFile = tlsBundle.CAFile
			caFP = tlsBundle.CAFingerprint
			tlsEnabled = true
			logLine("TLS PKI ready (ca_fingerprint=%s)", caFP)
		}

		storeDir := filepath.Join(opts.Root, "nats-store")
		_ = os.MkdirAll(storeDir, 0o700)
		srvOpts := &natsserver.Options{
			ServerName: "agent-bus-" + opts.Namespace,
			Host:       opts.Host,
			Port:       port,
			JetStream:  true,
			StoreDir:   storeDir,
			NoSigs:     true,
			NoLog:      true,
		}
		if natsTLS != nil {
			srvOpts.TLS = true
			srvOpts.TLSConfig = natsTLS
			srvOpts.TLSTimeout = 5
		}
		embeddedSrv, err = natsserver.NewServer(srvOpts)
		if err != nil {
			logLine("ERROR: embedded NATS initialization failed: %v", err)
			persistServiceFailure(opts, mode, logPath, err.Error())
			return err
		}
		go embeddedSrv.Start()
		if !embeddedSrv.ReadyForConnections(10 * time.Second) {
			embeddedSrv.Shutdown()
			msg := "embedded NATS JetStream did not become ready within 10s"
			logLine("ERROR: %s", msg)
			persistServiceFailure(opts, mode, logPath, msg)
			return buserr.New("nats_unavailable", msg)
		}
		clientURL := embeddedSrv.ClientURL()
		if parsed, pErr := url.Parse(clientURL); pErr == nil {
			if natsTLS != nil {
				parsed.Scheme = "tls"
			}
			hostPort := parsed.Port()
			dh := dialableHost(parsed.Hostname())
			if hostPort != "" {
				if strings.Contains(dh, ":") && !strings.HasPrefix(dh, "[") {
					parsed.Host = fmt.Sprintf("[%s]:%s", dh, hostPort)
				} else {
					parsed.Host = fmt.Sprintf("%s:%s", dh, hostPort)
				}
			} else {
				parsed.Host = dh
			}
			clientURL = parsed.String()
		}
		clientURLs = []string{clientURL}
		logLine("embedded JetStream listening at %s (namespace=%s)", clientURL, opts.Namespace)
	}

	var cc natsutil.ClientConfig
	nm := natsAdapterMap(cfg)
	if nm != nil {
		cc = natsutil.ClientConfigFromMap(nm)
	}
	cc.Name = "agent-bus-service"
	cc.Servers = clientURLs
	cc.Namespace = opts.Namespace
	// Embedded NATS or unconfigured external NATS provisions idempotently;
	// explicit `provision: false` on external NATS lets least-privilege authority creds connect safely.
	shouldProvision := opts.ExternalNATS == "" || nm == nil || cc.Provision
	if shouldProvision {
		cc.Provision = true
	}
	if caFile != "" {
		cc.TLS = &natsutil.TLSClientConfig{CAFile: caFile}
	}
	if opts.TokenEnv != "" {
		cc.TokenEnv = opts.TokenEnv
	}
	if opts.UserEnv != "" {
		cc.UserEnv = opts.UserEnv
	}
	if opts.PasswordEnv != "" {
		cc.PasswordEnv = opts.PasswordEnv
	}
	if opts.CredsFile != "" {
		cc.CredsFile = opts.CredsFile
	}

	js, err := natsutil.OpenJetStream(ctx, cc, opts.Env)
	if err != nil {
		if embeddedSrv != nil {
			embeddedSrv.Shutdown()
		}
		return err
	}
	defer js.Close()

	evSpec, _ := natsutil.EventStreamConfig(opts.Namespace)
	nonSpec, _ := natsutil.NonceStreamConfig(opts.Namespace)
	evStream, _ := evSpec["name"].(string)
	nonceStream, _ := nonSpec["name"].(string)
	if shouldProvision {
		var pErr error
		evStream, nonceStream, pErr = js.ProvisionNamespaceStreams(ctx, opts.Namespace)
		if pErr != nil {
			if embeddedSrv != nil {
				embeddedSrv.Shutdown()
			}
			return pErr
		}
		idBucket := natsutil.DefaultIdentityBucket
		if dirCfg, _ := cfg.Raw["directory"].(map[string]any); dirCfg != nil {
			if b, ok := dirCfg["bucket"].(string); ok && b != "" {
				idBucket = b
			}
		} else if idCfg, _ := cfg.Raw["identity"].(map[string]any); idCfg != nil {
			if dirCfg, _ := idCfg["directory"].(map[string]any); dirCfg != nil {
				if b, ok := dirCfg["bucket"].(string); ok && b != "" {
					idBucket = b
				}
			}
		}
		protoBucket := natsutil.DefaultProtocolBucket
		if pCfg, _ := cfg.Raw["protocol"].(map[string]any); pCfg != nil {
			if rCfg, _ := pCfg["registry"].(map[string]any); rCfg != nil {
				if b, ok := rCfg["bucket"].(string); ok && b != "" {
					protoBucket = b
				}
			}
		}
		if _, kErr := js.KV(idBucket, true); kErr != nil {
			if embeddedSrv != nil {
				embeddedSrv.Shutdown()
			}
			return kErr
		}
		if _, kErr := js.KV(protoBucket, true); kErr != nil {
			if embeddedSrv != nil {
				embeddedSrv.Shutdown()
			}
			return kErr
		}
		if _, pErr := js.ProvisionExtensionBuckets(opts.Namespace); pErr != nil {
			logLine("WARNING: extension bucket provisioning skipped: %s", secrets.ScrubText(pErr.Error()))
		}
		logLine("provisioned streams (%s, %s) and KV buckets", evStream, nonceStream)
	} else {
		logLine("external NATS pre-provisioned (streams %s, %s)", evStream, nonceStream)
	}

	profilePath := ""
	if opts.WriteProfile || opts.Profile != "" {
		profilePath, err = WriteTrustedProfile(opts, clientURLs[0], caFile)
		if err != nil {
			if embeddedSrv != nil {
				embeddedSrv.Shutdown()
			}
			return err
		}
		logLine("wrote trusted profile config at %s", profilePath)
		cfg, err = config.LoadConfig(config.LoadOptions{
			CWD:     opts.CWD,
			Env:     opts.Env,
			Profile: opts.Profile,
		})
		if err != nil {
			if embeddedSrv != nil {
				embeddedSrv.Shutdown()
			}
			return err
		}
	}

	// Wire live config backed by the service NATS URL so Directory, Protocol, Authority & Extensions share the backbone.
	natsMap := map[string]any{
		"type":      "nats",
		"servers":   clientURLs,
		"namespace": opts.Namespace,
		"provision": shouldProvision,
	}
	if caFile != "" {
		natsMap["tls"] = map[string]any{"ca_file": caFile}
	}
	if opts.TokenEnv != "" {
		natsMap["token_env"] = opts.TokenEnv
	}
	if opts.UserEnv != "" {
		natsMap["user_env"] = opts.UserEnv
	}
	if opts.PasswordEnv != "" {
		natsMap["password_env"] = opts.PasswordEnv
	}
	if opts.CredsFile != "" {
		natsMap["creds_file"] = opts.CredsFile
	}
	cfgCopy := map[string]any{}
	if b, mErr := json.Marshal(cfg.Raw); mErr == nil {
		_ = json.Unmarshal(b, &cfgCopy)
	}
	adsMap, _ := cfgCopy["adapters"].(map[string]any)
	if adsMap == nil {
		adsMap = map[string]any{}
	}
	if existingNats, ok := adsMap["nats"].(map[string]any); ok && existingNats != nil {
		merged := map[string]any{}
		for k, v := range existingNats {
			merged[k] = v
		}
		for k, v := range natsMap {
			merged[k] = v
		}
		adsMap["nats"] = merged
	} else {
		adsMap["nats"] = natsMap
	}
	cfgCopy["adapters"] = adsMap
	if opts.Root != "" {
		cfgCopy["root"] = opts.Root
	}
	if opts.WireCodec != "" {
		cfgCopy["wire_codec"] = opts.WireCodec
	}
	svcCfg := &config.Config{
		Raw:        cfgCopy,
		Provenance: cfg.Provenance,
		Sources:    cfg.Sources,
		Profile:    cfg.Profile,
	}

	dirCC := cc
	if idCfg, _ := svcCfg.Raw["identity"].(map[string]any); idCfg != nil {
		if idDirMap, _ := idCfg["directory"].(map[string]any); idDirMap != nil {
			dirCC = natsutil.ClientConfigFromMap(idDirMap)
			if len(dirCC.Servers) == 0 {
				dirCC.Servers = clientURLs
			}
			if dirCC.Namespace == "" {
				dirCC.Namespace = opts.Namespace
			}
			if !shouldProvision {
				dirCC.Provision = false
			}
		}
	}
	dirRows, err := identity.OpenNatsDirectory(ctx, dirCC, opts.Env)
	if err != nil {
		if embeddedSrv != nil {
			embeddedSrv.Shutdown()
		}
		return err
	}
	defer func() { _ = dirRows.Close() }()

	protoCfg, _ := svcCfg.Raw["protocol"].(map[string]any)
	protoReg, err := protocol.OpenRegistry(protocol.RegistryOptions{
		Root:        opts.Root,
		ProtoConfig: protoCfg,
		Env:         opts.Env,
	})
	if err != nil {
		if embeddedSrv != nil {
			embeddedSrv.Shutdown()
		}
		return err
	}
	defer func() { _ = protoReg.Close() }()
	protoRT := protocol.OpenRuntime(protoReg, "service-authority")

	evBus := events.NewBus()
	var loadedExts []string
	var extSupervisor *extensions.ExtensionSupervisor
	supervisorID := ""

	// 1. Static config.json extensions (e.g., toc-wiretap, webhook, slack).
	extHost, failedExts, extErr := bus.CreateStaticExtensionHostFaultIsolated(ctx, svcCfg, opts.Env, nil, protoRT, evBus, nil, dirRows)
	if extErr != nil {
		logLine("WARNING: extension host setup skipped (authority continues serving): %s", secrets.ScrubText(extErr.Error()))
		if failedExts == nil {
			failedExts = map[string]string{}
		}
		failedExts["_host"] = secrets.ScrubText(extErr.Error())
		extHost = nil
	} else {
		for name, reason := range failedExts {
			logLine("WARNING: skipped extension %s: %s", name, reason)
		}
		if sErr := extHost.Start(ctx); sErr != nil {
			logLine("WARNING: extension host start failed (authority continues serving): %s", secrets.ScrubText(sErr.Error()))
			if failedExts == nil {
				failedExts = map[string]string{}
			}
			failedExts["_host"] = secrets.ScrubText(sErr.Error())
			_ = extHost.Close(context.Background())
			extHost = nil
		} else {
			var startFailed map[string]string
			loadedExts, startFailed = extHost.StartSummary()
			for name, reason := range startFailed {
				if failedExts == nil {
					failedExts = map[string]string{}
				}
				failedExts[name] = reason
				logLine("WARNING: extension %s failed to start: %s", name, reason)
			}
		}
	}

	// 2. Language-agnostic ExtensionSupervisor watching ABEXT_REGISTRY_<ns> live for hot install/upgrade/supervision!
	sup, supErr := extensions.NewExtensionSupervisor(ctx, extensions.SupervisorOptions{
		JS:         js,
		NatsConfig: cc,
		Env:        opts.Env,
		StateDir:   filepath.Join(opts.Root, "state"),
		Agent:      svcCfg.Agent(),
		Protocol:   protoRT,
		Events:     evBus,
		Logf:       logLine,
	})
	if supErr != nil {
		logLine("WARNING: extension supervisor unavailable (authority continues serving): %s", secrets.ScrubText(supErr.Error()))
	} else if sErr := sup.Start(ctx); sErr != nil {
		logLine("WARNING: extension supervisor start failed (authority continues serving): %s", secrets.ScrubText(sErr.Error()))
	} else {
		extSupervisor = sup
		supervisorID = sup.ID()
		supLoaded, supFailed := sup.Snapshot()
		for _, name := range supLoaded {
			if !slices.Contains(loadedExts, name) {
				loadedExts = append(loadedExts, name)
			}
		}
		for name, reason := range supFailed {
			if failedExts == nil {
				failedExts = map[string]string{}
			}
			failedExts[name] = reason
		}
	}
	if len(loadedExts) > 0 {
		logLine("extension host & supervisor started (supervisor=%s loaded=%d: %s)", supervisorID, len(loadedExts), strings.Join(loadedExts, ", "))
	} else {
		logLine("extension host & supervisor started (supervisor=%s)", supervisorID)
	}

	descPath := filepath.Join(opts.Root, "service.json")
	startedAt := time.Now().UTC().Format(time.RFC3339Nano)
	desc := Descriptor{
		Installed:     isServiceInstalled(opts),
		Running:       true,
		Healthy:       true,
		Draining:      false,
		Mode:          mode,
		PID:           os.Getpid(),
		Version:       version.Version,
		WireVersion:   version.WireVersion,
		WireVersions:  slices.Clone(version.WireVersions),
		WireCodec:     svcCfg.WireCodec(),
		Namespace:     opts.Namespace,
		NATSURL:       clientURLs[0],
		ExternalNATS:  opts.ExternalNATS,
		TLS:           tlsEnabled,
		TLSCAFile:     caFile,
		CAFingerprint: caFP,
		Profile:       opts.Profile,
		ProfilePath:   profilePath,
		LogFile:       logPath,
		EventStream:      evStream,
		NonceStream:      nonceStream,
		StartedAt:        startedAt,
		UpdatedAt:        startedAt,
		LoadedExtensions: loadedExts,
		FailedExtensions: failedExts,
		SupervisorID:     supervisorID,
	}
	if tlsBundle != nil {
		desc.Hosts = tlsBundle.SANs
	}

	readyOnce := sync.Once{}
	regMap, _ := svcCfg.Raw["registry"].(map[string]any)
	var admins []string
	if roomsCfg, _ := svcCfg.Raw["rooms"].(map[string]any); roomsCfg != nil {
		if rawAdmins, ok := roomsCfg["admins"].([]any); ok {
			for _, a := range rawAdmins {
				if s, ok := a.(string); ok && s != "" {
					admins = append(admins, s)
				}
			}
		}
	}
	archive, archiveErr := roomarchive.PolicyFromConfig(svcCfg.Raw, opts.Env)
	if archiveErr != nil {
		logLine("WARNING: closed rooms are not archived: %s", secrets.ScrubText(archiveErr.Error()))
	}
	plPol := svcCfg.PlainLanguagePolicy()
	auth, err := authority.New(js, authority.Options{
		Client:          cc,
		Env:             opts.Env,
		Provision:       shouldProvision,
		Admins:          admins,
		Directory:       dirRows,
		Registry:        regMap,
		ProtocolRuntime: protoRT,
		WireCodec:       svcCfg.WireCodec(),
		PlainLanguage:   &plPol,
		RoomArchive:     archive,
		Logf:            logLine,
		OnReady: func() {
			readyOnce.Do(func() {
				desc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
				_ = writeJSONAtomic(descPath, desc, 0o600)
				logLine("messaging authority ready at %s", clientURLs[0])
				if opts.OnReady != nil {
					b, _ := json.Marshal(desc)
					var m map[string]any
					_ = json.Unmarshal(b, &m)
					m["path"] = descPath
					opts.OnReady(m)
				}
			})
		},
	})
	if err != nil {
		if extSupervisor != nil {
			_ = extSupervisor.Close(context.Background())
		}
		if extHost != nil {
			_ = extHost.Close(context.Background())
		}
		if embeddedSrv != nil {
			embeddedSrv.Shutdown()
		}
		return err
	}

	spiCtx, spiCancel := context.WithCancel(ctx)
	spiSockPath := spi.DefaultSocketPath(opts.Env)
	if spiSockPath != "" && opts.Env["HARNESS_SPI_SESSION_BINDING"] != "" && opts.Env["AGENT_BUS_DISABLE_SPI_IPC"] != "1" {
		go func() {
			if sErr := bus.ServeSPIUnixSocket(spiCtx, bus.SPIProviderOptions{
				CWD:     opts.CWD,
				Env:     opts.Env,
				Profile: opts.Profile,
			}, spiSockPath); sErr != nil && spiCtx.Err() == nil {
				logLine("WARNING: SPI Unix IPC listener unavailable (%s): %v", spiSockPath, sErr)
			}
		}()
	}

	serveErr := make(chan error, 1)
	go func() {
		serveErr <- auth.Serve(ctx)
	}()

	var retErr error
	select {
	case err := <-serveErr:
		if err != nil && ctx.Err() == nil {
			retErr = err
		}
	case <-ctx.Done():
		logLine("shutdown signal received; starting graceful barrier drain")
		desc.Draining = true
		desc.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
		_ = writeJSONAtomic(descPath, desc, 0o600)

		drainErr := auth.Drain(opts.DrainTimeout)
		if drainErr != nil {
			logLine("authority drain warning: %v", drainErr)
		}
		if sErr := <-serveErr; sErr != nil && !strings.Contains(sErr.Error(), "context canceled") {
			logLine("authority stopped: %v", sErr)
		}
	}
	spiCancel()

	if extSupervisor != nil {
		_ = extSupervisor.Close(context.Background())
	}
	if extHost != nil {
		_ = extHost.Close(context.Background())
	}
	if embeddedSrv != nil {
		embeddedSrv.Shutdown()
		embeddedSrv.WaitForShutdown()
		logLine("embedded NATS server stopped")
	}

	desc.Running = false
	desc.Draining = false
	desc.Healthy = false
	nowStr := time.Now().UTC().Format(time.RFC3339Nano)
	desc.UpdatedAt = nowStr
	desc.StoppedAt = nowStr
	_ = writeJSONAtomic(descPath, desc, 0o600)
	return retErr
}

type serviceProgram struct {
	opts   Options
	cancel context.CancelFunc
	done   chan error
}

func (p *serviceProgram) Start(_ kservice.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.done = make(chan error, 1)
	go func() {
		p.done <- Run(ctx, p.opts, nil)
	}()
	return nil
}

func (p *serviceProgram) Stop(_ kservice.Service) error {
	if p.cancel != nil {
		p.cancel()
	}
	if p.done != nil {
		select {
		case err := <-p.done:
			return err
		case <-time.After(15 * time.Second):
			return buserr.New("timeout", "service stop timed out waiting for graceful drain")
		}
	}
	return nil
}

func serviceConfig(opts Options) *kservice.Config {
	name := "com.agentbus.runtime"
	disp := "Agent Bus Runtime"
	if opts.Profile != "" {
		name += "." + opts.Profile
		disp += " (" + opts.Profile + ")"
	}
	var args []string
	args = append(args, "service", "run")
	if opts.Profile != "" {
		args = append(args, "--profile", opts.Profile)
	}
	if opts.Root != "" {
		args = append(args, "--root", opts.Root)
	}
	if opts.Namespace != "" {
		args = append(args, "--namespace", opts.Namespace)
	}
	if opts.ExternalNATS != "" {
		args = append(args, "--external-nats", opts.ExternalNATS)
	}
	if opts.Host != "" {
		args = append(args, "--host", opts.Host)
	}
	if opts.Port != 0 {
		args = append(args, "--port", strconv.Itoa(opts.Port))
	}
	if opts.CAFile != "" {
		args = append(args, "--ca-file", opts.CAFile)
	}
	if opts.TokenEnv != "" {
		args = append(args, "--token-env", opts.TokenEnv)
	}
	if opts.UserEnv != "" {
		args = append(args, "--user-env", opts.UserEnv)
	}
	if opts.PasswordEnv != "" {
		args = append(args, "--password-env", opts.PasswordEnv)
	}
	if opts.CredsFile != "" {
		args = append(args, "--creds-file", opts.CredsFile)
	}
	if opts.NoTLS {
		args = append(args, "--no-tls")
	}
	if opts.WireCodec != "" {
		args = append(args, "--wire-codec", opts.WireCodec)
	}
	if opts.WriteProfile {
		args = append(args, "--write-profile")
	}
	return &kservice.Config{
		Name:        name,
		DisplayName: disp,
		Description: "Agent Bus NATS JetStream runtime, messaging authority, and extension host",
		Arguments:   args,
		Option: kservice.KeyValue{
			"UserService": true,
		},
	}
}

func isServiceInstalled(opts Options) bool {
	if isIsolatedHomeEnv(opts.Env) {
		return false
	}
	s, err := kservice.New(&serviceProgram{}, serviceConfig(Options{Profile: opts.Profile}))
	if err != nil {
		return false
	}
	st, err := s.Status()
	return err == nil && st != kservice.StatusUnknown
}

func kserviceStatusString(st kservice.Status) string {
	switch st {
	case kservice.StatusRunning:
		return "running"
	case kservice.StatusStopped:
		return "stopped"
	default:
		return "not_installed"
	}
}

// CLIHandler handles `agent-bus service <install|start|stop|restart|status|logs|uninstall|run>`.
func CLIHandler(ctx context.Context, rt *cli.Runtime, args []string, flags cli.ParsedFlags) (int, error) {
	if len(args) == 0 {
		return cli.ExitUsage, buserr.New("usage", "usage: agent-bus service <install|start|stop|restart|status|logs|uninstall|run>")
	}
	sub := args[0]

	port := 0
	if flags.Has("port") {
		p, pErr := strconv.Atoi(flags.Str("port"))
		if pErr != nil {
			return cli.ExitUsage, buserr.New("usage", "--port must be an integer")
		}
		port = p
	}
	runEnv := map[string]string{}
	for k, v := range rt.Env {
		runEnv[k] = v
	}
	if cfg := flags.Str("config"); cfg != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfg
	}

	opts := Options{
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
		WriteProfile: flags.Bool("write-profile"),
		Foreground:   flags.Bool("foreground"),
	}
	cfg, err := resolveServicePaths(&opts)
	if err != nil {
		return cli.ExitError, err
	}
	_ = cfg

	switch sub {
	case "run":
		if opts.Foreground || kservice.Interactive() {
			runCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			sigCh := make(chan os.Signal, 2)
			signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
			defer signal.Stop(sigCh)
			go func() {
				select {
				case <-sigCh:
					cancel()
				case <-runCtx.Done():
				}
			}()
			if err := Run(runCtx, opts, rt.Stderr); err != nil {
				return buserr.Classify(err).CLIExit, err
			}
			return cli.ExitOK, nil
		}
		prg := &serviceProgram{opts: opts}
		svc, err := kservice.New(prg, serviceConfig(opts))
		if err != nil {
			return cli.ExitError, err
		}
		if err := svc.Run(); err != nil {
			return cli.ExitError, err
		}
		return cli.ExitOK, nil

	case "status":
		desc := inspectServiceStatus(opts, resolveControlHooks(serviceStatusHooksOverride))
		running, _ := desc["running"].(bool)
		healthy, _ := desc["healthy"].(bool)
		draining, _ := desc["draining"].(bool)
		effectiveStatus := strOrNone(desc["effective_status"])
		osStatus := strOrNone(desc["os_service"])
		out, _ := json.MarshalIndent(desc, "", "  ")
		if flags.Bool("json") {
			_, _ = fmt.Fprintln(rt.Stdout, string(out))
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "service status=%s os_service=%s running=%v healthy=%v mode=%s nats=%s\n",
				effectiveStatus, osStatus, running, healthy, strOrNone(desc["mode"]), strOrNone(desc["nats_url"]))
			if effectiveStatus == "unhealthy" {
				detail := strOrNone(desc["last_error"])
				if detail == "none" {
					detail = "OS service is running but runtime has not reported healthy"
				}
				_, _ = fmt.Fprintf(rt.Stdout, "detail: %s (run 'agent-bus service logs' or 'agent-bus setup --mode service' to repair, or 'agent-bus service uninstall' to remove)\n", detail)
			}
		}
		if flags.Bool("healthy") {
			if !running || !healthy || draining {
				msg := fmt.Sprintf("service not healthy (status=%s running=%v healthy=%v draining=%v)", effectiveStatus, running, healthy, draining)
				if le := strOrNone(desc["last_error"]); le != "none" {
					msg += ": " + le
				}
				return cli.ExitError, buserr.New("service_unhealthy", msg)
			}
		}
		return cli.ExitOK, nil

	case "logs":
		logPath := filepath.Join(opts.Root, "logs", "service.log")
		nLines := 50
		if flags.Has("lines") {
			n, lErr := flags.PositiveInt("lines")
			if lErr != nil {
				return cli.ExitUsage, lErr
			}
			nLines = n
		}
		lines, total, exists, err := readTailLogLines(logPath, nLines)
		if err != nil {
			return cli.ExitError, err
		}
		if !exists {
			if flags.Bool("json") {
				b, _ := json.MarshalIndent(map[string]any{"log_file": logPath, "lines": []string{}, "total_lines": 0}, "", "  ")
				_, _ = fmt.Fprintln(rt.Stdout, string(b))
			} else {
				_, _ = fmt.Fprintln(rt.Stdout, "no service logs yet")
			}
			return cli.ExitOK, nil
		}
		if flags.Bool("json") {
			b, _ := json.MarshalIndent(map[string]any{"log_file": logPath, "lines": lines, "total_lines": total}, "", "  ")
			_, _ = fmt.Fprintln(rt.Stdout, string(b))
		} else {
			_, _ = fmt.Fprintln(rt.Stdout, strings.Join(lines, "\n"))
		}
		return cli.ExitOK, nil

	case "install", "uninstall", "start", "stop", "restart":
		out, err := runServiceControl(opts, sub, defaultControlHooks())
		if err != nil {
			return cli.ExitError, err
		}
		if flags.Bool("json") {
			b, _ := json.MarshalIndent(out, "", "  ")
			_, _ = fmt.Fprintln(rt.Stdout, string(b))
		} else if out["mode"] == "detached" {
			if pid, _ := out["pid"].(int); pid > 0 {
				_, _ = fmt.Fprintf(rt.Stdout, "service %s: ok (detached pid=%d)\n", sub, pid)
			} else {
				_, _ = fmt.Fprintf(rt.Stdout, "service %s: ok (detached)\n", sub)
			}
		} else {
			_, _ = fmt.Fprintf(rt.Stdout, "service %s: ok (%v)\n", sub, out["service"])
		}
		return cli.ExitOK, nil

	default:
		return cli.ExitUsage, buserr.New("usage", "unknown service subcommand: "+slices.Clone(args)[0])
	}
}

type controlHooks struct {
	statusFn         func(opts Options) (string, error)
	controlFn        func(opts Options, action string) (string, error)
	startDetachedFn  func(opts Options) (int, error)
	stopDetachedFn   func(root string) error
	readDescriptorFn func(root string) map[string]any
}

var (
	mcpControlHooksOverride    *controlHooks
	serviceStatusHooksOverride *controlHooks
)

func inspectServiceStatus(opts Options, hooks controlHooks) map[string]any {
	desc := cloneDescriptorMap(hooks.readDescriptorFn(opts.Root))
	stalePID := 0
	if pid := descriptorPID(desc); pid > 0 && !isPIDAlive(pid) {
		desc["running"] = false
		desc["healthy"] = false
		desc["stale_pid"] = pid
		stalePID = pid
	}
	osStatus := "unsupported"
	if st, sErr := hooks.statusFn(opts); sErr == nil && st != "" {
		osStatus = st
	}
	desc["os_service"] = osStatus

	running, _ := desc["running"].(bool)
	healthy, _ := desc["healthy"].(bool)
	draining, _ := desc["draining"].(bool)
	desc["running"] = running
	desc["healthy"] = healthy

	effectiveStatus := osStatus
	switch {
	case running && healthy && !draining:
		effectiveStatus = "healthy"
	case draining:
		effectiveStatus = "draining"
	case osStatus == "running" && (!running || !healthy):
		effectiveStatus = "unhealthy"
		desc["crash_loop_suspected"] = true
		if strOrNone(desc["last_error"]) == "none" {
			if logErr := lastErrorFromServiceLog(filepath.Join(opts.Root, "logs", "service.log")); logErr != "" {
				desc["last_error"] = logErr
			} else if stalePID > 0 {
				desc["last_error"] = fmt.Sprintf("stale PID %d is not alive", stalePID)
			}
		}
	case stalePID > 0:
		effectiveStatus = "unhealthy"
		if strOrNone(desc["last_error"]) == "none" {
			desc["last_error"] = fmt.Sprintf("stale PID %d is not alive", stalePID)
		}
	case running && !healthy:
		effectiveStatus = "unhealthy"
	case osStatus == "stopped":
		effectiveStatus = "stopped"
	case osStatus == "not_installed":
		effectiveStatus = "not_installed"
	}
	desc["effective_status"] = effectiveStatus
	return desc
}

func lastErrorFromServiceLog(logPath string) string {
	lines, _, exists, err := readTailLogLines(logPath, 50)
	if err != nil || !exists || len(lines) == 0 {
		return ""
	}
	errorMarkers := []string{"error", "failed", "cannot bind", "address already in use", "port_in_use", "unavailable", "fatal", "panic"}
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		for _, m := range errorMarkers {
			if strings.Contains(lower, m) {
				return line
			}
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

func defaultControlHooks() controlHooks {
	return controlHooks{
		statusFn: defaultServiceStatus,
		controlFn: func(opts Options, action string) (string, error) {
			svc, err := kservice.New(&serviceProgram{opts: opts}, serviceConfig(opts))
			if err != nil {
				return "", err
			}
			return svc.String(), kservice.Control(svc, action)
		},
		startDetachedFn:  startDetachedDaemon,
		stopDetachedFn:   stopDetachedService,
		readDescriptorFn: bus.ReadServiceDescriptor,
	}
}

func resolveControlHooks(override *controlHooks) controlHooks {
	h := defaultControlHooks()
	if override == nil {
		return h
	}
	if override.statusFn != nil {
		h.statusFn = override.statusFn
	}
	if override.controlFn != nil {
		h.controlFn = override.controlFn
	}
	if override.startDetachedFn != nil {
		h.startDetachedFn = override.startDetachedFn
	}
	if override.stopDetachedFn != nil {
		h.stopDetachedFn = override.stopDetachedFn
	}
	if override.readDescriptorFn != nil {
		h.readDescriptorFn = override.readDescriptorFn
	}
	return h
}

func cloneDescriptorMap(desc map[string]any) map[string]any {
	if desc == nil {
		return map[string]any{}
	}
	out := make(map[string]any, len(desc))
	for k, v := range desc {
		out[k] = v
	}
	return out
}

func hydrateDetachedOptionsFromDescriptor(opts Options, desc map[string]any) Options {
	if desc == nil {
		return opts
	}
	descMode, _ := desc["mode"].(string)
	descURL, _ := desc["nats_url"].(string)
	if opts.Port <= 0 && descURL != "" {
		if p := parseURLPort(descURL); p > 0 {
			opts.Port = p
		}
	}
	if opts.ExternalNATS == "" && descMode == "external" && strings.TrimSpace(descURL) != "" {
		opts.ExternalNATS = strings.TrimSpace(descURL)
	}
	if !opts.NoTLS {
		if tlsVal, ok := desc["tls"].(bool); ok && !tlsVal {
			opts.NoTLS = true
		}
	}
	if opts.Namespace == "" || opts.Namespace == natsutil.DefaultNamespace {
		if ns, _ := desc["namespace"].(string); strings.TrimSpace(ns) != "" {
			opts.Namespace = strings.TrimSpace(ns)
		}
	}
	if opts.WireCodec == "" {
		if wc, _ := desc["wire_codec"].(string); strings.TrimSpace(wc) != "" {
			opts.WireCodec = strings.TrimSpace(wc)
		}
	}
	return opts
}

func waitDetachedStarted(root string, spawnedPID int, readFn func(string) map[string]any, timeout time.Duration) (map[string]any, error) {
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	deadline := time.Now().Add(timeout)
	for {
		desc := cloneDescriptorMap(readFn(root))
		if descriptorPID(desc) == spawnedPID && isDescriptorHealthy(desc) {
			return desc, nil
		}
		if spawnedPID > 0 && !isPIDAlive(spawnedPID) {
			time.Sleep(50 * time.Millisecond)
			desc = cloneDescriptorMap(readFn(root))
			if descriptorPID(desc) == spawnedPID && isDescriptorHealthy(desc) {
				return desc, nil
			}
			detail := strings.TrimSpace(strOrNone(desc["last_error"]))
			if detail == "none" || detail == "" {
				detail = lastErrorFromServiceLog(filepath.Join(root, "logs", "service.log"))
			}
			if detail != "" {
				return desc, buserr.New("service_start_failed", fmt.Sprintf("detached service exited during startup: %s", detail))
			}
			return desc, buserr.New("service_start_failed", fmt.Sprintf("detached service pid %d exited during startup", spawnedPID))
		}
		if time.Now().After(deadline) {
			detail := strings.TrimSpace(strOrNone(desc["last_error"]))
			if detail == "none" || detail == "" {
				detail = lastErrorFromServiceLog(filepath.Join(root, "logs", "service.log"))
			}
			if detail != "" {
				return desc, buserr.New("service_unhealthy", fmt.Sprintf("detached service did not become healthy before timeout: %s", detail))
			}
			return desc, buserr.New("service_unhealthy", "detached service did not become healthy before timeout")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func runServiceControl(opts Options, action string, hooks controlHooks) (map[string]any, error) {
	switch action {
	case "install", "uninstall", "start", "stop", "restart":
	default:
		return nil, buserr.New("usage", "action must be one of install, start, stop, restart, uninstall")
	}

	if action == "install" && (opts.WriteProfile || opts.Profile != "") {
		// Ensure TLS PKI exists prior to install if embedded mode.
		if !opts.NoTLS && opts.ExternalNATS == "" {
			b, certErr := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: opts.TLSDir, Hosts: collectSANHosts(opts)})
			if certErr != nil {
				return nil, certErr
			}
			p := opts.Port
			if p <= 0 {
				p = 4222
			}
			dh := dialableHost(opts.Host)
			if strings.Contains(dh, ":") && !strings.HasPrefix(dh, "[") {
				dh = "[" + dh + "]"
			}
			if _, wpErr := WriteTrustedProfile(opts, fmt.Sprintf("tls://%s:%d", dh, p), b.CAFile); wpErr != nil {
				return nil, wpErr
			}
		} else if opts.ExternalNATS != "" {
			first := strings.TrimSpace(strings.Split(opts.ExternalNATS, ",")[0])
			if _, wpErr := WriteTrustedProfile(opts, first, opts.CAFile); wpErr != nil {
				return nil, wpErr
			}
		} else {
			p := opts.Port
			if p <= 0 {
				p = 4222
			}
			dh := dialableHost(opts.Host)
			if strings.Contains(dh, ":") && !strings.HasPrefix(dh, "[") {
				dh = "[" + dh + "]"
			}
			if _, wpErr := WriteTrustedProfile(opts, fmt.Sprintf("nats://%s:%d", dh, p), ""); wpErr != nil {
				return nil, wpErr
			}
		}
	}

	svcName, err := hooks.controlFn(opts, action)
	if err != nil {
		switch action {
		case "start":
			prevDesc := hooks.readDescriptorFn(opts.Root)
			startOpts := hydrateDetachedOptionsFromDescriptor(opts, prevDesc)
			pid, dErr := hooks.startDetachedFn(startOpts)
			if dErr != nil {
				return nil, err
			}
			desc, wErr := waitDetachedStarted(startOpts.Root, pid, hooks.readDescriptorFn, 5*time.Second)
			if wErr != nil {
				return nil, wErr
			}
			return map[string]any{
				"ok":         true,
				"action":     action,
				"status":     "running",
				"mode":       "detached",
				"service":    svcName,
				"pid":        pid,
				"descriptor": desc,
			}, nil
		case "stop":
			if sErr := hooks.stopDetachedFn(opts.Root); sErr != nil {
				return nil, sErr
			}
			desc := cloneDescriptorMap(hooks.readDescriptorFn(opts.Root))
			return map[string]any{
				"ok":         true,
				"action":     action,
				"status":     "stopped",
				"mode":       "detached",
				"service":    svcName,
				"pid":        0,
				"descriptor": desc,
			}, nil
		case "restart":
			prevDesc := hooks.readDescriptorFn(opts.Root)
			startOpts := hydrateDetachedOptionsFromDescriptor(opts, prevDesc)
			_ = hooks.stopDetachedFn(startOpts.Root)
			pid, dErr := hooks.startDetachedFn(startOpts)
			if dErr != nil {
				return nil, err
			}
			desc, wErr := waitDetachedStarted(startOpts.Root, pid, hooks.readDescriptorFn, 5*time.Second)
			if wErr != nil {
				return nil, wErr
			}
			return map[string]any{
				"ok":         true,
				"action":     action,
				"status":     "running",
				"mode":       "detached",
				"service":    svcName,
				"pid":        pid,
				"descriptor": desc,
			}, nil
		default:
			return nil, err
		}
	}

	desc := cloneDescriptorMap(hooks.readDescriptorFn(opts.Root))
	status := action
	st, stErr := hooks.statusFn(opts)
	switch action {
	case "install":
		if stErr == nil && st != "" && st != "not_installed" && st != "unsupported" {
			status = st
		} else {
			status = "installed"
		}
	case "uninstall":
		status = "uninstalled"
	case "stop":
		status = "stopped"
	case "start", "restart":
		if stErr == nil && st != "" && st != "unsupported" {
			status = st
		} else {
			status = "running"
		}
	}

	pid := 0
	if action != "stop" && action != "uninstall" {
		if running, _ := desc["running"].(bool); running {
			pid = descriptorPID(desc)
		}
	}
	return map[string]any{
		"ok":         true,
		"action":     action,
		"status":     status,
		"mode":       "os_service",
		"service":    svcName,
		"pid":        pid,
		"descriptor": desc,
	}, nil
}

func readTailLogLines(logPath string, nLines int) ([]string, int, bool, error) {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, 0, false, nil
		}
		return nil, 0, false, err
	}
	all := []string{}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		all = append(all, sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, 0, true, err
	}
	total := len(all)
	tail := all
	if nLines > 0 && len(tail) > nLines {
		tail = tail[len(tail)-nLines:]
	}
	scrubbed := make([]string, len(tail))
	for i, line := range tail {
		scrubbed[i] = secrets.ScrubText(line)
	}
	return scrubbed, total, true, nil
}

func copyEnv(env map[string]string) map[string]string {
	out := make(map[string]string, len(env))
	for k, v := range env {
		out[k] = v
	}
	return out
}

func mcpArgString(args map[string]any, key string) (string, error) {
	if args == nil {
		return "", nil
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", buserr.New("usage", fmt.Sprintf("%s must be a string", key))
	}
	return strings.TrimSpace(s), nil
}

func mcpArgBool(args map[string]any, key string) (bool, error) {
	if args == nil {
		return false, nil
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return false, nil
	}
	b, ok := raw.(bool)
	if !ok {
		return false, buserr.New("usage", fmt.Sprintf("%s must be a boolean", key))
	}
	return b, nil
}

func mcpArgInt(args map[string]any, key string) (int, bool, error) {
	if args == nil {
		return 0, false, nil
	}
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	switch v := raw.(type) {
	case int:
		return v, true, nil
	case int64:
		return int(v), true, nil
	case float64:
		if v != float64(int(v)) {
			return 0, false, buserr.New("usage", fmt.Sprintf("%s must be an integer", key))
		}
		return int(v), true, nil
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return 0, false, buserr.New("usage", fmt.Sprintf("%s must be an integer", key))
		}
		return int(n), true, nil
	default:
		return 0, false, buserr.New("usage", fmt.Sprintf("%s must be an integer", key))
	}
}

// MCPServiceControl executes OS service + detached fallback lifecycle actions for MCP tool handlers.
func MCPServiceControl(ctx context.Context, cwd string, env map[string]string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	actionRaw, err := mcpArgString(args, "action")
	if err != nil {
		return nil, err
	}
	action := strings.ToLower(actionRaw)
	switch action {
	case "install", "start", "stop", "restart", "uninstall":
	default:
		return nil, buserr.New("usage", "action must be one of install, start, stop, restart, uninstall")
	}

	profile, err := mcpArgString(args, "profile")
	if err != nil {
		return nil, err
	}
	root, err := mcpArgString(args, "root")
	if err != nil {
		return nil, err
	}
	extNATS, err := mcpArgString(args, "external_nats")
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
	noTLS, err := mcpArgBool(args, "no_tls")
	if err != nil {
		return nil, err
	}
	writeProfile, err := mcpArgBool(args, "write_profile")
	if err != nil {
		return nil, err
	}

	opts := Options{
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
		WriteProfile: writeProfile,
	}
	if _, err := resolveServicePaths(&opts); err != nil {
		return nil, err
	}
	return runServiceControl(opts, action, resolveControlHooks(mcpControlHooksOverride))
}

// MCPServiceLogs returns the secret-scrubbed tail of `<root>/logs/service.log` for MCP tool handlers.
func MCPServiceLogs(ctx context.Context, cwd string, env map[string]string, args map[string]any) (any, error) {
	if err := ctx.Err(); err != nil {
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
	nLines := 100
	if rawLines, hasLines, err := mcpArgInt(args, "lines"); err != nil {
		return nil, err
	} else if hasLines {
		nLines = rawLines
	}
	if nLines < 1 {
		nLines = 1
	} else if nLines > 500 {
		nLines = 500
	}

	opts := Options{
		CWD:     cwd,
		Env:     copyEnv(env),
		Profile: profile,
		Root:    root,
	}
	if _, err := resolveServicePaths(&opts); err != nil {
		return nil, err
	}
	logPath := filepath.Join(opts.Root, "logs", "service.log")
	lines, total, _, err := readTailLogLines(logPath, nLines)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"log_file":    logPath,
		"lines":       lines,
		"total_lines": total,
	}, nil
}
