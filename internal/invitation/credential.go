package invitation

import (
	"maps"
	"path/filepath"
	"slices"
	"sync"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
)

// GuestLookup scopes a stored credential to a single isolated connection pool.
// All adapter, directory, protocol and mailbox connections must use the same
// host, TLS settings, namespace, login, and inbox prefix as the approved file.
func GuestLookup(env map[string]string, cwd, profile string) natsutil.CredentialLookup {
	if path := env["AGENT_BUS_CONFIG"]; path != "" && !filepath.IsAbs(path) {
		env = maps.Clone(env)
		env["AGENT_BUS_CONFIG"] = filepath.Join(cwd, path)
	}
	var load sync.Once
	var approved Connection
	var pw string
	var loadErr error
	return func(cfg natsutil.ClientConfig) (string, error) {
		if !PasswordName.MatchString(cfg.PasswordEnv) {
			return "", nil
		}
		load.Do(func() {
			opts := CheckOptions{Profile: profile, TrustServer: env["AGENT_BUS_INVITE_SERVER"], PasswordEnv: cfg.PasswordEnv}
			doc, err := checkedProfile(env, opts)
			if err != nil {
				loadErr = err
				return
			}
			approved = doc.Mailbox
			if !natsutil.ValidTLSServer(opts.TrustServer) {
				loadErr = buserr.New("bad_config", "invalid guest endpoint")
				return
			}
			pw, loadErr = guestPassword(env, opts, doc)
		})
		if loadErr != nil {
			return "", loadErr
		}
		if !matchesConnection(approved, cfg) {
			return "", buserr.New("bad_config", "connection differs from the approved guest profile")
		}
		return pw, nil
	}
}

func matchesConnection(want Connection, cfg natsutil.ClientConfig) bool {
	return !cfg.Provision && cfg.CredsFile == "" && cfg.UserEnv == "" && cfg.TokenEnv == "" && cfg.Token == "" &&
		cfg.PasswordEnv == want.PasswordEnv && cfg.User == want.User && cfg.Namespace == want.Namespace &&
		cfg.InboxPrefix == want.InboxPrefix && cfg.TLS != nil && *cfg.TLS == want.TLS && want.TLS.CAFile != "" && slices.Equal(cfg.Servers, want.Servers)
}
