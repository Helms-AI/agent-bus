package host

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

type options struct {
	file, as, login, agents, addAgent string
	apply, serve, status, dry         bool
	args                              []string
}

// Status is the credential-free deployment state returned by CLI and MCP.
type Status struct {
	Name      string   `json:"name"`
	State     string   `json:"state"`
	Namespace string   `json:"namespace"`
	Room      string   `json:"room"`
	Owner     string   `json:"owner"`
	Agents    []string `json:"local_agents"`
	Guests    []Guest  `json:"guests"`
	Ready     bool     `json:"ready"`
}

func (s inventory) report(state string, ready bool) Status {
	return Status{Name: s.Host.Name, State: state, Namespace: s.Host.Namespace, Room: s.Host.Room, Owner: s.Host.Owner, Agents: s.Host.LocalAgents, Guests: s.Guests, Ready: ready}
}

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("host", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.file, "config", "", "descriptor")
	f.StringVar(&o.login, "login", "", "remote human")
	f.StringVar(&o.agents, "agents", "", "additional remote agents")
	f.StringVar(&o.addAgent, "add-agent", "", "one new agent for an existing login")
	f.StringVar(&o.as, "as", "", "local actor")
	f.BoolVar(&o.apply, "apply", false, "commit")
	f.BoolVar(&o.serve, "serve", false, "run server")
	f.BoolVar(&o.status, "status", false, "inspect host")
	f.BoolVar(&o.dry, "dry-run", false, "plan")
	f.Bool("json", false, "machine-readable (default)")
	if e := f.Parse(args); e != nil || o.file == "" {
		return o, errors.New("usage: agent-bus host --config FILE [--login USER [--agents IDS | --add-agent ID]] [--apply | --serve | --status]")
	}
	seen := make(map[string]bool)
	f.Visit(func(v *flag.Flag) { seen[v.Name] = true })
	if seen["add-agent"] && (seen["agents"] || o.login == "" || !validName(o.addAgent)) {
		return o, errors.New("add-agent requires an existing login and one valid agent")
	}
	o.args = f.Args()
	modes := 0
	for _, set := range []bool{o.apply, o.serve, o.status, o.dry, o.as != ""} {
		if set {
			modes++
		}
	}
	if modes > 1 || o.as == "" && len(o.args) > 0 || o.as != "" && len(o.args) == 0 || o.login == "" && o.agents != "" || o.login != "" && (o.status || o.as != "" || o.serve) {
		return o, errors.New("incompatible host modes")
	}
	return o, nil
}

func (c Config) plan(o options) (inventory, bool, error) {
	s, e := c.load()
	fresh := os.IsNotExist(e)
	if fresh {
		if _, e = os.Lstat(c.file("broker.env")); !os.IsNotExist(e) {
			return inventory{}, false, errors.New("host state incomplete, refusing to replace credentials")
		}
		s = inventory{Host: c, Guests: []Guest{}}
	} else if e != nil {
		return inventory{}, false, e
	} else if _, e = s.passwords(); e != nil {
		return inventory{}, false, e
	}
	if o.addAgent != "" {
		if o.agents != "" {
			return inventory{}, false, errors.New("ambiguous agent update")
		}
		for i := range s.Guests {
			p := &s.Guests[i]
			if p.Login != o.login {
				continue
			}
			if slices.Contains(p.Agents, o.addAgent) {
				return s, false, nil
			}
			p.Agents = append(p.Agents, o.addAgent)
			slices.Sort(p.Agents[1:])
			return s, true, s.validate()
		}
		return inventory{}, false, errors.New("add-agent requires an existing guest")
	}
	if o.login == "" {
		return s, fresh, nil
	}
	g := Guest{Login: o.login, Agents: []string{o.login}}
	if o.agents != "" {
		g.Agents = append(g.Agents, strings.Split(o.agents, ",")...)
	}
	slices.Sort(g.Agents[1:])
	for _, p := range s.Guests {
		if p.Login == g.Login {
			if !slices.Equal(g.Agents, p.Agents) {
				return inventory{}, false, errors.New("refusing to reassign an existing guest")
			}
			return s, false, nil
		}
	}
	s.Guests = append(s.Guests, g)
	return s, true, s.validate()
}

