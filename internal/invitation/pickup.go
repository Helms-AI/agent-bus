package invitation

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	buserr "github.com/Helms-AI/agent-bus/internal/errors"
	"github.com/Helms-AI/agent-bus/internal/natsutil"
)

// PickupResult is safe for chat. The credential is never part of any result.
type PickupResult struct {
	Profile        string   `json:"profile"`
	CredentialFile string   `json:"credential_file"`
	PasswordEnv    string   `json:"password_env"`
	Stored         bool     `json:"stored"`
	Reused         bool     `json:"reused"`
	NextSteps      []string `json:"next_steps"`
}

// Pickup reserves a private file before spending a one-use claim. Concurrent
// callers and both profiles for a login share the same exclusive destination.
func Pickup(ctx context.Context, env map[string]string, opts CheckOptions) (PickupResult, error) {
	if err := ctx.Err(); err != nil {
		return PickupResult{}, err
	}
	if !natsutil.ValidTLSServer(opts.TrustServer) || opts.TrustServer != env["AGENT_BUS_INVITE_SERVER"] || !PasswordName.MatchString(opts.PasswordEnv) {
		return PickupResult{}, buserr.New("usage", "pin AGENT_BUS_INVITE_SERVER and supply a dedicated invitation password variable name")
	}
	doc, err := checkedProfile(env, opts)
	if err != nil {
		return PickupResult{}, err
	}
	scope, err := trustedPickup(opts, doc)
	if err != nil {
		return PickupResult{}, err
	}
	port := env["AGENT_BUS_INVITE_PICKUP_PORT"]
	if port == "" {
		port = "4443"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port || opts.TrustServer == "tls://"+net.JoinHostPort(scope.host, port) {
		return PickupResult{}, buserr.New("usage", "set AGENT_BUS_INVITE_PICKUP_PORT to a valid HTTPS port distinct from the broker")
	}
	dir, err := openCredentials(env, true)
	if err != nil {
		return PickupResult{}, err
	}
	defer dir.Close()
	res := PickupResult{Profile: opts.Profile, PasswordEnv: opts.PasswordEnv, CredentialFile: filepath.Join("credentials", scope.name), Stored: true,
		NextSteps: []string{
			"Keep the file private under the local Agent Bus configuration directory. Never paste its contents into chat.",
			"Use invite_check with the same profile and trusted server. For another client, use a local secret manager to load the file into " + opts.PasswordEnv + " for that process only.",
		}}
	file, err := dir.OpenFile(scope.name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if errors.Is(err, os.ErrExist) {
		value, readErr := storedValue(dir, scope.name)
		clear(value)
		if readErr != nil {
			return PickupResult{}, readErr
		}
		res.Reused = true
		return res, nil
	}
	if err != nil {
		return PickupResult{}, badStorage
	}
	saved := false
	defer func() {
		if !saved {
			file.Close()
			_ = dir.Remove(scope.name)
		}
	}()
	info, err := file.Stat()
	if err != nil || !privateCredential(info, false) || !privateHandle(file, false) {
		return PickupResult{}, badStorage
	}
	value, err := claim(ctx, scope, port)
	if err != nil {
		return PickupResult{}, err
	}
	defer clear(value)
	_, writeErr := file.Write(value)
	if errors.Join(writeErr, file.Sync(), file.Close()) != nil {
		return PickupResult{}, buserr.New("io_error", "the one-use credential could not be saved. Ask the host to rotate the login before another pickup")
	}
	saved = true
	return res, nil
}

func claim(ctx context.Context, scope pickupScope, port string) ([]byte, error) {
	failed := buserr.New("network", "pickup did not complete. Have the host verify the device, claim and login before trying again")
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	url := "https://" + net.JoinHostPort(scope.host, port) + "/pickup"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return nil, failed
	}
	req.Header.Set("X-Agent-Bus-Claim", scope.login)
	// A fresh HTTP/1 transport makes exactly one POST. RoundTrip follows no
	// redirects and this transport has no proxy, compression or idle pool.
	transport := &http.Transport{
		TLSClientConfig:   &tls.Config{ServerName: scope.host, RootCAs: scope.roots, MinVersion: tls.VersionTLS13},
		DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 16 << 10,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, failed
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "application/octet-stream" || resp.Header.Get("Content-Encoding") != "" || resp.ContentLength > maxPickupSize {
		return nil, failed
	}
	value, err := io.ReadAll(io.LimitReader(resp.Body, maxPickupSize+1))
	if err != nil || !validPickup(value) {
		clear(value)
		return nil, failed
	}
	return value, nil
}
