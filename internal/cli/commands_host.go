package cli

import (
	"context"

	"github.com/ryanhelms/agent-bus/internal/onboarding/gateway"
	"github.com/ryanhelms/agent-bus/internal/onboarding/host"
)

func cmdHost(ctx context.Context, rt *Runtime, args []string) error {
	if len(args) > 0 && (args[0] == "pair" || args[0] == "gateway") {
		return gateway.Run(ctx, args, rt.Stdout)
	}
	return host.Run(ctx, args)
}
