package config

import (
	stderrors "errors"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/errors"
)

var environmentNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)

// These names change how this process or its children run. They do not select a
// bus or an identity, so a profile may not set them.
var reservedEnvironmentNames = []string{"HOME", "PATH", "SHELL", "NODE_OPTIONS", "USERPROFILE"}

// ProfileEnvironment is the environment a command runs with after its selected
// profile is applied.
type ProfileEnvironment struct {
	Env map[string]string
	// Relocated means the profile chose another configuration file. The profile
	// is then fully applied, and its name must not be resolved again.
	Relocated bool
	// InheritedAgent is the AGENT_BUS_AGENT that stays in force because the
	// selected profile names no agent. Empty when there is nothing to report.
	InheritedAgent string
}

// ApplyProfileEnvironment applies the env block of the profile selected by name
// or by AGENT_BUS_PROFILE. Profile values replace inherited ones, so a session
// profile still works in a shell that carries another session's identity.
// A null value removes an inherited variable. Values never appear in errors.
func ApplyProfileEnvironment(env map[string]string, home, profile string) (ProfileEnvironment, error) {
	result := ProfileEnvironment{Env: env}
	if profile == "" {
		profile = env["AGENT_BUS_PROFILE"]
	}
	if profile == "" {
		return result, nil
	}
	path, err := ProfileConfigPath(DefaultConfigPath(env, home), profile)
	if stderrors.Is(err, ErrProfileNotFound) {
		return result, nil // The command reports it, or creates the profile.
	}
	if err != nil {
		return result, err
	}
	obj, err := readJSONObject(path)
	if err != nil {
		return result, err
	}
	// Naming an agent is a choice, whether in the agent field or the env block.
	// Drop an inherited name so that LoadConfig reads the profile's own.
	if agent, _ := obj["agent"].(string); strings.TrimSpace(agent) != "" && env["AGENT_BUS_AGENT"] != "" {
		env = maps.Clone(env)
		delete(env, "AGENT_BUS_AGENT")
		result.Env = env
	}
	rawBlock, present := obj["env"]
	if !present || rawBlock == nil {
		result.InheritedAgent = env["AGENT_BUS_AGENT"]
		return result, nil
	}
	invalid := func(reason string) error {
		return errors.New("bad_config", fmt.Sprintf("profile %q env: %s", profile, reason))
	}
	block, ok := rawBlock.(map[string]any)
	if !ok {
		return result, invalid("must be an object of names and text values")
	}
	next := maps.Clone(env)
	if next == nil {
		next = map[string]string{}
	}
	for _, name := range slices.Sorted(maps.Keys(block)) {
		if !environmentNameRe.MatchString(name) || slices.Contains(reservedEnvironmentNames, name) ||
			strings.HasPrefix(name, "LD_") || strings.HasPrefix(name, "DYLD_") {
			return result, invalid(fmt.Sprintf("%s cannot be set by a profile", name))
		}
		switch value := block[name].(type) {
		case nil:
			delete(next, name)
		case string:
			if strings.ContainsRune(value, 0) {
				return result, invalid(name + " contains an invalid character")
			}
			if (name == "AGENT_BUS_CONFIG" || name == "AGENT_BUS_ROOT") && value != "" && !filepath.IsAbs(value) {
				value = filepath.Join(filepath.Dir(path), value)
			}
			next[name] = value
		default:
			return result, invalid(name + " must be text or null")
		}
	}
	nested, setsProfile := block["AGENT_BUS_PROFILE"].(string)
	if target, _ := block["AGENT_BUS_CONFIG"].(string); target != "" {
		result.Relocated = true
		if !setsProfile {
			delete(next, "AGENT_BUS_PROFILE")
		}
	} else if setsProfile && nested != profile {
		return result, invalid("AGENT_BUS_PROFILE needs AGENT_BUS_CONFIG in the same block")
	}
	if _, named := block["AGENT_BUS_AGENT"]; !named {
		result.InheritedAgent = next["AGENT_BUS_AGENT"]
	}
	result.Env = next
	return result, nil
}
