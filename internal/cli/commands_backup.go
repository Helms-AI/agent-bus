package cli

import (
	"cmp"
	"context"
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/backup"
	"github.com/Helms-AI/agent-bus/internal/bus"
	"github.com/Helms-AI/agent-bus/internal/config"
	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// backupFlags lists the options of each command. A misspelled one must not pass unnoticed.
var backupFlags = map[string][]string{
	"backup":     {},
	"backups":    {"namespace"},
	"restore":    {"namespace", "snapshot", "key", "into"},
	"backup-key": {},
}

func cmdBackup(ctx context.Context, rt *Runtime, verb string, args []string, flags ParsedFlags) error {
	want := 0
	if verb == "backup-key" {
		want = 1
	}
	if len(args) != want {
		return buserr.New("usage", "usage: agent-bus nats <backup | backups | backup-key FILE | restore --key FILE --into FOLDER [--snapshot NAME]>")
	}
	for name := range flags.Explicit {
		if !slices.Contains([]string{"json", "config", "profile", "scope"}, name) && !slices.Contains(backupFlags[verb], name) {
			return buserr.New("usage", "nats "+verb+" has no option --"+name)
		}
	}
	if verb == "backup-key" {
		return makeBackupKey(rt, args[0], flags)
	}
	cfg, err := rt.liveConfig(flags)
	if err != nil {
		return err
	}
	to, err := backup.FromConfig(cfg.Raw, rt.Env)
	if err != nil {
		return err
	}
	client, hasNATS := natsClientConfig(cfg)
	namespace := cmp.Or(flags.Str("namespace"), client.Namespace, natsutil.DefaultNamespace)
	switch verb {
	case "backup":
		if !hasNATS {
			return buserr.New("bad_config", "no NATS adapter configured")
		}
		if desc := bus.ReadServiceDescriptor(cfg.Root()); desc["mode"] != "embedded" || desc["running"] != true {
			return buserr.New("bad_config", "run this where Agent Bus runs with its built-in NATS server. For your own NATS server, use that server's backup")
		}
		js, err := natsutil.OpenJetStream(ctx, client, rt.Env)
		if err != nil {
			return err
		}
		defer js.Close()
		res, err := backup.Make(ctx, to, backup.Source{Conn: js.Conn, Namespace: namespace, Root: cfg.Root(), Skip: localStores(cfg), Settings: settingsFiles(cfg)})
		if err != nil {
			return err
		}
		rt.print(flags, res, fmt.Sprintf("Saved %d new messages from %d addresses.\nSnapshot: %s", res.NewMessages, res.Folders, res.Snapshot))
		return nil
	case "backups":
		list, err := backup.List(ctx, to.Store, namespace)
		if err != nil {
			return err
		}
		rt.print(flags, map[string]any{"snapshots": append([]string{}, list...)}, cmp.Or(strings.Join(list, "\n"), "No backups yet."))
		return nil
	}
	if flags.Str("key") == "" || flags.Str("into") == "" {
		return buserr.New("usage", "nats restore needs --key FILE and --into FOLDER")
	}
	private, err := os.ReadFile(rt.path(flags.Str("key")))
	if err != nil {
		return buserr.Wrap("bad_config", "read the private key", err)
	}
	res, err := backup.Restore(ctx, to.Store, namespace, flags.Str("snapshot"), string(private), rt.path(flags.Str("into")))
	if err != nil {
		return err
	}
	rt.print(flags, res, fmt.Sprintf("Restored %d messages, %d other streams and %d files from %s into %s.", res.Messages, res.Streams, res.Files, res.MadeAt, res.Folder))
	return nil
}

func (rt *Runtime) path(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	return filepath.Join(rt.CWD, name)
}

func natsClientConfig(cfg *config.Config) (natsutil.ClientConfig, bool) {
	adapters, _ := cfg.Raw["adapters"].(map[string]any)
	for name, v := range adapters {
		m, _ := v.(map[string]any)
		kind, _ := m["type"].(string)
		if m != nil && cmp.Or(kind, name) == "nats" {
			return natsutil.ClientConfigFromMap(m), true
		}
	}
	return natsutil.ClientConfig{}, false
}

// localStores returns the folders that hold saved files, so that a backup never copies itself.
func localStores(cfg *config.Config) []string {
	var folders []string
	stores, _ := cfg.Raw["storage"].(map[string]any)
	for _, v := range stores {
		m, _ := v.(map[string]any)
		if folder, _ := m["path"].(string); folder != "" {
			folders = append(folders, filepath.Clean(folder))
		}
	}
	return folders
}

func settingsFiles(cfg *config.Config) []string {
	var files []string
	for _, source := range cfg.Sources {
		if info, err := os.Stat(source); err == nil && info.Mode().IsRegular() {
			files = append(files, source)
		}
	}
	return files
}

func makeBackupKey(rt *Runtime, name string, flags ParsedFlags) error {
	private, public, err := backup.NewKey()
	if err != nil {
		return err
	}
	file := rt.path(name)
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if stderrors.Is(err, fs.ErrExist) {
		return buserr.New("bad_config", "this file exists already, and it may hold the key to older backups: "+file)
	}
	if err != nil {
		return buserr.Wrap("bad_config", "write the private key", err)
	}
	_, err = f.WriteString(private + "\n")
	if cErr := f.Close(); err == nil {
		err = cErr
	}
	if err != nil {
		return buserr.Wrap("bad_config", "write the private key", err)
	}
	rt.print(flags, map[string]string{"public_key": public, "private_key_file": file},
		"Private key: "+file+"\nWithout it, nobody can open your backups. Keep two copies, away from this computer.\n\nPut this in the backup settings as public_key:\n"+public)
	return nil
}
