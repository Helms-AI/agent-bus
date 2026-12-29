package host

import (
	"context"
	"errors"
	"os"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
)

type controller struct {
	config Config
	server *natsserver.Server
	cancel context.CancelFunc
	done   chan struct{}
}

func (h *controller) close() {
	if h.cancel != nil {
		h.cancel()
		<-h.done
		h.cancel = nil
	}
	if h.server != nil {
		stopBroker(h.server)
		h.server = nil
	}
}

func (h *controller) start(ctx context.Context, s inventory, pass credentials, invite []string) (err error) {
	for _, path := range []string{"certs", "jetstream"} {
		if e := privateDir(h.config.file(path), true); e != nil {
			return e
		}
	}
	deadline, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	if e := h.config.provision(deadline, s); e != nil {
		return errors.New("cannot initialize private JetStream storage")
	}
	srv, e := s.restricted(pass)
	if e != nil {
		return e
	}
	h.server = srv
	defer func() {
		if err != nil {
			h.close()
		}
	}()
	if e = s.profiles(); e != nil {
		return errors.New("cannot stage local messaging profiles")
	}
	binary, e := os.Executable()
	if e != nil {
		return e
	}
	c := client{config: h.config, secrets: pass, binary: binary}
	live, stop := context.WithCancel(ctx)
	cmd := c.command(live, "authority", "nats", "serve", "nats", "--no-extensions")
	if e = cmd.Start(); e != nil {
		stop()
		return errors.New("cannot start messaging authority")
	}
	h.cancel = stop
	h.done = make(chan struct{})
	go func(done chan struct{}) { _ = cmd.Wait(); close(done) }(h.done)
	for {
		select {
		case <-deadline.Done():
			return errors.New("messaging authority readiness timeout")
		case <-h.done:
			return errors.New("messaging authority failed to start")
		case <-time.After(100 * time.Millisecond):
			if rooms, e := c.call(deadline, h.config.Owner, "room", "list"); e == nil {
				return c.ensureRoom(deadline, rooms, invite)
			}
		}
	}
}

func (h *controller) commit(ctx context.Context, next inventory) error {
	previous, e := h.config.load()
	fresh := os.IsNotExist(e)
	if e != nil && !fresh {
		return e
	}
	pass := make(credentials)
	var restore *inventory
	if !fresh {
		pass, e = previous.passwords()
		if e != nil {
			return e
		}
		restore = &previous
	}
	next.generate(pass)
	var invite []string
	known := make(map[string]bool)
	for _, g := range previous.Guests {
		for _, id := range g.Agents {
			known[id] = true
		}
	}
	for _, g := range next.Guests {
		for _, id := range g.Agents {
			if !known[id] {
				invite = append(invite, id)
			}
		}
	}
	online := h.server != nil
	h.close()
	if e = h.start(ctx, next, pass, invite); e == nil {
		e = next.commit(pass, restore)
	}
	if e == nil {
		return nil
	}
	h.close()
	if online && restore != nil {
		if recovery := h.start(ctx, previous, pass, nil); recovery != nil {
			return errors.New("cannot recover original host")
		}
	} else if restore != nil {
		if recovery := previous.profiles(); recovery != nil {
			return errors.New("cannot recover original profiles")
		}
	}
	return e
}
