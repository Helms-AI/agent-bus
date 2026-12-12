package cli

import (
	"context"
	"fmt"
	"strings"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

func cmdPickup(ctx context.Context, rt *Runtime, flags ParsedFlags) error {
	for name := range flags.Explicit {
		switch name {
		case "json":
			continue
		case "profile", "trust-server", "password-env", "config":
			if len(flags.Strs(name)) == 1 && flags.Str(name) != "" {
				continue
			}
		}
		return buserr.New("usage", "unexpected, empty or repeated invite pickup option")
	}
	opts := invitation.CheckOptions{Profile: flags.Str("profile"), TrustServer: flags.Str("trust-server"), PasswordEnv: flags.Str("password-env")}
	if opts.Profile == "" || opts.TrustServer == "" || opts.PasswordEnv == "" {
		return buserr.New("usage", "invite pickup requires --profile NAME --trust-server tls://HOST:PORT --password-env NAME")
	}
	env := copyEnv(rt.Env)
	if flags.Has("config") {
		env["AGENT_BUS_CONFIG"] = invitePath(rt.CWD, flags.Str("config"))
	}
	res, err := invitation.Pickup(ctx, env, opts)
	if err != nil {
		return err
	}
	rt.print(flags, res, fmt.Sprintf("Credential ready for %s in %s. Reused existing file: %t.\n%s", res.Profile, res.CredentialFile, res.Reused, strings.Join(res.NextSteps, "\n")))
	return nil
}
