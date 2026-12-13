package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/ryanhelms/agent-bus/internal/bus"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/spi"
)

func cmdSPI(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	if len(rest) == 0 {
		return ExitUsage, buserr.New("usage", "usage: agent-bus spi <exec|serve|watch-events|register|unregister|status>")
	}
	runEnv := copyEnv(rt.Env)
	sub := rest[0]
	if sub == "exec" || sub == "serve" {
		var err error
		ctx, err = bindHostSession(ctx, runEnv, flags)
		if err != nil {
			return ExitUsage, err
		}
	} else if cfg := flags.Str("config"); cfg != "" {
		runEnv["AGENT_BUS_CONFIG"] = cfg
	}
	switch sub {
	case "exec":
		handler := bus.NewMultiContractSPIHandler(bus.SPIProviderOptions{
			CWD:       rt.CWD,
			Env:       runEnv,
			Profile:   flags.Str("profile"),
			Transport: "exec",
		})
		scanner := bufio.NewScanner(rt.Stdin)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" {
				continue
			}
			var req spi.WireRequestEnvelope
			var resp spi.RawWireResponse
			if err := json.Unmarshal([]byte(line), &req); err != nil {
				resp = spi.RawWireResponse{
					SPI:      spi.SPIVersion,
					ID:       "parse-error",
					OK:       false,
					Provider: "agent-bus",
					Error:    &spi.WireError{Code: spi.ErrInvalidRequest, Message: err.Error()},
				}
			} else {
				resp = handler.HandleEnvelope(ctx, req)
			}
			b, _ := json.Marshal(resp)
			_, _ = fmt.Fprintf(rt.Stdout, "%s\n", b)
		}
		if err := scanner.Err(); err != nil {
			return ExitError, err
		}
		return ExitOK, nil

	case "watch-events":
		return watchSPIEvents(ctx, rt, flags)

	case "serve":
		sockPath := flags.Str("socket")
		if sockPath == "" {
			sockPath = spi.DefaultSocketPath(runEnv)
		}
		if err := bus.ServeSPIUnixSocket(ctx, bus.SPIProviderOptions{
			CWD:     rt.CWD,
			Env:     runEnv,
			Profile: flags.Str("profile"),
		}, sockPath); err != nil {
			return ExitError, err
		}
		return ExitOK, nil

	case "register":
		cmd := flags.Str("command")
		var args []string
		if cmd != "" {
			args = flags.Strs("arg")
		}
		if cmd == "" {
			if exe, err := os.Executable(); err == nil && exe != "" {
				cmd = exe
				args = []string{"spi", "exec"}
			}
		}
		written, err := bus.RegisterDefaultSPIProviders(runEnv, cmd, args, cmd)
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, spi.Registration{OK: true, Files: written}, fmt.Sprintf("registered %d SPI provider descriptor(s)", len(written)))
		return ExitOK, nil

	case "unregister":
		out, err := bus.UnregisterDefaultSPIProviders(runEnv)
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, out, fmt.Sprintf("unregistered %d SPI provider(s)", len(out.Removed)))
		return ExitOK, nil
	case "status":
		out := spi.InspectRegistry(rt.CWD, runEnv)
		rt.print(flags, out, fmt.Sprintf("SPI home: %s", spi.ResolveSPIHome(runEnv)))
		return ExitOK, nil

	default:
		return ExitUsage, buserr.New("usage", "unknown spi subcommand: "+sub)
	}
}
