package api_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/auth"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// ── test-only PKI: generated per test run, never written to the repository, never a trusted default ──

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

var serial int64 = 1

func newTestCA(t *testing.T, cn string) *testCA {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial++
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: cn},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

type leafOpts struct {
	cn        string
	uri       string
	ips       []net.IP
	eku       x509.ExtKeyUsage
	notBefore time.Time
	notAfter  time.Time
}

func (ca *testCA) issue(t *testing.T, o leafOpts) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	serial++
	if o.notBefore.IsZero() {
		o.notBefore = time.Now().Add(-time.Hour)
	}
	if o.notAfter.IsZero() {
		o.notAfter = time.Now().Add(12 * time.Hour)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: o.cn},
		NotBefore: o.notBefore, NotAfter: o.notAfter, IPAddresses: o.ips,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{o.eku},
	}
	if o.uri != "" {
		u, _ := url.Parse(o.uri)
		tmpl.URIs = []*url.URL{u}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

type mtlsEnv struct {
	*authServer
	serverCA *testCA
	clients  map[string]*http.Client
}

func (m *mtlsEnv) client(t *testing.T, cert *tls.Certificate) *http.Client {
	t.Helper()
	cfg := &tls.Config{RootCAs: m.serverCA.pool, MinVersion: tls.VersionTLS12}
	if cert != nil {
		cfg.Certificates = []tls.Certificate{*cert}
	}
	return &http.Client{Transport: &http.Transport{TLSClientConfig: cfg}, Timeout: 10 * time.Second}
}

// call performs a request with a client certificate (identity) and optionally a bearer token.
func (m *mtlsEnv) call(t *testing.T, identity, bearer, method, path string, body []byte, headers map[string]string) (int, []byte, error) {
	t.Helper()
	c, ok := m.clients[identity]
	if !ok {
		t.Fatalf("unknown client identity %q", identity)
	}
	req, _ := http.NewRequest(method, m.srv.URL+path, bytes.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out, nil
}

func (m *mtlsEnv) want(t *testing.T, code int, identity, method, path string, body []byte, headers map[string]string) []byte {
	t.Helper()
	got, out, err := m.call(t, identity, "", method, path, body, headers)
	if err != nil {
		t.Fatalf("%s %s as %s: %v", method, path, identity, err)
	}
	if got != code {
		t.Fatalf("%s %s as %s: want %d got %d: %s", method, path, identity, code, got, out)
	}
	return out
}

// newMTLSEnv starts the real router behind a real TLS listener that requires and verifies client certificates issued by a
// test client CA, with separate read, publish, promote and admin identities.
func newMTLSEnv(t *testing.T) *mtlsEnv {
	t.Helper()
	serverCA, clientCA, rogueCA := newTestCA(t, "test server CA"), newTestCA(t, "test client CA"), newTestCA(t, "rogue CA")
	serverCert := serverCA.issue(t, leafOpts{cn: "registry.test", ips: []net.IP{net.ParseIP("127.0.0.1")}, eku: x509.ExtKeyUsageServerAuth})
	serverTLS := auth.ServerTLSConfig(clientCA.pool)
	serverTLS.Certificates = []tls.Certificate{serverCert}

	certAuth, err := auth.NewClientCertAuth([]auth.ClientIdentity{
		{URISAN: "spiffe://adp.test/registry-reader", Username: "cons", Scopes: []string{"read"}},
		{URISAN: "spiffe://adp.test/registry-publisher", Username: "pub", Scopes: []string{"read", "write"}},
		{URISAN: "spiffe://adp.test/registry-promoter", Username: "prom", Scopes: []string{"read", "write"}},
		{CommonName: "registry-admin", Username: "admin", Scopes: []string{"read", "write", "admin", "namespace:admin"}},
		{CommonName: "registry-admin-readonly", Username: "admin", Scopes: []string{"read"}},
		{CommonName: "ghost", Username: "does-not-exist", Scopes: []string{"read"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	m := &mtlsEnv{authServer: newAuthServerTLS(t, serverTLS, certAuth), serverCA: serverCA, clients: map[string]*http.Client{}}
	issue := func(name string, ca *testCA, o leafOpts) {
		if o.eku == 0 {
			o.eku = x509.ExtKeyUsageClientAuth
		}
		c := ca.issue(t, o)
		m.clients[name] = m.client(t, &c)
	}
	issue("reader", clientCA, leafOpts{cn: "reader", uri: "spiffe://adp.test/registry-reader"})
	issue("publisher", clientCA, leafOpts{cn: "publisher", uri: "spiffe://adp.test/registry-publisher"})
	issue("promoter", clientCA, leafOpts{cn: "promoter", uri: "spiffe://adp.test/registry-promoter"})
	issue("admin", clientCA, leafOpts{cn: "registry-admin"})
	issue("admin-ro", clientCA, leafOpts{cn: "registry-admin-readonly"})
	issue("ghost", clientCA, leafOpts{cn: "ghost"})
	issue("unmapped", clientCA, leafOpts{cn: "somebody-else", uri: "spiffe://adp.test/unknown"})
	issue("expired", clientCA, leafOpts{uri: "spiffe://adp.test/registry-publisher", notBefore: time.Now().Add(-48 * time.Hour), notAfter: time.Now().Add(-time.Hour)})
	issue("not-yet-valid", clientCA, leafOpts{uri: "spiffe://adp.test/registry-publisher", notBefore: time.Now().Add(time.Hour), notAfter: time.Now().Add(48 * time.Hour)})
	issue("wrong-ca", rogueCA, leafOpts{uri: "spiffe://adp.test/registry-publisher"})
	issue("server-eku", clientCA, leafOpts{uri: "spiffe://adp.test/registry-publisher", eku: x509.ExtKeyUsageServerAuth})
	m.clients["no-cert"] = m.client(t, nil)
	return m
}

// ADP-E06-R007: mTLS fails closed for missing, expired, not yet valid, wrong-CA and wrong-usage certificates at the
// handshake, and for valid certificates that map to no (existing) principal at the HTTP layer.
func TestMTLS_RefusesBadCertificates(t *testing.T) {
	m := newMTLSEnv(t)
	for _, identity := range []string{"no-cert", "expired", "not-yet-valid", "wrong-ca", "server-eku"} {
		for _, path := range []string{"/healthz", "/api/v1/skills"} {
			code, out, err := m.call(t, identity, "", "GET", path, nil, nil)
			if err == nil {
				t.Errorf("%s: the TLS handshake must fail, got HTTP %d %s", identity, code, out)
			}
		}
	}
	// A bearer token alone never replaces the certificate.
	if code, _, err := m.call(t, "no-cert", m.tokens["admin"], "GET", "/api/v1/audit", nil, nil); err == nil {
		t.Errorf("bearer without certificate: handshake must fail, got HTTP %d", code)
	}
	for _, identity := range []string{"unmapped", "ghost"} {
		for _, path := range []string{"/healthz", "/api/v1/skills", "/api/v1/artifacts/skill/acme/x/stats", "/api/v1/auth/login"} {
			method := "GET"
			if strings.HasSuffix(path, "/login") {
				method = "POST"
			}
			m.want(t, http.StatusForbidden, identity, method, path, nil, nil)
		}
	}
}

// ADP-E06-R007 / R009: separate scoped read, publish, promote and admin identities, enforced over a real TLS connection.
func TestMTLS_ScopedIdentities(t *testing.T) {
	m := newMTLSEnv(t)
	ctx := context.Background()
	prov, ev := trusttest.NewSigner(), trusttest.NewSigner()
	m.want(t, http.StatusOK, "reader", "GET", "/healthz", nil, nil)

	// Admin identity: key administration works; the read-only certificate of the same account does not elevate.
	m.want(t, http.StatusForbidden, "admin-ro", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": prov.PubB64, "usage": "provenance"}), nil)
	m.want(t, http.StatusForbidden, "publisher", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": prov.PubB64, "usage": "provenance"}), nil)
	m.want(t, http.StatusCreated, "admin", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": prov.PubB64, "usage": "provenance"}), nil)
	m.want(t, http.StatusCreated, "admin", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": ev.PubB64, "usage": "evidence"}), nil)
	m.want(t, http.StatusOK, "admin", "GET", "/api/v1/audit", nil, nil)
	m.want(t, http.StatusForbidden, "admin-ro", "GET", "/api/v1/audit", nil, nil)

	// Publish identity publishes; the read identity cannot.
	pkg := buildTgzPackage(t, "acme", "mtls-skill", "1.0.0")
	digest := trusttest.Sha256Hex(pkg)
	path := "/api/v1/skills/acme/mtls-skill/versions/1.0.0"
	m.want(t, http.StatusForbidden, "reader", "PUT", path, pkg, provHeader(prov.Provenance(digest)))
	m.want(t, http.StatusCreated, "publisher", "PUT", path, pkg, provHeader(prov.Provenance(digest)))
	opts := withTree(trusttest.PassingEvidence(digest, "mtls-skill", "1.0.0", m.clock.Add(-time.Hour)), trusttest.TreeDigest(pkg))
	m.want(t, http.StatusOK, "publisher", "PUT", "/api/v1/artifacts/skill/acme/mtls-skill/versions/1.0.0/attestations", trusttest.JSON(ev.Evidence(opts)), nil)
	v, err := m.repo.GetArtifactVersion(ctx, metadata.ArtifactKindSkill, "acme", "mtls-skill", "1.0.0")
	if err != nil || v == nil || v.CreatedBy != "pub" {
		t.Fatalf("the certificate principal must be the recorded publisher: %+v %v", v, err)
	}

	// Read identity reads, also evidence (cons holds the consumer role).
	m.want(t, http.StatusOK, "reader", "GET", path, nil, nil)
	m.want(t, http.StatusOK, "reader", "GET", path+"/evidence", nil, nil)

	// Promotion: the publish identity is refused, the promoter identity (a different principal) is allowed.
	promote := toJSON(map[string]string{"version": "1.0.0", "channel": "stable"})
	m.want(t, http.StatusForbidden, "publisher", "POST", "/api/v1/artifacts/skill/acme/mtls-skill/promotions", promote, nil)
	m.want(t, http.StatusForbidden, "reader", "POST", "/api/v1/artifacts/skill/acme/mtls-skill/promotions", promote, nil)
	m.want(t, http.StatusOK, "promoter", "POST", "/api/v1/artifacts/skill/acme/mtls-skill/promotions", promote, nil)

	// A bearer token may only narrow the certificate principal: another principal's token is refused, the own token's
	// narrower scopes apply.
	if code, out, err := m.call(t, "reader", m.tokens["admin"], "GET", "/api/v1/audit", nil, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("token of another principal over the reader certificate: want 401, got %d %s %v", code, out, err)
	}
	users := m.authUsers()
	pub, _ := users.GetUser(ctx, "pub")
	ro, err := users.CreateToken(ctx, pub.ID, "ro", []string{"read"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pkg2 := buildTgzPackage(t, "acme", "mtls-skill", "1.0.1")
	if code, out, err := m.call(t, "publisher", ro.Token, "PUT", "/api/v1/skills/acme/mtls-skill/versions/1.0.1", pkg2, gz); err != nil || code != http.StatusForbidden {
		t.Fatalf("read-only token narrows the publisher certificate: want 403, got %d %s %v", code, out, err)
	}
	// A broader token of the same principal never widens the certificate scopes (reader certificate: read only).
	cons, _ := users.GetUser(ctx, "cons")
	rw, err := users.CreateToken(ctx, cons.ID, "rw", []string{"read", "write"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if code, out, err := m.call(t, "reader", rw.Token, "POST", "/api/v1/artifacts/skill/acme/mtls-skill/star", nil, nil); err != nil || code != http.StatusForbidden {
		t.Fatalf("a write token must not widen the read-only certificate: want 403, got %d %s %v", code, out, err)
	}
	if code, out, err := m.call(t, "publisher", "not-a-token", "GET", path, nil, nil); err != nil || code != http.StatusUnauthorized {
		t.Fatalf("invalid token over a valid certificate: want 401, got %d %s %v", code, out, err)
	}
	m.want(t, http.StatusCreated, "publisher", "PUT", "/api/v1/skills/acme/mtls-skill/versions/1.0.1", pkg2, gz)
}

func TestMTLS_IdentityMappingValidation(t *testing.T) {
	for name, ids := range map[string][]auth.ClientIdentity{
		"empty":           nil,
		"no matcher":      {{Username: "a", Scopes: []string{"read"}}},
		"two matchers":    {{URISAN: "spiffe://x/a", CommonName: "a", Username: "a", Scopes: []string{"read"}}},
		"no username":     {{CommonName: "a", Scopes: []string{"read"}}},
		"no scopes":       {{CommonName: "a", Username: "a"}},
		"unknown scope":   {{CommonName: "a", Username: "a", Scopes: []string{"superuser"}}},
		"wildcard":        {{CommonName: "*.svc", Username: "a", Scopes: []string{"read"}}},
		"duplicate match": {{CommonName: "a", Username: "a", Scopes: []string{"read"}}, {CommonName: "a", Username: "b", Scopes: []string{"write"}}},
	} {
		if _, err := auth.NewClientCertAuth(ids); err == nil {
			t.Errorf("%s: mapping must be refused", name)
		}
	}
}
