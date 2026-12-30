package cli

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/Helms-AI/agent-bus/internal/invitation"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
	"github.com/Helms-AI/agent-bus/internal/onboarding/host"
)

// Broker administrators provision one isolated NATS login per principal and
// namespace. The gateway never distributes the broker's own credentials.
type workshopGrant struct {
	Principal invitation.PrincipalRef `json:"principal"`
	Namespace string                  `json:"namespace"`
	Rooms     []string                `json:"rooms"`
	Login     string                  `json:"login"`
	Password  string                  `json:"password"`
}
type workshopBootstrap struct {
	Mailbox   string   `json:"accountMailbox"`
	Servers   []string `json:"servers"`
	Namespace string   `json:"namespace"`
	Room      string   `json:"room"`
	CA        string   `json:"caPem"`
	Login     string   `json:"operatorHandle"`
	Name      string   `json:"operatorName"`
	User      string   `json:"authUser"`
	Material  string   `json:"authMaterial"`
	Inbox     string   `json:"inboxPrefix"`
}
type grantScope struct{ principal, namespace, room string }
type localGatewayCredentialIssuer struct {
	broker, ca string
	grants     map[grantScope]workshopGrant
	mailbox    *host.RoomMailbox
}

var errWorkshopGrant = errors.New("no matching Workshop broker grant")
var validLogin = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,62}$")

func workshopIssuer(broker, ca, source string) (localGatewayCredentialIssuer, error) {
	var entries []workshopGrant
	var empty localGatewayCredentialIssuer
	if !natsutil.ValidTLSServer(broker) || len(source) > 1<<20 || json.Unmarshal([]byte(source), &entries) != nil || len(entries) == 0 {
		return empty, errWorkshopGrant
	}
	table := map[grantScope]workshopGrant{}
	seen := map[string]bool{}
	for _, entry := range entries {
		if !entry.Principal.Valid() || entry.Namespace == "" || len(entry.Rooms) == 0 || !validLogin.MatchString(entry.Login) || seen[natsutil.InboxPrefixFor(entry.Login)] || strings.TrimSpace(entry.Password) == "" {
			return empty, errWorkshopGrant
		}
		seen[natsutil.InboxPrefixFor(entry.Login)] = true
		for _, room := range entry.Rooms {
			key := grantScope{entry.Principal.CanonicalKey(), entry.Namespace, room}
			if room == "" || table[key].Login != "" {
				return empty, errWorkshopGrant
			}
			table[key] = entry
		}
	}
	return localGatewayCredentialIssuer{broker: broker, ca: ca, grants: table}, nil
}
func (g localGatewayCredentialIssuer) IssueOperatorCredential(ctx context.Context, req invitation.CredentialGrantRequest) (invitation.CredentialGrantResult, error) {
	return g.LookupOperatorCredential(ctx, req, "conn-"+rand.Text())
}

// LookupOperatorCredential only reads the currently configured mailbox grant.
func (g localGatewayCredentialIssuer) LookupOperatorCredential(_ context.Context, req invitation.CredentialGrantRequest, connectionID string) (invitation.CredentialGrantResult, error) {
	var empty invitation.CredentialGrantResult
	entry, ok := g.grants[grantScope{req.Principal.CanonicalKey(), req.Namespace, req.Room}]
	if !ok || req.DevicePublicKey == "" || req.ProjectScope == "" {
		return empty, errWorkshopGrant
	}
	encode := func(material string) ([]byte, error) {
		return json.Marshal(workshopBootstrap{Mailbox: entry.Login, Servers: []string{g.broker}, Namespace: req.Namespace, Room: req.Room, CA: g.ca, Login: entry.Login, Name: entry.Login, User: entry.Login, Material: material, Inbox: natsutil.InboxPrefixFor(entry.Login)})
	}
	var data []byte
	var err error
	if g.mailbox != nil {
		data, err = g.mailbox.Encode(req.Namespace, req.Room, entry.Login, encode)
	} else {
		data, err = encode(entry.Password)
	}
	if err != nil {
		return empty, errWorkshopGrant
	}
	return invitation.CredentialGrantResult{ConnectionID: connectionID, OperatorAddress: entry.Login, CredentialRef: "ade-bootstrap:" + base64.StdEncoding.EncodeToString(data)}, nil
}

func gatewayIssuer(rt *Runtime, flags ParsedFlags, broker string) (localGatewayCredentialIssuer, error) {
	file, login, recipient := flags.Str("host-config"), flags.Str("grant-guest"), flags.Str("grant-principal")
	source, ca := rt.Env["AGENT_BUS_WORKSHOP_GRANTS"], rt.Env["AGENT_BUS_WORKSHOP_CA_PEM"]
	if file == "" && login == "" && recipient == "" {
		return workshopIssuer(broker, ca, source)
	}
	var empty localGatewayCredentialIssuer
	issuer, subject, ok := strings.Cut(recipient, "|")
	principal := invitation.PrincipalRef{Issuer: issuer, Subject: subject}
	if !ok || !principal.Valid() || strings.Contains(subject, "|") || source != "" || ca != "" || file == "" || login == "" {
		return empty, errWorkshopGrant
	}
	for _, flag := range []string{"host-config", "grant-guest", "grant-principal"} {
		if len(flags.Strs(flag)) != 1 {
			return empty, errWorkshopGrant
		}
	}
	c, err := host.Load(invitePath(rt.CWD, file))
	if err != nil {
		return empty, errWorkshopGrant
	}
	mailbox, err := c.OpenRoomMailbox(broker, login)
	if err != nil {
		return empty, errWorkshopGrant
	}
	key := grantScope{principal.CanonicalKey(), c.Namespace, c.Room}
	entry := workshopGrant{Principal: principal, Namespace: c.Namespace, Rooms: []string{c.Room}, Login: login}
	return localGatewayCredentialIssuer{broker: broker, ca: mailbox.PublicCA(), grants: map[grantScope]workshopGrant{key: entry}, mailbox: &mailbox}, nil
}