func (c Config) ready() bool {
	if privateDir(c.file(".serving"), false) != nil {
		return false
	}
	stat, e := os.Lstat(c.file(".serving", "ready"))
	if e != nil || !stat.Mode().IsRegular() {
		return false
	}
	age := time.Since(stat.ModTime())
	return age >= 0 && age < 5*time.Second
}

// Inspect returns the public roster and a recent local readiness signal.
func (c Config) Inspect() (Status, error) {
	if _, e := os.Lstat(c.StateDir); e == nil {
		if e = privateDir(c.StateDir, false); e != nil {
			return Status{}, e
		}
	}
	s, e := c.load()
	if os.IsNotExist(e) {
		return (inventory{Host: c, Guests: []Guest{}}).report("unconfigured", false), nil
	}
	if e != nil {
		return Status{}, errors.New("invalid private inventory")
	}
	if _, e = s.passwords(); e != nil {
		return Status{}, e
	}
	return s.report("configured", c.ready()), nil
}

// AddGuest can only request an addition from a running host. Only Run may
// initialize storage or start a broker. A plan performs no writes.
func (c Config) AddGuest(ctx context.Context, guest Guest, apply bool) (Status, error) {
	if err := (inventory{Host: c, Guests: []Guest{guest}}).validate(); err != nil {
		return Status{}, err
	}
	if privateDir(c.StateDir, false) != nil || !c.ready() {
		return Status{}, errors.New("a running host is required")
	}
	if _, err := c.load(); err != nil {
		return Status{}, errors.New("guest update requires a provisioned host")
	}
	o := options{login: guest.Login, agents: strings.Join(guest.Agents[1:], ","), apply: apply}
	return c.change(ctx, o, c.activateOnline)
}

type activateChange func(context.Context, options, inventory) error

func (c Config) change(ctx context.Context, o options, activate activateChange) (Status, error) {
	if ctx.Err() != nil {
		return Status{}, ctx.Err()
	}
	if o.apply {
		if os.Mkdir(c.file(".update"), 0700) != nil {
			return Status{}, errors.New("another host update is in progress")
		}
		defer os.Remove(c.file(".update"))
	}
	s, changed, e := c.plan(o)
	if e != nil {
		return Status{}, e
	}
	if !changed {
		return s.report("unchanged", c.ready()), nil
	}
	if !o.apply {
		return s.report("planned", c.ready()), nil
	}
	if e = activate(ctx, o, s); e != nil {
		return Status{}, e
	}
	return s.report("applied", c.ready()), nil
}

// Run executes one operator-owned provisioning, observation or serving command.
func Run(ctx context.Context, args []string) error {
	o, e := parse(args)
	if e != nil {
		return e
	}
	c, e := Load(o.file)
	if e != nil {
		return e
	}
	if _, e = os.Lstat(c.StateDir); e == nil {
		if e = privateDir(c.StateDir, false); e != nil {
			return e
		}
	}
	emit := json.NewEncoder(os.Stdout)
	if o.status {
		status, e := c.Inspect()
		if e != nil {
			return e
		}
		return emit.Encode(status)
	}
	if o.as != "" {
		s, e := c.load()
		if e != nil {
			return e
		}
		pass, e := s.passwords()
		if e != nil {
			return e
		}
		binary, e := os.Executable()
		if e != nil {
			return e
		}
		descriptor, e := filepath.Abs(o.file)
		if e != nil {
			return errors.New("cannot resolve local host descriptor")
		}
		return (client{config: c, secrets: pass, binary: binary, hostDescriptor: descriptor}).as(ctx, o.as, o.args)
	}
	if o.serve {
		ctx, cancel := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer cancel()
		return c.serve(ctx, emit)
	}
	if o.apply {
		if e = privateDir(c.StateDir, true); e != nil {
			return e
		}
	}
	status, e := c.change(ctx, o, c.activate)
	if e != nil {
		return e
	}
	return emit.Encode(status)
}

