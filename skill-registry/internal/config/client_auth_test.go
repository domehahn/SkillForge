package config

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestCA writes a freshly generated, test-only CA certificate (never a shipped default).
func writeTestCA(t *testing.T, dir string) string {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test client CA"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "client-ca.pem")
	if err := os.WriteFile(p, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestClientAuthConfigLoadsAndValidates(t *testing.T) {
	dir := t.TempDir()
	ca := writeTestCA(t, dir)
	for _, f := range []string{"server.pem", "server.key"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(`
server: {addr: ":8443"}
storage: {data_dir: "`+dir+`"}
auth: {enabled: true}
tls:
  enabled: true
  cert_file: `+filepath.Join(dir, "server.pem")+`
  key_file: `+filepath.Join(dir, "server.key")+`
  client_auth:
    enabled: true
    ca_file: `+ca+`
    identities:
      - {uri_san: "spiffe://adp/registry-reader", username: adp-reader, scopes: [read]}
      - {uri_san: "spiffe://adp/registry-publisher", username: adp-publisher, scopes: [read, write]}
      - {common_name: registry-admin, username: admin, scopes: [read, write, admin]}
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("valid mTLS config refused: %v", err)
	}
	if ids := cfg.TLS.ClientAuth.Identities; len(ids) != 3 || ids[0].URISAN != "spiffe://adp/registry-reader" || ids[2].CommonName != "registry-admin" {
		t.Fatalf("parsed: %+v", ids)
	}

	bad := filepath.Join(dir, "not-a-ca.pem")
	_ = os.WriteFile(bad, []byte("not pem"), 0o600)
	for name, mutate := range map[string]func(c *Config){
		"tls disabled":            func(c *Config) { c.TLS.Enabled = false },
		"auth disabled":           func(c *Config) { c.Auth.Enabled = false; c.Auth.InsecureLoopbackDev = true; c.Server.Addr = "127.0.0.1:8443" },
		"no ca file":              func(c *Config) { c.TLS.ClientAuth.CAFile = "" },
		"missing ca file":         func(c *Config) { c.TLS.ClientAuth.CAFile = filepath.Join(dir, "absent.pem") },
		"ca file without certs":   func(c *Config) { c.TLS.ClientAuth.CAFile = bad },
		"no identities":           func(c *Config) { c.TLS.ClientAuth.Identities = nil },
		"identity without scopes": func(c *Config) { c.TLS.ClientAuth.Identities[0].Scopes = nil },
		"ca set but disabled":     func(c *Config) { c.TLS.ClientAuth.Enabled = false },
	} {
		c, _ := Load(path)
		mutate(c)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "client_auth") {
			t.Errorf("%s: want a client_auth refusal, got %v", name, err)
		}
	}

	t.Setenv("SKILL_REGISTRY_TLS_CLIENT_AUTH_ENABLED", "false")
	c, _ := Load(path)
	if c.TLS.ClientAuth.Enabled {
		t.Fatal("env override not applied")
	}
}
