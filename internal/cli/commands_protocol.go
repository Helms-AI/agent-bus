package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/protocol"
)

func init() {
	boolFlagSet["clear-wire"] = true
}

func readBundleJSON(flags ParsedFlags, rt *Runtime, args []string) (map[string]any, error) {
	file := flags.Str("in")
	if file == "" {
		file = flags.Str("file")
	}
	if file == "" {
		file = flags.Str("bundle")
	}
	if file == "" && len(args) > 0 {
		file = args[0]
	}
	if file == "" {
		return nil, buserr.New("usage", "provide a bundle JSON file via --file PATH (or - for stdin)")
	}
	var raw []byte
	var err error
	if file == "-" {
		raw, err = io.ReadAll(rt.Stdin)
	} else {
		raw, err = os.ReadFile(file)
	}
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, buserr.New("usage", "invalid JSON bundle: "+err.Error())
	}
	if b, ok := obj["bundle"].(map[string]any); ok {
		return b, nil
	}
	return obj, nil
}

func cmdProtocol(ctx context.Context, rt *Runtime, rest []string, flags ParsedFlags) error {
	if len(rest) == 0 {
		return buserr.New("usage", "usage: agent-bus protocol <show|reload|versions|export|init|status|compile|validate|publish|switch|rollback|resume>")
	}
	sub := rest[0]
	args := rest[1:]

	switch sub {
	case "compile":
		mdPath := flags.Str("in")
		if mdPath == "" {
			mdPath = flags.Str("markdown")
		}
		if mdPath == "" && len(args) > 0 {
			mdPath = args[0]
		}
		if mdPath == "" {
			return buserr.New("usage", "usage: agent-bus protocol compile --title TITLE --markdown FILE|- [--source markdown|confluence] [--url URL]")
		}
		var mdRaw []byte
		var err error
		if mdPath == "-" {
			mdRaw, err = io.ReadAll(rt.Stdin)
		} else if _, stErr := os.Stat(mdPath); stErr == nil {
			mdRaw, err = os.ReadFile(mdPath)
		} else {
			mdRaw = []byte(mdPath)
		}
		if err != nil {
			return err
		}
		title := flags.Str("title")
		if title == "" {
			title = "Agent Bus Protocol"
		}
		pv := 1
		if flags.Has("page-version") {
			pv, err = flags.PositiveInt("page-version")
			if err != nil {
				return err
			}
		}
		src := flags.Str("source")
		if src == "" {
			src = "markdown"
		}
		var res *protocol.MarkdownCompileResult
		if src == "markdown" {
			res, err = protocol.ParseProtocolMarkdown(string(mdRaw), protocol.MarkdownCompileOptions{
				Title:    title,
				BundleID: flags.Str("id"),
				Source:   map[string]any{"type": "markdown", "ref": "cli", "version": pv, "title": title},
			})
		} else {
			res, err = protocol.CompileConfluencePage(protocol.ConfluenceCompileOptions{
				URL:         flags.Str("url"),
				PageID:      flags.Str("page-id"),
				PageVersion: pv,
				Title:       title,
				BundleID:    flags.Str("id"),
				Markdown:    string(mdRaw),
			})
		}
		if err != nil {
			return err
		}
		if outPath := flags.Str("out"); outPath != "" {
			b, mErr := json.MarshalIndent(res.Bundle, "", "  ")
			if mErr != nil {
				return mErr
			}
			b = append(b, '\n')
			if wErr := os.WriteFile(outPath, b, 0o600); wErr != nil {
				return wErr
			}
		}
		rt.print(flags, res, fmt.Sprintf("compiled bundle id=%s digest=%s rules=%d", res.Bundle.ID, res.Digest, res.RuleCount))
		return nil

	case "validate":
		raw, err := readBundleJSON(flags, rt, args)
		if err != nil {
			return err
		}
		b, err := protocol.ValidateBundle(raw)
		if err != nil {
			return err
		}
		if err := protocol.CheckCapabilities(b); err != nil {
			return err
		}
		dig, err := b.Digest()
		if err != nil {
			return err
		}
		rt.print(flags, map[string]any{"valid": true, "id": b.ID, "digest": dig}, fmt.Sprintf("valid protocol bundle id=%s digest=%s", b.ID, dig))
		return nil
	}

	readOnly := sub == "show" || sub == "versions" || sub == "export" || sub == "status"
	skipIdent := sub == "show" || sub == "versions" || sub == "export"
	bc, err := rt.openBus(ctx, flags, readOnly, true, skipIdent)
	if err != nil {
		return err
	}
	defer func() { _ = bc.Close() }()
	if bc.Protocol == nil {
		return buserr.New("not_found", "protocol runtime unavailable")
	}

	switch sub {
	case "show":
		head, err := bc.Protocol.Registry().Current(ctx)
		if err != nil {
			return err
		}
		rt.print(flags, head, fmt.Sprintf("revision=%s seq=%d id=%s title=%q", head.Revision, head.Sequence, head.Bundle.ID, head.Bundle.Title))
		return nil

	case "reload":
		if _, err := bc.Protocol.Reload(ctx); err != nil {
			return err
		}
		head, err := bc.Protocol.Registry().Current(ctx)
		if err != nil {
			return err
		}
		rt.print(flags, head, fmt.Sprintf("reloaded protocol seq=%d revision=%s", head.Sequence, head.Revision))
		return nil

	case "versions":
		vers, err := bc.Protocol.Registry().Versions(ctx)
		if err != nil {
			return err
		}
		rt.print(flags, vers, fmt.Sprintf("%d revision(s)", len(vers)))
		return nil

	case "export":
		head, err := bc.Protocol.Registry().Current(ctx)
		if err != nil {
			return err
		}
		var page *protocol.RenderedPage
		if flags.Str("source") == "markdown" {
			page = protocol.RenderProtocolMarkdown(head)
		} else {
			page = protocol.RenderProtocolPage(head)
		}
		rt.print(flags, page, page.Markdown)
		return nil

	case "init":
		if bc.Identity == nil || !bc.Identity.Writable {
			return buserr.New("protocol_forbidden", "a writable session must initialize protocol keys")
		}
		protoCfg, _ := bc.Config.Raw["protocol"].(map[string]any)
		res, err := protocol.InitKeys(bc.Config.Root(), protoCfg)
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("initialized publisher keys (fingerprint=%s)", res.Fingerprint))
		return nil

	case "status":
		vers, err := bc.Protocol.Registry().Versions(ctx)
		if err != nil {
			return err
		}
		staged, err := bc.Protocol.Registry().Staged(ctx)
		if err != nil {
			return err
		}
		var active any
		if len(vers) > 0 {
			active = vers[0]
		}
		out := map[string]any{"active": active, "staged": staged}
		if flags.Bool("agents") {
			rcps, err := bc.Protocol.Registry().Receipts(ctx)
			if err != nil {
				return err
			}
			out["agents"] = rcps
		}
		rt.print(flags, out, fmt.Sprintf("%d revision(s), staged=%v", len(vers), staged != nil))
		return nil

	case "publish":
		if bc.Identity == nil || !bc.Identity.Writable {
			return buserr.New("protocol_forbidden", "a writable session must publish protocol changes")
		}
		raw, err := readBundleJSON(flags, rt, args)
		if err != nil {
			return err
		}
		b, err := protocol.ValidateBundle(raw)
		if err != nil {
			return err
		}
		if err := protocol.CheckCapabilities(b); err != nil {
			return err
		}
		expRev := flags.Str("expected-revision")
		if expRev == "" {
			expRev = flags.Str("expected")
		}
		if expRev == "" {
			head, err := bc.Protocol.Registry().Current(ctx)
			if err != nil {
				return err
			}
			expRev = head.Revision
		}
		rec, err := bc.Protocol.Registry().Publish(ctx, b, protocol.PublishOptions{
			Actor:            bc.Principal,
			ExpectedRevision: expRev,
		})
		if err != nil {
			return err
		}
		rt.print(flags, rec, fmt.Sprintf("published protocol seq=%d revision=%s", rec.Sequence, rec.Revision))
		return nil

	case "switch":
		if bc.Identity == nil || !bc.Identity.Writable {
			return buserr.New("protocol_forbidden", "a writable session must switch protocol routes or wire codec")
		}
		hasWire := flags.Has("wire")
		clearWire := flags.Bool("clear-wire")
		if hasWire || clearWire {
			if hasWire && clearWire {
				return buserr.New("usage", "cannot combine --wire with --clear-wire")
			}
			if flags.Bool("clear") || flags.Has("routes") || len(args) > 0 {
				return buserr.New("usage", "cannot combine --wire/--clear-wire with route arguments or --clear")
			}
			wireVal := strings.ToLower(strings.TrimSpace(flags.Str("wire")))
			if hasWire && wireVal == "" {
				return buserr.New("usage", "usage: agent-bus protocol switch --wire <protobuf-v2|json-v1|auto> | --clear-wire")
			}
			expRev := flags.Str("expected-revision")
			if expRev == "" {
				expRev = flags.Str("expected")
			}
			reg := bc.Registry
			if reg == nil {
				reg = bc.Protocol.Registry()
			}
			rec, err := reg.SwitchWireCodec(ctx, wireVal, clearWire, protocol.PublishOptions{
				Actor:            bc.Principal,
				ExpectedRevision: expRev,
			})
			if err != nil {
				return err
			}
			wireOut := rec.Bundle.WireCodec
			if wireOut == "" {
				wireOut = "cleared"
			}
			rt.print(flags, rec, fmt.Sprintf("switched wire_codec -> %s (seq=%d revision=%s)", wireOut, rec.Sequence, rec.Revision))
			return nil
		}
		head, err := bc.Protocol.Registry().Current(ctx)
		if err != nil {
			return err
		}
		nextB := head.Bundle.Clone()
		if !slices.Contains(nextB.Capabilities, "routes-v1") {
			nextB.Capabilities = append(nextB.Capabilities, "routes-v1")
		}
		if flags.Bool("clear") {
			nextB.Routes = nil
		} else {
			routes := args
			if flags.Has("routes") {
				routes = flags.CSV("routes")
			}
			if len(routes) == 0 {
				return buserr.New("usage", "usage: agent-bus protocol switch <route...> | --clear | --wire <protobuf-v2|json-v1|auto> | --clear-wire")
			}
			nextB.Routes = routes
		}
		expRev := flags.Str("expected-revision")
		if expRev == "" {
			expRev = flags.Str("expected")
		}
		if expRev == "" {
			expRev = head.Revision
		}
		rec, err := bc.Protocol.Registry().Publish(ctx, nextB, protocol.PublishOptions{
			Actor:            bc.Principal,
			ExpectedRevision: expRev,
		})
		if err != nil {
			return err
		}
		rt.print(flags, rec, fmt.Sprintf("switched routes -> %v (revision=%s)", rec.Bundle.Routes, rec.Revision))
		return nil

	case "rollback":
		if bc.Identity == nil || !bc.Identity.Writable {
			return buserr.New("protocol_forbidden", "a writable session must rollback protocol changes")
		}
		targetRev := flags.Str("revision")
		if targetRev == "" {
			targetRev = flags.Str("to")
		}
		if targetRev == "" && len(args) > 0 {
			targetRev = args[0]
		}
		if targetRev == "" {
			return buserr.New("usage", "usage: agent-bus protocol rollback <revision>")
		}
		expRev := flags.Str("expected-revision")
		if expRev == "" {
			expRev = flags.Str("expected")
		}
		if expRev == "" {
			head, err := bc.Protocol.Registry().Current(ctx)
			if err != nil {
				return err
			}
			expRev = head.Revision
		}
		rec, err := bc.Protocol.Registry().Rollback(ctx, targetRev, protocol.PublishOptions{
			Actor:            bc.Principal,
			ExpectedRevision: expRev,
		})
		if err != nil {
			return err
		}
		rt.print(flags, rec, fmt.Sprintf("rolled back -> revision=%s seq=%d", rec.Revision, rec.Sequence))
		return nil

	case "resume":
		if bc.Identity == nil || !bc.Identity.Writable {
			return buserr.New("protocol_forbidden", "a writable session must resume protocol changes")
		}
		expRev := flags.Str("expected-revision")
		if expRev == "" {
			expRev = flags.Str("expected")
		}
		if expRev == "" {
			head, err := bc.Protocol.Registry().Current(ctx)
			if err != nil {
				return err
			}
			expRev = head.Revision
		}
		rec, err := bc.Protocol.Registry().Resume(ctx, protocol.PublishOptions{
			Actor:            bc.Principal,
			ExpectedRevision: expRev,
		})
		if err != nil {
			return err
		}
		rt.print(flags, rec, fmt.Sprintf("resumed protocol revision=%s seq=%d", rec.Revision, rec.Sequence))
		return nil

	default:
		return buserr.New("usage", "unknown protocol subcommand: "+sub)
	}
}
