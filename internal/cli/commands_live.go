package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/live"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/tlsutil"
)

const (
	defaultLiveListen   = "127.0.0.1:4480"
	defaultPassLifetime = 24 * time.Hour
)

// issuedPass is printed once. The secret can't be read back from the store.
type issuedPass struct {
	live.Pass
	Secret string `json:"pass"`
}

type liveRevokeResult struct {
	Revoked string `json:"revoked"`
}

func cmdLive(ctx context.Context, rt *Runtime, args []string, flags ParsedFlags) error {
	if len(args) == 0 {
		return buserr.New("usage", "use live serve, allow, list, renew, revoke or migrate (see --help)")
	}
	cfg, err := rt.liveConfig(flags)
	if err != nil {
		return err
	}
	verb, operands := args[0], args[1:]
	want := 0
	if verb == "renew" || verb == "revoke" {
		want = 1
	}
	if len(operands) != want {
		return buserr.New("usage", "unexpected live arguments (see --help)")
	}
	if verb == "migrate" {
		return migrateLive(ctx, rt, cfg, flags)
	}

	env := copyEnv(rt.Env)
	if path := flags.Str("config"); path != "" {
		env["AGENT_BUS_CONFIG"] = path
	}
	passes, journals, cleanup, err := openLiveStores(ctx, cfg, env, flags.Str("store"))
	if err != nil {
		return err
	}
	defer cleanup()

	switch verb {
	case "serve":
		return serveLive(ctx, rt, cfg, env, flags, passes, journals)
	case "allow":
		lifetime, err := passLifetime(flags)
		if err != nil {
			return err
		}
		role, err := live.NormalizePassRole(flags.Str("role"))
		if err != nil {
			return err
		}
		pass, secret, err := passes.Create(ctx, live.PassRequest{
			Role:         role,
			Agent:        flags.Str("agent"),
			Rooms:        flags.CSV("room"),
			Direct:       flags.Bool("direct"),
			ProxySubject: flags.Str("proxy-subject"),
			Lifetime:     lifetime,
		})
		if err != nil {
			return err
		}
		return rt.printPass(flags, pass, secret)
	case "renew":
		lifetime, err := passLifetime(flags)
		if err != nil {
			return err
		}
		pass, secret, err := passes.Renew(ctx, operands[0], lifetime)
		if err != nil {
			return err
		}
		return rt.printPass(flags, pass, secret)
	case "list":
		all, err := passes.List(ctx)
		if err != nil {
			return err
		}
		lines := make([]string, 0, len(all))
		for _, p := range all {
			line := fmt.Sprintf("%s  %s  role=%s rooms=%s direct=%t expires=%s", p.ID, p.Agent, p.EffectiveRole(), strings.Join(p.Rooms, ","), p.Direct, p.ExpiresAt.Format(time.RFC3339))
			if p.ProxySubject != "" {
				line += " proxy_subject=" + p.ProxySubject
			}
			lines = append(lines, line)
		}
		if len(lines) == 0 {
			lines = []string{"No live passes."}
		}
		rt.print(flags, all, strings.Join(lines, "\n"))
		return nil
	case "revoke":
		if err := passes.Revoke(ctx, operands[0]); err != nil {
			return err
		}
		rt.print(flags, liveRevokeResult{Revoked: operands[0]}, "Revoked "+operands[0]+".")
		return nil
	default:
		return buserr.New("usage", "use live serve, allow, list, renew, revoke or migrate (see --help)")
	}
}

