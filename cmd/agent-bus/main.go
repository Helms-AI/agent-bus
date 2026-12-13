package main

import (
	"context"
	"os"

	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/service"
	"github.com/Helms-AI/agent-bus/internal/updater"
)

func main() {
	os.Exit(cli.Run(context.Background(), os.Args[1:], cli.Runtime{
		ServiceHandler:      service.CLIHandler,
		UpdateHandler:       updater.CLIHandler,
		SetupHandler:        service.SetupCLIHandler,
		MCPSetupFn:          service.MCPSetup,
		MCPServiceControlFn: service.MCPServiceControl,
		MCPServiceLogsFn:    service.MCPServiceLogs,
		MCPUpdateCheckFn:    updater.MCPUpdateCheck,
		MCPUpdateApplyFn:    updater.MCPUpdateApply,
	}))
}
