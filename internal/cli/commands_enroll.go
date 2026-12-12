package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/ryanhelms/agent-bus/internal/adapters"
	"github.com/ryanhelms/agent-bus/internal/bus"
	"github.com/ryanhelms/agent-bus/internal/config"
	"github.com/ryanhelms/agent-bus/internal/enroll"
	buserr "github.com/ryanhelms/agent-bus/internal/errors"
	"github.com/ryanhelms/agent-bus/internal/secrets"
)

func readEnrollSource(rt *Runtime, src string) (string, error) {
	if src == "-" {
		b, err := io.ReadAll(io.LimitReader(rt.Stdin, enroll.MaxInputBytes+1))
		if err != nil {
			return "", err
		}
		if len(b) > enroll.MaxInputBytes {
			return "", buserr.New("blob_too_large", fmt.Sprintf("the input is over %d bytes: paste only the enrollment line", enroll.MaxInputBytes))
		}
		return string(b), nil
	}
	if len(src) < 1024 && !strings.Contains(src, "\n") {
		if st, err := os.Stat(src); err == nil && !st.IsDir() {
			if st.Size() > enroll.MaxInputBytes {
				return "", buserr.New("blob_too_large", fmt.Sprintf("%s is over %d bytes: paste only the enrollment line", src, enroll.MaxInputBytes))
			}
			b, err := os.ReadFile(src)
			if err != nil {
				return "", err
			}
			return string(b), nil
		}
	}
	return src, nil
}

func writeEnrollBlob(rt *Runtime, dest, line string) error {
	if dest == "-" {
		rt.rawOut(line)
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return err
	}
	return os.WriteFile(dest, []byte(line+"\n"), 0o600)
}

func openEnroller(ctx context.Context, rt *Runtime, flags ParsedFlags, readOnly, offline bool) (*enroll.Enroller, *bus.Context, error) {
	if err := validateConfigSelectors(flags); err != nil {
		return nil, nil, err
	}
	bc, err := rt.openBusMode(ctx, flags, readOnly, false, false, offline)
	if err != nil {
		return nil, nil, err
	}
	credStore, err := enroll.OpenStore(enroll.OpenStoreOptions{
		Env:  bc.Env,
		Home: bc.Env["HOME"],
	})
	if err != nil {
		_ = bc.Close()
		return nil, nil, err
	}
	baseCfg, err := config.TargetUserConfigPath(bc.Env, "")
	if err != nil {
		_ = bc.Close()
		return nil, nil, err
	}
	userCfg := baseCfg
	if bc.Config.Profile != "" {
		userCfg, err = config.ProfileConfigPath(baseCfg, bc.Config.Profile)
		if err != nil {
			_ = bc.Close()
			return nil, nil, err
		}
		if info, err := os.Lstat(userCfg); err != nil || !info.Mode().IsRegular() {
			_ = bc.Close()
			return nil, nil, buserr.New("bad_config", "enrollment requires a regular profile file")
		}
	}
	regPath := filepath.Join(filepath.Dir(userCfg), "registry.json")
	if rf, _ := bc.Config.Raw["registry_file"].(string); rf != "" {
		regPath = rf
	}
	if filepath.Clean(regPath) == filepath.Clean(userCfg) || filepath.Clean(regPath) == filepath.Clean(baseCfg) {
		_ = bc.Close()
		return nil, nil, buserr.New("bad_config", "the registry must be separate from the configuration")
	}
	var projFiles []string
	for _, s := range bc.Config.Sources {
		if s != userCfg && s != baseCfg && s != regPath {
			projFiles = append(projFiles, s)
		}
	}
	approverKeys := map[string][]string{}
	if reg, _ := bc.Config.Raw["registry"].(map[string]any); reg != nil {
		if agents, _ := reg["agents"].(map[string]any); agents != nil {
			for ag, rawEnt := range agents {
				if ent, _ := rawEnt.(map[string]any); ent != nil {
					if keys, ok := ent["approver_keys"].([]any); ok {
						for _, k := range keys {
							if ks, _ := k.(string); ks != "" {
								approverKeys[ag] = append(approverKeys[ag], ks)
							}
						}
					}
				}
			}
		}
	}
	if enCfg, _ := bc.Config.Raw["enroll"].(map[string]any); enCfg != nil {
		if akMap, _ := enCfg["approver_keys"].(map[string]any); akMap != nil {
			for ag, rawK := range akMap {
				switch v := rawK.(type) {
				case string:
					if v != "" {
						approverKeys[ag] = append(approverKeys[ag], v)
					}
				case []any:
					for _, k := range v {
						if ks, _ := k.(string); ks != "" {
							approverKeys[ag] = append(approverKeys[ag], ks)
						}
					}
				}
			}
		}
	}

	enr, err := enroll.New(enroll.Options{
		Router:         bc.Router,
		Store:          credStore,
		StateDir:       filepath.Join(bc.Config.Root(), "state"),
		RegistryPath:   regPath,
		UserConfigPath: userCfg,
		Env:            bc.Env,
		ProjectFiles:   projFiles,
		ApproverKeys:   approverKeys,
		AdapterFactory: func(name, adType, agent string) (adapters.Adapter, error) {
			return bus.AdapterFactory(bc.Config, bc.Env, name, adType, agent)
		},
	})
	if err != nil {
		_ = bc.Close()
		return nil, nil, err
	}
	return enr, bc, nil
}