// Only host-local operators can write this private directory. Requests are
// declarative additions, never command lines or untrusted device metadata.
const readyMarker = "ready:add-agent"

type addition struct {
	AddAgent string `json:"add_agent,omitempty"`
	ID       string `json:"id"`
	Login    string `json:"login"`
	Agents   string `json:"agents"`
}
type acknowledgement struct {
	ID      string `json:"id"`
	Applied bool   `json:"applied"`
}

func (c Config) activate(ctx context.Context, o options, target inventory) error {
	if e := os.Mkdir(c.file(".serving"), 0700); e == nil {
		defer os.Remove(c.file(".serving"))
		h := controller{config: c}
		defer h.close()
		return h.commit(ctx, target)
	}
	return c.activateOnline(ctx, o, target)
}

func (c Config) activateOnline(ctx context.Context, o options, _ inventory) error {
	if !c.ready() {
		return errors.New("host is starting or interrupted, check its local process")
	}
	// Older servers reject unknown request fields and would stop serving.
	if o.addAgent != "" {
		marker, err := privateRead(c.file(".serving", "ready"))
		if err != nil || string(marker) != readyMarker {
			return errors.New("upgrade the serving host before adding an agent")
		}
	}
	req := addition{AddAgent: o.addAgent, ID: rand.Text(), Login: o.login, Agents: o.agents}
	path := c.file(".serving", "add.json")
	if _, e := os.Lstat(path); !os.IsNotExist(e) {
		return errors.New("host has a pending activation")
	}
	if e := save(path, req); e != nil {
		return e
	}
	wait, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	for {
		var ack acknowledgement
		if data, e := privateRead(c.file(".serving", "ack.json")); e == nil && decode(data, &ack) == nil && ack.ID == req.ID {
			if !ack.Applied {
				return errors.New("host rejected update, check status")
			}
			return nil
		}
		select {
		case <-wait.Done():
			return errors.New("activation not confirmed, check host status")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c Config) serve(ctx context.Context, emit *json.Encoder) error {
	s, e := c.load()
	if e != nil {
		return errors.New("run host --apply before --serve")
	}
	pass, e := s.passwords()
	if e != nil {
		return e
	}
	if os.Mkdir(c.file(".serving"), 0700) != nil {
		return errors.New("host already running or interrupted")
	}
	defer os.RemoveAll(c.file(".serving"))
	h := controller{config: c}
	defer h.close()
	if e = h.start(ctx, s, pass, nil); e != nil {
		return e
	}
	ready := c.file(".serving", "ready")
	if e = replace(ready, []byte(readyMarker)); e != nil {
		return e
	}
	if e = emit.Encode(s.report("serving", true)); e != nil {
		return e
	}
	ticker := time.NewTicker(300 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-h.done:
			return errors.New("messaging authority stopped")
		case <-ticker.C:
			// A tick queued during a slow reload carries its scheduled time.
			// Stamp the completed service turn, never an old scheduled tick.
			now := time.Now()
			if e = os.Chtimes(ready, now, now); e != nil {
				return e
			}
			path := c.file(".serving", "add.json")
			data, e := privateRead(path)
			if os.IsNotExist(e) {
				continue
			}
			var req addition
			if e != nil || decode(data, &req) != nil {
				return errors.New("invalid host update")
			}
			if e = os.Remove(path); e != nil {
				return e
			}
			next, changed, e := c.plan(options{login: req.Login, agents: req.Agents, addAgent: req.AddAgent})
			if e == nil && changed {
				if e = os.Remove(ready); e != nil {
					return e
				}
				e = h.commit(ctx, next)
				if h.server == nil {
					return errors.New("host activation and recovery failed")
				}
				if writeErr := replace(ready, []byte(readyMarker)); writeErr != nil {
					return writeErr
				}
			}
			if err := save(c.file(".serving", "ack.json"), acknowledgement{req.ID, e == nil}); err != nil {
				return err
			}
		}
	}
}