func openLiveStores(ctx context.Context, cfg *config.Config, env map[string]string, mode string) (live.PassRepository, live.JournalOpener, func(), error) {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		mode = "auto"
	}
	switch mode {
	case "local":
		return live.NewFilePassStore(cfg.Root(), nil), live.NewFileJournalOpener(cfg.Root()), func() {}, nil
	case "auto", "nats":
	default:
		return nil, nil, nil, buserr.New("usage", "--store must be auto, local, or nats")
	}

	cc, hasNats := natsClientConfig(cfg)
	usesNats := slices.Contains(cfg.Routes(), "nats")
	if mode == "auto" && (!hasNats || !usesNats) {
		return live.NewFilePassStore(cfg.Root(), nil), live.NewFileJournalOpener(cfg.Root()), func() {}, nil
	}
	if mode == "nats" && !hasNats {
		return nil, nil, nil, buserr.New("bad_config", "NATS adapter is not configured for --store nats")
	}

	dialCtx := ctx
	var cancel context.CancelFunc
	if mode == "auto" {
		dialCtx, cancel = context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
	}
	js, err := natsutil.OpenJetStream(dialCtx, cc, env)
	if err != nil {
		if mode == "auto" {
			return live.NewFilePassStore(cfg.Root(), nil), live.NewFileJournalOpener(cfg.Root()), func() {}, nil
		}
		return nil, nil, nil, err
	}
	kvPasses, err := live.OpenKVPassStore(dialCtx, js, cc.Namespace, cc.Provision, nil)
	if err != nil {
		js.Close()
		if mode == "auto" {
			return live.NewFilePassStore(cfg.Root(), nil), live.NewFileJournalOpener(cfg.Root()), func() {}, nil
		}
		return nil, nil, nil, err
	}
	kvJournals, err := live.OpenKVJournalOpener(dialCtx, js, cc.Namespace, cc.Provision)
	if err != nil {
		js.Close()
		if mode == "auto" {
			return live.NewFilePassStore(cfg.Root(), nil), live.NewFileJournalOpener(cfg.Root()), func() {}, nil
		}
		return nil, nil, nil, err
	}
	return kvPasses, kvJournals, js.Close, nil
}

func migrateLive(ctx context.Context, rt *Runtime, cfg *config.Config, flags ParsedFlags) error {
	target := strings.ToLower(strings.TrimSpace(flags.Str("to")))
	if target != "nats" {
		return buserr.New("usage", "use live migrate --to nats")
	}
	cc, ok := natsClientConfig(cfg)
	if !ok {
		return buserr.New("bad_config", "NATS adapter is not configured for live migrate --to nats")
	}
	env := copyEnv(rt.Env)
	if path := flags.Str("config"); path != "" {
		env["AGENT_BUS_CONFIG"] = path
	}
	js, err := natsutil.OpenJetStream(ctx, cc, env)
	if err != nil {
		return err
	}
	defer js.Close()

	kvPasses, err := live.OpenKVPassStore(ctx, js, cc.Namespace, true, nil)
	if err != nil {
		return err
	}
	kvJournals, err := live.OpenKVJournalOpener(ctx, js, cc.Namespace, true)
	if err != nil {
		return err
	}
	res, err := live.MigrateLocalToKV(ctx, cfg.Root(), kvPasses, kvJournals)
	if err != nil {
		return err
	}
	rt.print(flags, res, fmt.Sprintf("Migrated %d passes (%d skipped) and %d journals (%d skipped) to NATS KV.", res.PassesMigrated, res.PassesSkipped, res.JournalsMigrated, res.JournalsSkipped))
	return nil
}

func (rt *Runtime) liveConfig(flags ParsedFlags) (*config.Config, error) {
	env := copyEnv(rt.Env)
	if path := flags.Str("config"); path != "" {
		env["AGENT_BUS_CONFIG"] = path
	}
	return config.LoadConfig(config.LoadOptions{CWD: rt.CWD, Env: env, Profile: flags.Str("profile"), Scope: flags.Str("scope")})
}

func passLifetime(flags ParsedFlags) (time.Duration, error) {
	if !flags.Has("ttl") {
		return defaultPassLifetime, nil
	}
	d, err := time.ParseDuration(flags.Str("ttl"))
	if err != nil {
		return 0, buserr.New("usage", "--ttl must be a duration such as 12h")
	}
	return d, nil
}

