package api_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/skillforge/skill-registry/internal/api"
	"github.com/skillforge/skill-registry/internal/auth"
	"github.com/skillforge/skill-registry/internal/config"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/observability"
	"github.com/skillforge/skill-registry/internal/registry"
	"github.com/skillforge/skill-registry/internal/storage"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
	"github.com/skillforge/skill-registry/internal/validation"
)

type authServer struct {
	t      *testing.T
	srv    *httptest.Server
	reg    *registry.Registry
	repo   *metadata.Repository
	tokens map[string]string
	clock  time.Time
	authn  *auth.Authenticator
}

// newAuthServer starts the real router with authentication enabled and users
// admin, pub (publisher), prom (promoter), own (owner), maint (maintainer), eve (no membership).
func newAuthServer(t *testing.T) *authServer {
	t.Helper()
	return newAuthServerTLS(t, nil, nil)
}

// newAuthServerTLS is newAuthServer served over TLS with serverTLS (nil: plain HTTP) and, when certAuth is set,
// client-certificate authentication.
func newAuthServerTLS(t *testing.T, serverTLS *tls.Config, certAuth *auth.ClientCertAuth) *authServer {
	t.Helper()
	dir := t.TempDir()
	repo, err := metadata.NewRepository(filepath.Join(dir, "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { repo.Close() })
	store, err := storage.NewStorage(dir)
	if err != nil {
		t.Fatal(err)
	}
	logger := observability.NewLogger()
	reg := registry.NewRegistry(repo, store, validation.NewValidator(50, []string{".exe"}), logger)
	a := &authServer{t: t, reg: reg, repo: repo, tokens: map[string]string{}, clock: time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC)}
	reg.SetClock(func() time.Time { return a.clock })
	authenticator, err := auth.NewAuthenticator(true, repo.GetDB())
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultConfig()
	cfg.Auth.Enabled = true
	cfg.Activation.Enabled = true
	h := api.NewHandler(reg, authenticator, nil, logger, cfg)
	router := chi.NewRouter()
	h.RegisterRoutes(router)
	a.authn = authenticator
	if certAuth != nil {
		authenticator.SetClientCertAuth(certAuth)
	}
	if serverTLS != nil {
		a.srv = httptest.NewUnstartedServer(router)
		a.srv.TLS = serverTLS
		a.srv.StartTLS()
	} else {
		a.srv = httptest.NewServer(router)
	}
	t.Cleanup(a.srv.Close)

	ctx := context.Background()
	users := authenticator.GetUserRepo()
	for _, u := range []struct{ name, role string }{{"admin", "admin"}, {"pub", "user"}, {"prom", "user"}, {"own", "user"}, {"maint", "user"}, {"eve", "user"}, {"cons", "user"}, {"cons2", "user"}} {
		user, err := users.CreateUserWithOptions(ctx, auth.UserCreateOptions{Username: u.name, Email: u.name + "@example.com", Password: "Password123!", Role: u.role, EmailVerified: true})
		if err != nil {
			t.Fatal(err)
		}
		scopes := []string{"read", "write"}
		if u.role == "admin" {
			scopes = append(scopes, "admin", "namespace:admin", "delete")
		}
		if u.name == "own" {
			scopes = append(scopes, "namespace:admin")
		}
		tok, err := users.CreateToken(ctx, user.ID, "t", scopes, nil)
		if err != nil {
			t.Fatal(err)
		}
		a.tokens[u.name] = tok.Token
	}
	for user, role := range map[string]string{"pub": "publisher", "prom": "promoter", "own": "owner", "maint": "maintainer", "cons": "consumer"} {
		if err := repo.UpsertNamespaceMember(ctx, &metadata.NamespaceMember{Namespace: "acme", Username: user, Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	// cons2 is a consumer of a different tenant only.
	if err := repo.UpsertNamespaceMember(ctx, &metadata.NamespaceMember{Namespace: "beta", Username: "cons2", Role: "consumer"}); err != nil {
		t.Fatal(err)
	}
	return a
}

func (a *authServer) do(user, method, path string, body []byte, headers map[string]string) (int, []byte) {
	a.t.Helper()
	req, _ := http.NewRequest(method, a.srv.URL+path, bytes.NewReader(body))
	if tok := a.tokens[user]; tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (a *authServer) expect(want int, user, method, path string, body []byte, headers map[string]string) []byte {
	a.t.Helper()
	code, out := a.do(user, method, path, body, headers)
	if code != want {
		a.t.Fatalf("%s %s as %s: want %d got %d: %s", method, path, user, want, code, out)
	}
	return out
}

func toJSON(v interface{}) []byte { b, _ := json.Marshal(v); return b }

func (a *authServer) registerKey(ns, pubB64, usage string) {
	a.t.Helper()
	a.expect(http.StatusCreated, "admin", "POST", "/api/v1/namespaces/"+ns+"/keys", toJSON(map[string]string{"public_key": pubB64, "usage": usage}), nil)
}

var gz = map[string]string{"Content-Type": "application/gzip"}

func provHeader(env trust.Envelope) map[string]string {
	return map[string]string{"Content-Type": "application/gzip", api.ProvenanceHeader: base64.StdEncoding.EncodeToString(trusttest.JSON(env))}
}

type versionView struct {
	SignatureStatus string `json:"signature_status"`
	ScanStatus      string `json:"scan_status"`
	DigestSHA256    string `json:"digest_sha256"`
	Trust           *struct {
		SignerKeyID string `json:"signer_key_id"`
	} `json:"trust"`
}

func (a *authServer) artifactVersion(kind, ns, name, ver string) versionView {
	a.t.Helper()
	var v versionView
	if err := json.Unmarshal(a.expect(http.StatusOK, "pub", "GET", "/api/v1/artifacts/"+kind+"/"+ns+"/"+name+"/versions/"+ver, nil, nil), &v); err != nil {
		a.t.Fatal(err)
	}
	return v
}

// TestHTTP_RealSkilArtifactEndToEnd drives the real HTTP server with a package,
// provenance and evidence generated by the real skil toolchain (see testdata README).
func TestHTTP_RealSkilArtifactEndToEnd(t *testing.T) {
	a := newAuthServer(t)
	dir := "../trust/testdata/skil/"
	read := func(n string) []byte {
		b, err := os.ReadFile(dir + n)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	tgz, prov, evidence := read("demo-skill.tgz"), read("provenance.json"), read("evidence-v1.json")
	digest := trusttest.Sha256Hex(tgz)
	a.registerKey("acme", strings.TrimSpace(string(read("provenance-public-key.b64"))), "provenance")
	a.registerKey("acme", strings.TrimSpace(string(read("evidence-public-key.b64"))), "evidence")
	path := "/api/v1/artifacts/skill/acme/demo-skill/versions/1.0.0"

	// Tampering with the package after signing: provenance no longer binds the bytes -> refused, nothing stored.
	tampered := append(append([]byte{}, tgz...), 0)
	a.expect(http.StatusUnprocessableEntity, "pub", "PUT", "/api/v1/artifacts/skill/acme/demo-skill/versions/1.0.0", tampered,
		map[string]string{"Content-Type": "application/gzip", api.ProvenanceHeader: base64.StdEncoding.EncodeToString(prov)})
	a.expect(http.StatusNotFound, "pub", "GET", path, nil, nil)

	a.expect(http.StatusCreated, "pub", "PUT", path, tgz, map[string]string{"Content-Type": "application/gzip", api.ProvenanceHeader: base64.StdEncoding.EncodeToString(prov)})
	v := a.artifactVersion("skill", "acme", "demo-skill", "1.0.0")
	if v.SignatureStatus != "verified" || v.ScanStatus != "pending" || v.DigestSHA256 != digest || v.Trust == nil || !strings.HasPrefix(v.Trust.SignerKeyID, "sha256:") {
		t.Fatalf("unexpected version view: %+v", v)
	}

	// Not promotable until a scan passed, whoever asks.
	promote := toJSON(map[string]string{"version": "1.0.0", "channel": "stable"})
	a.expect(http.StatusBadRequest, "prom", "POST", "/api/v1/artifacts/skill/acme/demo-skill/promotions", promote, nil)

	// The legacy skil 944c32c evidence predates subject.tree_digest (skil #131): it cannot be bound to the tree of the stored package and is
	// refused, whatever it claims; the status does not move.
	out := a.expect(http.StatusUnprocessableEntity, "pub", "PUT", path+"/attestations", evidence, nil)
	if !strings.Contains(string(out), "subject.tree_digest") {
		t.Fatalf("legacy evidence refusal: %s", out)
	}
	if v := a.artifactVersion("skill", "acme", "demo-skill", "1.0.0"); v.ScanStatus != "pending" {
		t.Fatalf("refused evidence changed the scan: %+v", v)
	}
	// Evidence bound to the stored tree of the REAL skil package (computed independently by trusttest): statuses are derived, not supplied.
	evSigner := trusttest.NewSigner()
	a.registerKey("acme", evSigner.PubB64, "evidence")
	opts := trusttest.PassingEvidence(digest, "demo-skill", "1.0.0", a.clock.Add(-time.Hour))
	opts.TreeDigest = trusttest.TreeDigest(tgz)
	out = a.expect(http.StatusOK, "pub", "PUT", path+"/attestations", trusttest.JSON(evSigner.Evidence(opts)), nil)
	if !strings.Contains(string(out), `"scan_status":"passed"`) {
		t.Fatalf("evidence response: %s", out)
	}
	if v := a.artifactVersion("skill", "acme", "demo-skill", "1.0.0"); v.ScanStatus != "passed" {
		t.Fatalf("scan not passed: %+v", v)
	}

	// Separation of duties.
	for _, user := range []string{"pub", "maint", "own", "eve"} {
		code, _ := a.do(user, "POST", "/api/v1/artifacts/skill/acme/demo-skill/promotions", promote, nil)
		if code != http.StatusForbidden {
			t.Errorf("%s must not promote, got %d", user, code)
		}
	}
	a.expect(http.StatusOK, "prom", "POST", "/api/v1/artifacts/skill/acme/demo-skill/promotions", promote, nil)

	// Download serves exactly the signed bytes.
	code, body := a.do("pub", "GET", path+"/download", nil, nil)
	if code != http.StatusOK || trusttest.Sha256Hex(body) != digest {
		t.Fatalf("download: %d digest=%s", code, trusttest.Sha256Hex(body))
	}
}

func TestHTTP_BypassesAreClosed(t *testing.T) {
	a := newAuthServer(t)
	signer := trusttest.NewSigner()
	a.registerKey("acme", signer.PubB64, "provenance")
	pkg := buildTgzPackage(t, "acme", "bypass-skill", "1.0.0")
	digest := trusttest.Sha256Hex(pkg)
	tree := trusttest.TreeDigest(pkg)
	skillPath := "/api/v1/skills/acme/bypass-skill/versions/1.0.0"

	t.Run("legacy signature header never yields a status", func(t *testing.T) {
		a.expect(http.StatusCreated, "pub", "PUT", skillPath, pkg, map[string]string{"Content-Type": "application/gzip", "X-SkillForge-Signature": "local-sha256:" + digest})
		var v versionView
		_ = json.Unmarshal(a.expect(http.StatusOK, "pub", "GET", skillPath, nil, nil), &v)
		if v.SignatureStatus != "unsigned" {
			t.Fatalf("header must not set status, got %q", v.SignatureStatus)
		}
	})

	t.Run("client settable attestation status is gone", func(t *testing.T) {
		for _, body := range []map[string]string{{"signature_status": "verified", "scan_status": "passed"}, {"scan_status": "passed"}, {"signature_status": "signed"}} {
			code, _ := a.do("pub", "PUT", "/api/v1/artifacts/skill/acme/bypass-skill/versions/1.0.0/attestations", toJSON(body), nil)
			if code != http.StatusBadRequest {
				t.Errorf("legacy body %v must be rejected, got %d", body, code)
			}
			code, _ = a.do("admin", "PUT", "/api/v1/artifacts/skill/acme/bypass-skill/versions/1.0.0/attestations", toJSON(body), nil)
			if code != http.StatusBadRequest {
				t.Errorf("even admin cannot set status: %v got %d", body, code)
			}
		}
		if v := a.artifactVersion("skill", "acme", "bypass-skill", "1.0.0"); v.SignatureStatus != "unsigned" || v.ScanStatus != "pending" {
			t.Fatalf("status changed: %+v", v)
		}
	})

	t.Run("unverified predicate attestations never count", func(t *testing.T) {
		body := toJSON(map[string]interface{}{"type": "scan", "digest": digest, "predicate": map[string]interface{}{"version": 1, "status": "passed", "subject": map[string]string{"sha256": digest}}})
		a.expect(http.StatusCreated, "maint", "POST", "/api/v1/artifacts/skill/acme/bypass-skill/versions/1.0.0/attestations", body, nil)
		out := a.expect(http.StatusOK, "pub", "GET", "/api/v1/artifacts/skill/acme/bypass-skill/versions/1.0.0/attestations", nil, nil)
		if !strings.Contains(string(out), `"verified":false`) {
			t.Fatalf("predicate attestation must be flagged unverified: %s", out)
		}
		if v := a.artifactVersion("skill", "acme", "bypass-skill", "1.0.0"); v.ScanStatus != "pending" {
			t.Fatalf("scan status changed by unverified attestation: %+v", v)
		}
	})

	t.Run("invalid provenance refuses the publish", func(t *testing.T) {
		stranger := trusttest.NewSigner()
		other := buildTgzPackage(t, "acme", "bypass-skill", "2.0.0")
		p2 := "/api/v1/skills/acme/bypass-skill/versions/2.0.0"
		a.expect(http.StatusUnprocessableEntity, "pub", "PUT", p2, other, provHeader(stranger.Provenance(trusttest.Sha256Hex(other))))
		a.expect(http.StatusUnprocessableEntity, "pub", "PUT", p2, other, provHeader(signer.Provenance(digest))) // right key, other artifact's digest
		a.expect(http.StatusBadRequest, "pub", "PUT", p2, other, map[string]string{"Content-Type": "application/gzip", api.ProvenanceHeader: "not base64 !!"})
		a.expect(http.StatusBadRequest, "pub", "PUT", p2, other, map[string]string{"Content-Type": "application/gzip", api.ProvenanceHeader: base64.StdEncoding.EncodeToString([]byte(`{"payloadType":"x","extra":1}`))})
		a.expect(http.StatusNotFound, "pub", "GET", p2, nil, nil)
		a.expect(http.StatusCreated, "pub", "PUT", p2, other, provHeader(signer.Provenance(trusttest.Sha256Hex(other))))
		var v versionView
		_ = json.Unmarshal(a.expect(http.StatusOK, "pub", "GET", p2, nil, nil), &v)
		if v.SignatureStatus != "verified" {
			t.Fatalf("valid provenance must verify: %+v", v)
		}
	})

	t.Run("evidence with wrong subject or signer is refused", func(t *testing.T) {
		ev := trusttest.NewSigner()
		a.registerKey("acme", ev.PubB64, "evidence")
		path := "/api/v1/artifacts/skill/acme/bypass-skill/versions/1.0.0/attestations"
		wrong := ev.Evidence(trusttest.PassingEvidence(strings.Repeat("9", 64), "bypass-skill", "1.0.0", a.clock.Add(-time.Hour)))
		a.expect(http.StatusUnprocessableEntity, "pub", "PUT", path, trusttest.JSON(wrong), nil)
		forged := trusttest.NewSigner().EvidenceAs(withTree(trusttest.PassingEvidence(digest, "bypass-skill", "1.0.0", a.clock.Add(-time.Hour)), tree), ev.KeyID)
		a.expect(http.StatusUnprocessableEntity, "pub", "PUT", path, trusttest.JSON(forged), nil)
		expired := ev.Evidence(withTree(trusttest.PassingEvidence(digest, "bypass-skill", "1.0.0", a.clock.Add(-72*time.Hour)), tree))
		a.expect(http.StatusUnprocessableEntity, "pub", "PUT", path, trusttest.JSON(expired), nil)
		if v := a.artifactVersion("skill", "acme", "bypass-skill", "1.0.0"); v.ScanStatus != "pending" {
			t.Fatalf("scan changed: %+v", v)
		}
		a.expect(http.StatusOK, "pub", "PUT", path, trusttest.JSON(ev.Evidence(withTree(trusttest.PassingEvidence(digest, "bypass-skill", "1.0.0", a.clock.Add(-time.Hour)), tree))), nil)
	})

	t.Run("unclaimed namespace cannot be claimed by publishing", func(t *testing.T) {
		data := buildTgzPackage(t, "free", "grab", "1.0.0")
		a.expect(http.StatusForbidden, "eve", "PUT", "/api/v1/skills/free/grab/versions/1.0.0", data, gz)
		a.expect(http.StatusForbidden, "eve", "PUT", "/api/v1/artifacts/skill/free/grab/versions/1.0.0", data, gz)
		a.expect(http.StatusForbidden, "eve", "PUT", "/api/v1/namespaces/free/members", toJSON(map[string]string{"username": "eve", "role": "owner"}), nil)
		if members, _ := a.reg.ListNamespaceMembers(context.Background(), "free"); len(members) != 0 {
			t.Fatalf("namespace was claimed: %+v", members)
		}
		a.expect(http.StatusCreated, "admin", "PUT", "/api/v1/skills/free/grab/versions/1.0.0", data, gz) // admin approval path
		if members, _ := a.reg.ListNamespaceMembers(context.Background(), "free"); len(members) != 0 {
			t.Fatalf("admin publish must not create ownership: %+v", members)
		}
	})

	t.Run("roles: reader and promoter cannot publish, publisher cannot administer", func(t *testing.T) {
		data := buildTgzPackage(t, "acme", "roles-skill", "1.0.0")
		a.expect(http.StatusForbidden, "prom", "PUT", "/api/v1/skills/acme/roles-skill/versions/1.0.0", data, gz)
		a.expect(http.StatusForbidden, "eve", "PUT", "/api/v1/skills/acme/roles-skill/versions/1.0.0", data, gz)
		for _, user := range []string{"pub", "own", "maint", "prom", "eve"} {
			a.expect(http.StatusForbidden, user, "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": trusttest.NewSigner().PubB64, "usage": "provenance"}), nil)
			a.expect(http.StatusForbidden, user, "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": signer.KeyID, "reason": "x"}), nil)
			a.expect(http.StatusForbidden, user, "POST", "/api/v1/namespaces/acme/keys/rotate", toJSON(map[string]string{"key_id": signer.KeyID, "new_public_key": trusttest.NewSigner().PubB64}), nil)
		}
		// owner can manage members but cannot mint promoters; admin can.
		a.expect(http.StatusForbidden, "own", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "pub", "role": "promoter"}), nil)
		a.expect(http.StatusOK, "own", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "eve", "role": "reader"}), nil)
		a.expect(http.StatusOK, "admin", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "eve", "role": "promoter"}), nil)
	})

	t.Run("activation approval needs a promoter, never the publisher", func(t *testing.T) {
		for _, user := range []string{"pub", "maint", "own"} {
			for _, action := range []string{"approve", "activate"} {
				a.expect(http.StatusForbidden, user, "POST", "/api/v1/activations/skill/acme/bypass-skill/actions", toJSON(map[string]string{"action": action, "version": "1.0.0"}), nil)
			}
		}
	})

	t.Run("tags and unyank need a promoter", func(t *testing.T) {
		for _, user := range []string{"pub", "maint", "own"} {
			a.expect(http.StatusForbidden, user, "PUT", "/api/v1/skills/acme/bypass-skill/dist-tags/stable", toJSON(map[string]string{"version": "1.0.0"}), nil)
			a.expect(http.StatusForbidden, user, "POST", "/api/v1/skills/acme/bypass-skill/versions/1.0.0/unyank", toJSON(map[string]string{}), nil)
		}
	})

	t.Run("republishing other bytes under a published version fails", func(t *testing.T) {
		a.expect(http.StatusConflict, "pub", "PUT", skillPath, append(append([]byte{}, pkg...), 0), gz)
		if v := a.artifactVersion("skill", "acme", "bypass-skill", "1.0.0"); v.DigestSHA256 != digest {
			t.Fatalf("digest replaced: %+v", v)
		}
	})
}

