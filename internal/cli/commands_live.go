package cli

import (
	"context"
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

func cmdLive(ctx context.Context, rt *Runtime, args []string, flags ParsedFlags) error {
	if len(args) == 0 {
		return buserr.New("usage", "use live serve, allow, list, renew or revoke (see --help)")
	}
	cfg, err := rt.liveConfig(flags)
	if err != nil {
		return err
	}
	passes := live.NewPassStore(cfg.Root(), nil)
	verb, operands := args[0], args[1:]
	want := 0
	if verb == "renew" || verb == "revoke" {
		want = 1
	}
	if len(operands) != want {
		return buserr.New("usage", "unexpected live arguments (see --help)")
	}
	switch verb {
	case "serve":
		return serveLive(ctx, rt, cfg, flags)
	case "allow":
		lifetime, err := passLifetime(flags)
		if err != nil {
			return err
		}
		pass, secret, err := passes.Create(live.PassRequest{Agent: flags.Str("agent"), Rooms: flags.CSV("room"), Direct: flags.Bool("direct"), Lifetime: lifetime})
		if err != nil {
			return err
		}
		return rt.printPass(flags, pass, secret)
	case "renew":
		lifetime, err := passLifetime(flags)
		if err != nil {
			return err
		}
		pass, secret, err := passes.Renew(operands[0], lifetime)
		if err != nil {
			return err
		}
		return rt.printPass(flags, pass, secret)
	case "list":
		all, err := passes.List()
		if err != nil {
			return err
		}
		lines := make([]string, 0, len(all))
		for _, p := range all {
			lines = append(lines, fmt.Sprintf("%s  %s  rooms=%s direct=%t expires=%s", p.ID, p.Agent, strings.Join(p.Rooms, ","), p.Direct, p.ExpiresAt.Format(time.RFC3339)))
		}
		if len(lines) == 0 {
			lines = []string{"No live passes."}
		}
		rt.print(flags, all, strings.Join(lines, "\n"))
		return nil
	case "revoke":
		if err := passes.Revoke(operands[0]); err != nil {
			return err
		}
		rt.print(flags, map[string]string{"revoked": operands[0]}, "Revoked "+operands[0]+".")
		return nil
	default:
		return buserr.New("usage", "use live serve, allow, list, renew or revoke (see --help)")
	}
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

func serveLive(ctx context.Context, rt *Runtime, cfg *config.Config, flags ParsedFlags) error {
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
	env := copyEnv(rt.Env)
	if path := flags.Str("config"); path != "" {
		env["AGENT_BUS_CONFIG"] = path
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return buserr.New("network", err.Error())
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	server := &http.Server{
		Handler: live.NewGateway(live.Options{
			Root:    cfg.Root(),
			Open:    bus.OpenOptions{CWD: rt.CWD, Env: env, Profile: flags.Str("profile"), Scope: flags.Str("scope")},
			Origins: origins,
			Log:     rt.errOut,
		}),
		ReadHeaderTimeout: 5 * time.Second,
		// Shutdown doesn't track WebSockets. The shared context closes them.
		BaseContext: func(net.Listener) context.Context { return ctx },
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
	if cert != "" {
		scheme = "wss"
	}
	rt.out(fmt.Sprintf("agent-bus live gateway listening on %s://%s%s", scheme, listener.Addr(), live.Path))
	if cert != "" {
		err = server.ServeTLS(listener, cert, key)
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