// printPass bypasses output redaction, because showing the secret once to the
// operator is the purpose of the command.
func (rt *Runtime) printPass(flags ParsedFlags, pass live.Pass, text string) error {
	if !flags.Bool("json") {
		rt.rawOut(fmt.Sprintf("Pass for %s, ID %s, valid until %s. It is shown only once:\n%s", pass.Agent, pass.ID, pass.ExpiresAt.Format(time.RFC3339), text))
		return nil
	}
	raw, err := json.Marshal(issuedPass{Pass: pass, Secret: text})
	if err != nil {
		return err
	}
	rt.rawOut(string(raw))
	return nil
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func serveLive(ctx context.Context, rt *Runtime, cfg *config.Config, env map[string]string, flags ParsedFlags, passes live.PassRepository, journals live.JournalOpener) error {
	listen := flags.Str("listen")
	if listen == "" {
		listen = defaultLiveListen
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return buserr.New("usage", "--listen must be HOST:PORT")
	}
	cert, key := flags.Str("tls-cert"), flags.Str("tls-key")
	if (cert == "") != (key == "") {
		return buserr.New("usage", "use --tls-cert and --tls-key together")
	}
	if cert == "" && !isLoopback(host) && !flags.Bool("behind-proxy") {
		return buserr.New("usage", "passes need an encrypted connection: add --tls-cert and --tls-key, or --behind-proxy when a proxy handles TLS")
	}
	origins := flags.CSV("allow-origin")
	if slices.Contains(origins, "*") {
		return buserr.New("usage", "--allow-origin needs exact host names")
	}
	behindProxy := flags.Bool("behind-proxy")
	trustCIDRs := flags.CSV("trust-proxy-cidr")
	proxyHeader := strings.TrimSpace(flags.Str("proxy-user-header"))
	if proxyHeader != "" && (!behindProxy || len(trustCIDRs) == 0) {
		return buserr.New("usage", "--proxy-user-header requires both --behind-proxy and --trust-proxy-cidr")
	}
	if len(trustCIDRs) > 0 {
		if _, err := live.NewProxyChannelBinder(trustCIDRs, proxyHeader); err != nil {
			return err
		}
	}
	var reloader *tlsutil.CertReloader
	if cert != "" {
		reloader, err = tlsutil.NewCertReloader(cert, key, func(reloadErr error) {
			rt.errOut(fmt.Sprintf("tls cert reload failed (keeping previous certificate): %v", reloadErr))
		})
		if err != nil {
			return buserr.New("network", err.Error())
		}
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return buserr.New("network", err.Error())
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	server := &http.Server{
		Handler: live.NewGateway(live.Options{
			Root:            cfg.Root(),
			Open:            bus.OpenOptions{CWD: rt.CWD, Env: env, Profile: flags.Str("profile"), Scope: flags.Str("scope")},
			Passes:          passes,
			Journals:        journals,
			Origins:         origins,
			BehindProxy:     behindProxy,
			TrustProxyCIDRs: trustCIDRs,
			ProxyUserHeader: proxyHeader,
			Log:             rt.errOut,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		// Shutdown doesn't track WebSockets. The shared context closes them.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	if reloader != nil {
		server.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		}
		reloader.Start(ctx)
		watchReloadSignal(ctx, func() { _ = reloader.Reload() })
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		grace, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(grace)
	}()
	scheme := "ws"
	if reloader != nil {
		scheme = "wss"
	}
	rt.out(fmt.Sprintf("agent-bus live gateway listening on %s://%s%s", scheme, listener.Addr(), live.Path))
	if reloader != nil {
		err = server.ServeTLS(listener, "", "")
	} else {
		err = server.Serve(listener)
	}
	stop()
	<-stopped
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return buserr.New("network", err.Error())
	}
	return nil
}
