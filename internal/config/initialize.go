package config

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"

	buserr "github.com/ryanhelms/agent-bus/internal/errors"
)

// InitOptions selects the user-local configuration and initial storage location.
type InitOptions struct {
	CWD     string
	Env     map[string]string
	Profile string
	Agent   string
	Root    string
	Force   bool
}

type initialAdapter struct {
	Type string `json:"type"`
}

type initialConfig struct {
	Agent    string                    `json:"agent"`
	Root     string                    `json:"root"`
	Routes   []string                  `json:"routes"`
	Adapters map[string]initialAdapter `json:"adapters"`
}

type InitResult struct {
	Path    string `json:"path"`
	Created bool   `json:"created"`
	Root    string `json:"root,omitempty"`
	Agent   string `json:"agent,omitempty"`
}

// Initialize publishes a private local profile, preserving existing profiles
// unless the caller has explicitly requested replacement.
func Initialize(opts InitOptions) (InitResult, error) {
	profile := cmp.Or(opts.Profile, opts.Env["AGENT_BUS_PROFILE"])
	cfgPath, err := TargetUserConfigPath(opts.Env, profile)
	if err != nil {
		return InitResult{}, err
	}
	if !filepath.IsAbs(cfgPath) {
		cfgPath = filepath.Join(opts.CWD, cfgPath)
	}
	dir, name, err := openConfigDirectory(cfgPath, profile)
	if err != nil {
		return InitResult{}, err
	}
	defer dir.Close()
	if info, err := dir.Lstat(name); err == nil {
		if !info.Mode().IsRegular() {
			return InitResult{}, buserr.New("bad_config", "configuration must be a regular file")
		}
		if !opts.Force {
			return InitResult{Path: cfgPath}, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return InitResult{}, err
	}
	agent := cmp.Or(opts.Agent, opts.Env["AGENT_BUS_AGENT"], "agent-alpha")
	rootDir := cmp.Or(opts.Root, opts.Env["AGENT_BUS_ROOT"])
	if rootDir == "" {
		home := opts.Env["HOME"]
		if home == "" {
			home, err = os.UserHomeDir()
			if err != nil {
				return InitResult{}, err
			}
		}
		rootDir = DefaultRoot(opts.Env, home)
		if profile != "" {
			rootDir = filepath.Join(rootDir, "profiles", profile)
		}
	}
	if !filepath.IsAbs(rootDir) {
		rootDir = filepath.Join(opts.CWD, rootDir)
	}
	if err := os.MkdirAll(rootDir, 0o700); err != nil {
		return InitResult{}, err
	}
	doc := initialConfig{
		Agent: agent, Root: rootDir, Routes: []string{"local"},
		Adapters: map[string]initialAdapter{"local": {Type: "local"}},
	}
	if err := writeUserConfig(dir, name, doc, opts.Force); err != nil {
		return InitResult{}, err
	}
	return InitResult{Path: cfgPath, Created: true, Root: rootDir, Agent: agent}, nil
}

// openConfigDirectory anchors all named profile operations at the trusted
// user directory. The profiles subdirectory must be a real directory.
func openConfigDirectory(cfgPath, profile string) (*os.Root, string, error) {
	base, name := filepath.Dir(cfgPath), filepath.Base(cfgPath)
	if profile != "" {
		base, name = filepath.Dir(base), filepath.Join("profiles", name)
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, "", err
	}
	dir, err := os.OpenRoot(base)
	if err != nil {
		return nil, "", err
	}
	if profile != "" {
		if err := dir.Mkdir("profiles", 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			dir.Close()
			return nil, "", err
		}
		if info, err := dir.Lstat("profiles"); err != nil || !info.IsDir() {
			dir.Close()
			return nil, "", buserr.New("bad_config", "profiles must be a directory")
		}
	}
	return dir, name, nil
}

func writeUserConfig[T any](dir *os.Root, name string, doc T, force bool) error {
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	// Publish a complete, private file. Link fails if a concurrent writer
	// already created the profile. Rename replaces only the selected entry.
	tmp := filepath.Join(filepath.Dir(name), ".config-"+rand.Text())
	file, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer dir.Remove(tmp)
	_, writeErr := file.Write(append(b, '\n'))
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	if force {
		return dir.Rename(tmp, name)
	}
	return dir.Link(tmp, name)
}