func cmdEnroll(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) (int, error) {
	if len(rest) == 0 {
		return ExitUsage, buserr.New("usage", "usage: enroll key|request|pending|approve|accept|revoke|auto-status|auto|auto-release|auto-rule-template|exec")
	}
	sub := rest[0]
	a := rest[1:]

	readOnly := sub == "key" || sub == "pending" || sub == "auto-status" || sub == "auto-rule-template" || sub == "exec"
	offline := sub == "exec" || sub == "key" || sub == "auto-status" || sub == "auto" ||
		(sub == "request" && flags.Has("out") && !flags.Bool("post")) ||
		(sub == "accept" && flags.Has("in"))
	if sub == "auto-rule-template" {
		agent := ""
		if len(a) > 0 {
			agent = a[0]
		}
		if agent == "" {
			return ExitUsage, buserr.New("usage", "usage: enroll auto-rule-template <agent> --identity <source>:<id> [--identity ...] --adapters a,b [--role R] [--expires 90d|DATE]")
		}
		rawIDs := flags.Strs("identity")
		if len(rawIDs) == 0 {
			return ExitUsage, buserr.New("usage", "give at least one --identity <source>:<id>")
		}
		var ids []enroll.AuthIdentity
		for _, r := range rawIDs {
			pid, pErr := enroll.ParseIdentity(r)
			if pErr != nil {
				return ExitUsage, pErr
			}
			ids = append(ids, pid)
		}
		ads := flags.CSV("adapters")
		if len(ads) == 0 {
			return ExitUsage, buserr.New("usage", "give --adapters a,b")
		}
		rule, rErr := enroll.RuleTemplate(agent, ids, ads, flags.Str("role"), flags.Str("expires"), time.Now())
		if rErr != nil {
			return ExitError, rErr
		}
		b, _ := json.Marshal(rule)
		rt.rawOut(string(b))
		return ExitOK, nil
	}

	enr, bc, err := openEnroller(ctx, rt, flags, readOnly, offline)
	if err != nil {
		return ExitError, err
	}
	defer func() { _ = bc.Close() }()

	switch sub {
	case "key":
		info, err := enr.ApproverPublicKey()
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, info, fmt.Sprintf("approver:    %v\npublic_key:  %v\nfingerprint: %v", info["approver"], info["public_key"], info["fingerprint"]))
		return ExitOK, nil

	case "request":
		blobMode := flags.Has("out")
		if flags.Str("out") == "-" && flags.Bool("json") {
			return ExitUsage, buserr.New("usage", "--out - cannot be combined with --json")
		}
		postFlag := !blobMode || flags.Bool("post")
		r, err := enr.Request(ctx, enroll.RequestOptions{
			To:          flags.Str("to"),
			Adapters:    flags.CSV("adapters"),
			Post:        &postFlag,
			Replace:     flags.Bool("replace"),
			ApproverKey: flags.Str("approver-key"),
		})
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		if blobMode {
			blob, _ := r["blob"].(string)
			if wErr := writeEnrollBlob(rt, flags.Str("out"), blob); wErr != nil {
				return ExitError, wErr
			}
		}
		clean := secrets.RedactDeep(r)
		if cm, ok := clean.(map[string]any); ok {
			delete(cm, "blob")
		}
		rt.print(flags, clean, fmt.Sprintf("enrollment requested as %v (fingerprint: %v)", r["agent"], r["words"]))
		return ExitOK, nil

	case "pending":
		list, err := enr.Requests(ctx)
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, list, fmt.Sprintf("%d pending enrollment request(s)", len(list)))
		return ExitOK, nil

	case "approve":
		if flags.Bool("auto") {
			if len(a) > 0 {
				return ExitUsage, buserr.New("usage", "--auto never takes words")
			}
			if !flags.Has("in") || flags.Str("authenticated-as") == "" {
				return ExitUsage, buserr.New("usage", "usage: enroll approve --auto --in FILE|-|TEXT --authenticated-as <source>:<id> [--where TICKET|CHANNEL]")
			}
			if flags.Bool("json") && flags.Str("out") == "-" {
				return ExitUsage, buserr.New("usage", "--json already carries the grant line; drop --out -")
			}
			txt, err := readEnrollSource(rt, flags.Str("in"))
			if err != nil {
				return ExitError, err
			}
			authID, err := enroll.ParseIdentity(flags.Str("authenticated-as"))
			if err != nil {
				return ExitUsage, err
			}
			maxB := 0
			if flags.Has("max-bytes") {
				maxB, err = flags.PositiveInt("max-bytes")
				if err != nil {
					return ExitUsage, err
				}
			}
			var postedPtr *string
			if flags.Has("posted-at") {
				pa := flags.Str("posted-at")
				postedPtr = &pa
			}
			r, err := enr.AutoApprove(ctx, enroll.AutoApproveOptions{
				Request:      txt,
				Identity:     &authID,
				Where:        flags.Str("where"),
				PostedAt:     postedPtr,
				MaxBlobBytes: maxB,
			})
			if err != nil {
				return buserr.Classify(err).CLIExit, err
			}
			if flags.Has("out") {
				blob, _ := r["blob"].(string)
				if wErr := writeEnrollBlob(rt, flags.Str("out"), blob); wErr != nil {
					return ExitError, wErr
				}
			}
			if !flags.Has("out") && !flags.Bool("json") {
				blob, _ := r["blob"].(string)
				rt.rawOut(blob)
			}
			cleanAny := secrets.RedactDeep(r)
			if cleanMap, ok := cleanAny.(map[string]any); ok {
				cleanMap["ok"] = true
				if bStr, ok := r["blob"].(string); ok && bStr != "" {
					cleanMap["grant"] = bStr
				}
				if hStr, ok := r["hash"].(string); ok && hStr != "" {
					cleanMap["fingerprint"] = hStr
				}
				if expStr, ok := r["expires_at"].(string); ok && expStr != "" {
					cleanMap["grant_expires"] = expStr
				}
				cleanMap["authenticated_as"] = authID.Source + ":" + authID.ID
				if am, ok := r["auto"].(map[string]any); ok && am["rule"] != nil {
					cleanMap["rule"] = am["rule"]
				}
			}
			rt.print(flags, cleanAny, fmt.Sprintf("approved %v under standing rule", r["agent"]))
			return ExitOK, nil
		}

		var pastedPtr *string
		if flags.Has("in") {
			txt, err := readEnrollSource(rt, flags.Str("in"))
			if err != nil {
				return ExitError, err
			}
			pastedPtr = &txt
		}
		typed := strings.Join(a, " ")
		if pastedPtr != nil && typed == "" {
			seen, iErr := enr.InspectRequest(*pastedPtr)
			if iErr != nil {
				return ExitError, iErr
			}
			return ExitError, buserr.New("confirm_fingerprint", fmt.Sprintf("this request is from %v and carries the fingerprint %v", seen["agent"], seen["words"]))
		}
		if typed == "" {
			return ExitUsage, buserr.New("usage", "usage: enroll approve <fingerprint words> [--in FILE|-|TEXT] [--out FILE|-] [--adapters a,b] [--role R]")
		}
		dest := flags.Str("out")
		hasDest := flags.Has("out")
		if !hasDest && pastedPtr != nil {
			dest = "-"
			hasDest = true
		}
		if dest == "-" && flags.Bool("json") {
			return ExitUsage, buserr.New("usage", "--out - cannot be combined with --json")
		}
		maxB := 0
		if flags.Has("max-bytes") {
			maxB, err = flags.PositiveInt("max-bytes")
			if err != nil {
				return ExitUsage, err
			}
		}
		var postPtr *bool
		if flags.Bool("post") {
			b := true
			postPtr = &b
		} else if pastedPtr != nil {
			b := false
			postPtr = &b
		}
		r, err := enr.Approve(ctx, typed, enroll.ApproveOptions{
			Adapters:     flags.CSV("adapters"),
			Role:         flags.Str("role"),
			MaySend:      flags.CSV("may-send"),
			Ticket:       flags.Str("thread"),
			Force:        flags.Bool("force"),
			RequestBlob:  pastedPtr,
			Blob:         hasDest,
			Post:         postPtr,
			MaxBlobBytes: maxB,
		})
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		if hasDest {
			blob, _ := r["blob"].(string)
			if wErr := writeEnrollBlob(rt, dest, blob); wErr != nil {
				return ExitError, wErr
			}
		}
		clean := secrets.RedactDeep(r)
		if cm, ok := clean.(map[string]any); ok {
			delete(cm, "blob")
		}
		rt.print(flags, clean, fmt.Sprintf("approved %v (%v)", r["agent"], r["words"]))
		return ExitOK, nil

	case "accept":
		var pastedPtr *string
		if flags.Has("in") {
			txt, err := readEnrollSource(rt, flags.Str("in"))
			if err != nil {
				return ExitError, err
			}
			pastedPtr = &txt
		}
		timeoutS := 0
		if flags.Has("timeout") {
			timeoutS, err = flags.NonnegInt("timeout")
			if err != nil {
				return ExitUsage, err
			}
		}
		deadline := time.Now()
		if timeoutS > 0 && pastedPtr == nil {
			deadline = time.Now().Add(time.Duration(timeoutS) * time.Second)
		}
		for {
			r, err := enr.Accept(ctx, enroll.AcceptOptions{
				Blob:        pastedPtr,
				ApproverKey: flags.Str("approver-key"),
			})
			if err != nil {
				return buserr.Classify(err).CLIExit, err
			}
			if r != nil {
				cleanAny := secrets.RedactDeep(r)
				if cm, ok := cleanAny.(map[string]any); ok {
					cm["ok"] = true
				}
				rt.print(flags, cleanAny, fmt.Sprintf("enrolled %v (approved by %v)", r["agent"], r["approver"]))
				return ExitOK, nil
			}
			if enr.LastNotice != nil || !time.Now().Before(deadline) {
				code := "no_grant_yet"
				if enr.LastNotice != nil {
					code = "grant_out_of_band"
				}
				rt.print(flags, map[string]any{"ok": false, "code": code, "notice": enr.LastNotice}, "agent-bus: "+code)
				return ExitTimeout, nil
			}
			select {
			case <-ctx.Done():
				return ExitTimeout, ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}

	case "revoke":
		if len(a) == 0 {
			return ExitUsage, buserr.New("usage", "usage: enroll revoke <agent>")
		}
		r, err := enr.Revoke(a[0])
		if err != nil {
			return buserr.Classify(err).CLIExit, err
		}
		rt.print(flags, secrets.RedactDeep(r), fmt.Sprintf("revoked %v", r["agent"]))
		return ExitOK, nil

	case "auto-status":
		st, err := enr.AutoStatus(ctx)
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, st, fmt.Sprintf("auto-status paused=%v", st["paused"]))
		return ExitOK, nil

	case "auto":
		if flags.Bool("pause") == flags.Bool("resume") {
			return ExitUsage, buserr.New("usage", "usage: enroll auto --pause | --resume")
		}
		r, err := enr.SetAutoPaused(flags.Bool("pause"))
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, r, fmt.Sprintf("automatic approval paused=%v", r["paused"]))
		return ExitOK, nil

	case "auto-release":
		if len(a) == 0 {
			return ExitUsage, buserr.New("usage", "usage: enroll auto-release <agent>")
		}
		r, err := enr.AutoRelease(a[0])
		if err != nil {
			return ExitError, err
		}
		rt.print(flags, r, fmt.Sprintf("released standing hold for %v", a[0]))
		return ExitOK, nil

	case "exec":
		if len(a) == 0 {
			return ExitUsage, buserr.New("usage", "usage: enroll exec -- <command> [args...]")
		}
		extra, err := enr.CredentialEnv()
		if err != nil {
			return ExitError, err
		}
		cmd := exec.CommandContext(ctx, a[0], a[1:]...)
		cmd.Stdout = rt.Stdout
		cmd.Stderr = rt.Stderr
		cmd.Stdin = rt.Stdin
		mergedEnv := os.Environ()
		for k, v := range extra {
			mergedEnv = append(mergedEnv, k+"="+v)
		}
		cmd.Env = mergedEnv
		if err := cmd.Run(); err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				return exitErr.ExitCode(), nil
			}
			return ExitError, buserr.Wrap("exec_failed", "cannot run "+a[0], err)
		}
		return ExitOK, nil

	default:
		return ExitUsage, buserr.New("usage", "unknown enroll subcommand: "+sub)
	}
}
