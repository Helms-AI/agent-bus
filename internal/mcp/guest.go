package mcp

import (
	"context"
	"path/filepath"

	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/invitation"
)

type guestInput struct {
	Invitation string `json:"invitation"`
	bus.GuestAcceptance
}

// A chat client can select a trusted CA by filename only. The host controls
// the configuration directory, and readCA rejects links and non-PEM inputs.
func invitationCA(env map[string]string, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	if !filepath.IsLocal(name) || !invitation.CAName.MatchString(name) {
		return "", buserr.New("usage", "expected a local CA filename")
	}
	userConfig, err := config.TargetUserConfigPath(env, "")
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(userConfig), name), nil
}

func guestHandler(opts ServerOptions) func(context.Context, map[string]string, guestInput) (invitation.GuestResult, error) {
	return func(ctx context.Context, env map[string]string, input guestInput) (invitation.GuestResult, error) {
		doc, err := invitation.Parse([]byte(input.Invitation))
		if err != nil {
			return invitation.GuestResult{}, err
		}
		env = resolvedConfigEnv(opts.CWD, env)
		input.CAFile, err = invitationCA(env, input.CAFile)
		if err != nil {
			return invitation.GuestResult{}, err
		}
		return bus.AcceptGuest(ctx, opts.CWD, env, doc, input.GuestAcceptance)
	}
}
