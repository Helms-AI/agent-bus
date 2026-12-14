package service

import (
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Helms-AI/agent-bus/internal/bus"
)

type installedProfileFixture struct {
	Adapters map[string]struct {
		Servers []string `json:"servers"`
		TLS     *struct {
			CAFile string `json:"ca_file"`
		} `json:"tls"`
	} `json:"adapters"`
}

func TestServiceInstallPreparesTransportProfileBeforeInvokingSupervisor(t *testing.T) {
	for _, tc := range []struct {
		name, external, host, ca, url string
		plain                         bool
	}{
		{name: "embedded TLS", host: "::", url: "tls://[::1]:4222"},
		{name: "embedded plain", host: "::", plain: true, url: "nats://[::1]:4222"},
		{name: "external", external: " tls://broker.example.test:4222 ,tls://backup.example.test:4222",
			ca: "fixture-ca.pem", url: "tls://broker.example.test:4222"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			config := filepath.Join(dir, "config")
			opts := Options{
				Root: filepath.Join(dir, "runtime"), TLSDir: filepath.Join(dir, "tls"), Profile: "fixture",
				Env: map[string]string{"HOME": dir, "XDG_CONFIG_HOME": config,
					"AGENT_BUS_TLS_HOSTS": " review.example.test, review.example.test, 0.0.0.0, ::, "},
				Namespace: "fixture", ExternalNATS: tc.external, NoTLS: tc.plain, Host: tc.host, CAFile: tc.ca,
			}
			observed := false
			result, err := runServiceControl(opts, "install", controlHooks{
				readDescriptorFn: bus.ReadServiceDescriptor,
				statusFn:         func(Options) (string, error) { return "not_installed", nil },
				controlFn: func(_ Options, action string) (string, error) {
					observed = true
					if action != "install" {
						t.Fatalf("unexpected supervisor action: %q", action)
					}
					raw, err := os.ReadFile(filepath.Join(config, "agent-bus", "profiles", "fixture.json"))
					if err != nil {
						t.Fatal(err)
					}
					var profile installedProfileFixture
					if err := json.Unmarshal(raw, &profile); err != nil {
						t.Fatal(err)
					}
					nats := profile.Adapters["nats"]
					if !slices.Equal(nats.Servers, []string{tc.url}) {
						t.Fatalf("supervisor would start with unexpected server(s): %+v", nats.Servers)
					}
					switch {
					case tc.plain:
						if nats.TLS != nil {
							t.Fatalf("plain local profile contains a TLS override: %+v", nats.TLS)
						}
					case tc.external != "":
						if nats.TLS == nil || nats.TLS.CAFile != tc.ca {
							t.Fatalf("external profile discarded explicitly trusted CA: %+v", nats.TLS)
						}
					default:
						if nats.TLS == nil || nats.TLS.CAFile != filepath.Join(opts.TLSDir, "ca.pem") {
							t.Fatalf("embedded profile did not bind its generated CA: %+v", nats.TLS)
						}
						certBytes, err := os.ReadFile(filepath.Join(opts.TLSDir, "server.pem"))
						if err != nil {
							t.Fatal(err)
						}
						block, _ := pem.Decode(certBytes)
						if block == nil {
							t.Fatal("embedded server certificate is not PEM")
						}
						cert, err := x509.ParseCertificate(block.Bytes)
						if err != nil || !slices.Contains(cert.DNSNames, "review.example.test") {
							t.Fatalf("configured TLS host not present in generated certificate: %+v (%v)", cert, err)
						}
					}
					return "disposable supervisor", nil
				},
			})
			if err != nil || !observed || result["status"] != "installed" {
				t.Fatalf("install result = %+v (%v), supervisor invoked=%v", result, err, observed)
			}
		})
	}
}
