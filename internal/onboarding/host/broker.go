package host

import (
	"context"
	"errors"
	"net/netip"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/ryanhelms/agent-bus/internal/natsutil"
	"github.com/ryanhelms/agent-bus/internal/tlsutil"
)

// Provisioning never installs a privileged user on a network-facing broker.
// A short-lived in-process JetStream instance has no listening socket at all.
func (c Config) provision(ctx context.Context, s inventory) error {
	srv, e := startBroker(&natsserver.Options{ServerName: c.Name, NoSigs: true, NoLog: true, DontListen: true, JetStream: true, StoreDir: c.file("jetstream")})
	if e != nil {
		return e
	}
	defer stopBroker(srv)
	conn, e := nats.Connect("", nats.InProcessServer(srv), nats.NoReconnect())
	if e != nil {
		return errors.New("cannot open private provisioning channel")
	}
	defer conn.Close()
	js, e := conn.JetStream(nats.MaxWait(5 * time.Second))
	if e != nil {
		return e
	}
	client := natsutil.JSClient{Conn: conn, JS: js, Timeout: 5 * time.Second}
	if _, _, e = client.ProvisionNamespaceStreams(ctx, c.Namespace); e != nil {
		return e
	}
	buckets := []string{natsutil.DefaultIdentityBucket, natsutil.DefaultProtocolBucket}
	for _, p := range s.principals() {
		for _, id := range p.Agents {
			names := natsutil.MailboxBuckets(natsutil.DefaultMailboxBucket, id)
			buckets = append(buckets, names.Mailbox, names.Records)
		}
	}
	created := make(map[string]bool)
	for _, name := range buckets {
		if created[name] {
			continue
		}
		if _, e = client.KV(name, true); e != nil {
			return e
		}
		created[name] = true
	}
	if _, e = client.ProvisionReactionBucket(c.Namespace); e != nil {
		return e
	}
	_, e = client.ProvisionExtensionBuckets(c.Namespace)
	return e
}

func startBroker(options *natsserver.Options) (*natsserver.Server, error) {
	srv, e := natsserver.NewServer(options)
	if e != nil {
		return nil, errors.New("cannot configure broker")
	}
	go srv.Start()
	if !srv.ReadyForConnections(8 * time.Second) {
		stopBroker(srv)
		return nil, errors.New("broker startup failed, check state and listen address")
	}
	return srv, nil
}

func stopBroker(s *natsserver.Server) { s.Shutdown(); s.WaitForShutdown() }
func (s inventory) restricted(pass credentials) (*natsserver.Server, error) {
	c := s.Host
	addr, e := netip.ParseAddrPort(c.Listen)
	if e != nil || !addr.Addr().IsLoopback() {
		return nil, errors.New("refusing non-loopback broker")
	}
	certs, e := tlsutil.EnsureCAAndServerCert(tlsutil.CertOptions{Dir: c.file("certs"), Hosts: []string{addr.Addr().String(), c.ServerName}})
	if e != nil {
		return nil, errors.New("cannot prepare TLS certificates")
	}
	tls, e := tlsutil.ServerTLSConfig(certs)
	if e != nil {
		return nil, errors.New("cannot load TLS configuration")
	}
	grants, order, e := natsutil.LoginGrants(s.spec())
	if e != nil {
		return nil, e
	}
	options := &natsserver.Options{ServerName: c.Name, NoSigs: true, NoLog: true, Host: addr.Addr().String(), Port: int(addr.Port()), JetStream: true, StoreDir: c.file("jetstream"), TLS: true, TLSConfig: tls, TLSTimeout: 5}
	for _, login := range order {
		acl := grants[login]
		key := pass[login]
		if login == "ops" || acl == nil || key == "" || len(acl.Publish.Allow) == 0 || len(acl.Subscribe.Allow) == 0 {
			return nil, errors.New("incomplete login policy")
		}
		options.Users = append(options.Users, &natsserver.User{Username: login, Password: key, Permissions: &natsserver.Permissions{
			Publish:   &natsserver.SubjectPermission{Allow: acl.Publish.Allow},
			Subscribe: &natsserver.SubjectPermission{Allow: acl.Subscribe.Allow},
		}})
	}
	return startBroker(options)
}