func TestHTTP_WithdrawnVersionsAndForensicRead(t *testing.T) {
	a := newAuthServer(t)
	signer := trusttest.NewSigner()
	a.registerKey("acme", signer.PubB64, "provenance")
	pkg := buildTgzPackage(t, "acme", "wd-skill", "1.0.0")
	path := "/api/v1/skills/acme/wd-skill/versions/1.0.0"
	a.expect(http.StatusCreated, "pub", "PUT", path, pkg, provHeader(signer.Provenance(trusttest.Sha256Hex(pkg))))
	a.expect(http.StatusOK, "eve", "GET", path+"/download", nil, nil)

	// yanked -> 410 for everybody, forensic only for administrators
	a.expect(http.StatusOK, "maint", "POST", path+"/yank", toJSON(map[string]string{"reason": "bad"}), nil)
	a.expect(http.StatusGone, "pub", "GET", path+"/download", nil, nil)
	a.expect(http.StatusGone, "pub", "GET", "/api/v1/artifacts/skill/acme/wd-skill/versions/1.0.0/download", nil, nil)
	a.expect(http.StatusForbidden, "own", "GET", path+"/download?forensic=true", nil, nil)
	body := a.expect(http.StatusOK, "admin", "GET", path+"/download?forensic=true", nil, nil)
	if trusttest.Sha256Hex(body) != trusttest.Sha256Hex(pkg) {
		t.Fatal("forensic read returned different bytes")
	}
	a.expect(http.StatusForbidden, "maint", "POST", path+"/unyank", toJSON(map[string]string{}), nil)
	a.expect(http.StatusOK, "prom", "POST", path+"/unyank", toJSON(map[string]string{}), nil)
	a.expect(http.StatusOK, "eve", "GET", path+"/download", nil, nil)

	// key revocation rejects what the key vouched for, and the registry stops serving it
	a.expect(http.StatusBadRequest, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": signer.KeyID}), nil) // reason required
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": signer.KeyID, "reason": "compromised"}), nil)
	a.expect(http.StatusGone, "pub", "GET", path+"/download", nil, nil)
	if v := a.artifactVersion("skill", "acme", "wd-skill", "1.0.0"); v.SignatureStatus != "rejected" {
		t.Fatalf("expected rejected, got %+v", v)
	}
	a.expect(http.StatusOK, "admin", "GET", path+"/download?forensic=true", nil, nil)

	// key listing exposes lifecycle, never private material
	out := a.expect(http.StatusOK, "pub", "GET", "/api/v1/namespaces/acme/keys", nil, nil)
	if !strings.Contains(string(out), `"status":"revoked"`) {
		t.Fatalf("key list: %s", out)
	}
	// registration with a mismatching claimed key id is refused
	a.expect(http.StatusBadRequest, "admin", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": trusttest.NewSigner().PubB64, "usage": "evidence", "key_id": signer.KeyID}), nil)
	// rotation through the API
	k1 := trusttest.NewSigner()
	a.registerKey("acme", k1.PubB64, "evidence")
	a.expect(http.StatusCreated, "admin", "POST", "/api/v1/namespaces/acme/keys/rotate", toJSON(map[string]string{"key_id": k1.KeyID, "new_public_key": trusttest.NewSigner().PubB64}), nil)
	a.expect(http.StatusConflict, "admin", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": k1.PubB64, "usage": "evidence"}), nil)
}
