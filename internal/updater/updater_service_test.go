package updater

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/cli"
	"github.com/Helms-AI/agent-bus/internal/service"
)

func reserveFreeTCPPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve tcp port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestUpdaterDrainRestartZeroDroppedMessages(t *testing.T) {
	nextVer := "2.3.0"
	goodArchive := buildFakeBinaryTarGz(t, nextVer, runtime.GOOS, true)
	fix := startMockGitHubReleases(t, nextVer, goodArchive)
	work, targetBin, env := setupUpdaterTestEnv(t, nextVer)
	root := env["AGENT_BUS_ROOT"]
	env["AGENT_BUS_CREDENTIAL_STORE"] = "file"
	port := reserveFreeTCPPort(t)

	startSvc := func() (context.CancelFunc, <-chan error) {
		ctx, cancel := context.WithCancel(context.Background())
		readyCh := make(chan map[string]any, 1)
		errCh := make(chan error, 1)
		var logBuf bytes.Buffer
		go func() {
			errCh <- service.Run(ctx, service.Options{
				CWD:          work,
				Env:          env,
				Profile:      "updsrv",
				Root:         root,
				Host:         "127.0.0.1",
				Port:         port,
				Namespace:    "updsrvns",
				WriteProfile: true,
				DrainTimeout: 5 * time.Second,
				OnReady: func(desc map[string]any) {
					readyCh <- desc
				},
			}, &logBuf)
		}()
		select {
		case <-readyCh:
		case err := <-errCh:
			t.Fatalf("service exited early: %v logs=%s", err, logBuf.String())
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for service ready logs=%s", logBuf.String())
		}
		return cancel, errCh
	}

	runBus := func(agent string, args ...string) string {
		t.Helper()
		cliEnv := map[string]string{}
		for k, v := range env {
			cliEnv[k] = v
		}
		cliEnv["AGENT_BUS_AGENT"] = agent
		cliEnv["AGENT_BUS_HOST"] = "claude"
		cliEnv["AGENT_BUS_SESSION_ID"] = "upd-" + agent
		var outB, errB bytes.Buffer
		full := append([]string{"--profile", "updsrv"}, args...)
		code := cli.Run(context.Background(), full, cli.Runtime{
			CWD:    work,
			Env:    cliEnv,
			Stdout: &outB,
			Stderr: &errB,
		})
		if code != cli.ExitOK {
			t.Fatalf("cli(%s %v) exit=%d stdout=%s stderr=%s", agent, args, code, outB.String(), errB.String())
		}
		return outB.String()
	}

	cancel1, errCh1 := startSvc()
	defer cancel1()

	_ = runBus("agent-alpha", "identity", "ensure", "--json")
	betaEns := runBus("agent-beta", "identity", "ensure", "--json")
	var betaObj struct {
		Mailbox string `json:"mailbox"`
	}
	_ = json.Unmarshal([]byte(betaEns), &betaObj)

	_ = runBus("agent-alpha", "room", "create", "upd-room", "--ref", "https://example.test/u/1", "--json")
	_ = runBus("agent-alpha", "room", "invite", "upd-room", betaObj.Mailbox, "--json")
	_ = runBus("agent-beta", "room", "join", "upd-room", "--json")

	// Send 4 initial messages prior to drain.
	for i := 1; i <= 4; i++ {
		_ = runBus("agent-alpha", "send", "upd-room", "PROGRESS", fmt.Sprintf("PROJ-%d msg", i), fmt.Sprintf("pre-drain message %d", i), "--json")
	}

	var cancel2 context.CancelFunc
	var errCh2 <-chan error

	res, err := Apply(context.Background(), Options{
		CWD:           work,
		Env:           env,
		TargetBinary:  targetBin,
		APIBaseURL:    fix.server.URL,
		VerifyKeys:    []ed25519.PublicKey{fix.pubKey},
		Force:         true,
		HealthTimeout: 5 * time.Second,
		DrainFn: func(_ context.Context) error {
			// Flush a 5th message right before stopping/draining the service cleanly.
			_ = runBus("agent-alpha", "send", "upd-room", "PROGRESS", "PROJ-5 msg", "in-flight drain message 5", "--json")
			cancel1()
			if sErr := <-errCh1; sErr != nil {
				return sErr
			}
			return nil
		},
		RestartFn: func(_ context.Context) error {
			cancel2, errCh2 = startSvc()
			return nil
		},
		HealthCheckFn: func(_ context.Context) error {
			desc := bus.ReadServiceDescriptor(root)
			if desc["running"] != true || desc["healthy"] != true {
				return fmt.Errorf("restarted service unhealthy: %+v", desc)
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("updater Apply with live service drain failed: %v", err)
	}
	if cancel2 != nil {
		defer func() {
			cancel2()
			<-errCh2
		}()
	}
	if !res.Applied || res.RolledBack {
		t.Fatalf("expected clean applied result, got %+v", res)
	}

	// Send a 6th message on the restarted service & verify ALL 6 messages remain readable with 0 loss.
	_ = runBus("agent-alpha", "send", "upd-room", "READY", "PROJ-6 msg", "post-restart message 6", "--json")

	inboxJSON := runBus("agent-beta", "inbox", "--json")
	var msgs []struct {
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal([]byte(inboxJSON), &msgs); err != nil {
		t.Fatalf("decode inbox: %v (%s)", err, inboxJSON)
	}
	seen := map[string]bool{}
	for _, m := range msgs {
		seen[m.Subject] = true
	}
	for i := 1; i <= 6; i++ {
		subj := fmt.Sprintf("PROJ-%d msg", i)
		if !seen[subj] {
			t.Fatalf("dropped message across drain+swap+restart: missing %q in %s", subj, inboxJSON)
		}
	}
	_ = os.RemoveAll(filepath.Join(root, "tmp-unused"))
}
