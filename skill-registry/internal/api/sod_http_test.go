package api_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/auth"
	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// eligibleSkill publishes a skill version as `publisher` with verified provenance and accepts passing signed evidence for it,
// so that the only thing standing between it and promotion is separation of duties and the promoter role.
func (a *authServer) eligibleSkill(publisher, name, version string, prov, ev *trusttest.Signer) {
	a.t.Helper()
	pkg := buildTgzPackage(a.t, "acme", name, version)
	digest := trusttest.Sha256Hex(pkg)
	a.expect(http.StatusCreated, publisher, "PUT", "/api/v1/skills/acme/"+name+"/versions/"+version, pkg, provHeader(prov.Provenance(digest)))
	opts := withTree(trusttest.PassingEvidence(digest, name, version, a.clock.Add(-time.Hour)), trusttest.TreeDigest(pkg))
	a.expect(http.StatusOK, publisher, "PUT", "/api/v1/artifacts/skill/acme/"+name+"/versions/"+version+"/attestations", trusttest.JSON(ev.Evidence(opts)), nil)
}

type auditRow struct {
	action, actor, name, message string
	success                      bool
}

func (a *authServer) sodDenials() []auditRow {
	a.t.Helper()
	rows, err := a.repo.GetDB().QueryContext(context.Background(), `SELECT action, actor, COALESCE(name, ''), COALESCE(message, ''), success FROM audit_log WHERE action = 'sod.denied' ORDER BY id`)
	if err != nil {
		a.t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var success int
		if err := rows.Scan(&r.action, &r.actor, &r.name, &r.message, &success); err != nil {
			a.t.Fatal(err)
		}
		r.success = success != 0
		out = append(out, r)
	}
	return out
}

func (a *authServer) hasDenial(actor, name, contains string) bool {
	for _, r := range a.sodDenials() {
		if r.actor == actor && r.name == name && !r.success && strings.Contains(r.message, contains) {
			return true
		}
	}
	return false
}

// ADP-E06-R009 / ADP-E07-R008: the publisher of a version can never take a promotion decision on it, whatever roles it holds;
// promotion needs the distinct promoter role; every refusal leaves an audit record.
func TestSoD_PublisherCannotPromoteOwnVersion(t *testing.T) {
	a := newAuthServer(t)
	prov, ev := trusttest.NewSigner(), trusttest.NewSigner()
	a.registerKey("acme", prov.PubB64, "provenance")
	a.registerKey("acme", ev.PubB64, "evidence")
	promote := toJSON(map[string]string{"version": "1.0.0", "channel": "stable"})
	tag := toJSON(map[string]string{"version": "1.0.0"})

	t.Run("an administrator that published is refused every promotion decision", func(t *testing.T) {
		a.eligibleSkill("admin", "admin-made", "1.0.0", prov, ev)
		out := a.expect(http.StatusForbidden, "admin", "POST", "/api/v1/artifacts/skill/acme/admin-made/promotions", promote, nil)
		if !strings.Contains(string(out), "SELF_PROMOTION_FORBIDDEN") {
			t.Fatalf("expected SELF_PROMOTION_FORBIDDEN: %s", out)
		}
		a.expect(http.StatusForbidden, "admin", "PUT", "/api/v1/skills/acme/admin-made/dist-tags/stable", tag, nil)
		act := "/api/v1/activations/skill/acme/admin-made/actions"
		a.expect(http.StatusOK, "maint", "POST", act, toJSON(map[string]string{"action": "install", "version": "1.0.0"}), nil)
		for _, action := range []string{"approve", "activate"} {
			out := a.expect(http.StatusForbidden, "admin", "POST", act, toJSON(map[string]string{"action": action, "version": "1.0.0"}), nil)
			if !strings.Contains(string(out), "SELF_PROMOTION_FORBIDDEN") {
				t.Fatalf("%s: expected SELF_PROMOTION_FORBIDDEN: %s", action, out)
			}
			a.expect(http.StatusOK, "prom", "POST", act, toJSON(map[string]string{"action": action, "version": "1.0.0"}), nil)
		}
		for _, decision := range []string{"promote", "dist-tag", "activation"} {
			if !a.hasDenial("admin", "admin-made", decision) {
				t.Errorf("no sod.denied audit record for %s: %+v", decision, a.sodDenials())
			}
		}
		// A different principal holding the promoter role is allowed.
		a.expect(http.StatusOK, "prom", "POST", "/api/v1/artifacts/skill/acme/admin-made/promotions", promote, nil)
		a.expect(http.StatusOK, "prom", "PUT", "/api/v1/skills/acme/admin-made/dist-tags/stable", tag, nil)
	})

	t.Run("a publisher later granted the promoter role still cannot promote what it published", func(t *testing.T) {
		a.eligibleSkill("pub", "pub-made", "1.0.0", prov, ev)
		a.expect(http.StatusOK, "admin", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "pub", "role": "promoter"}), nil)
		t.Cleanup(func() {
			_ = a.repo.UpsertNamespaceMember(context.Background(), &metadata.NamespaceMember{Namespace: "acme", Username: "pub", Role: "publisher"})
		})
		out := a.expect(http.StatusForbidden, "pub", "POST", "/api/v1/artifacts/skill/acme/pub-made/promotions", promote, nil)
		if !strings.Contains(string(out), "SELF_PROMOTION_FORBIDDEN") {
			t.Fatalf("expected SELF_PROMOTION_FORBIDDEN: %s", out)
		}
		a.expect(http.StatusForbidden, "pub", "PUT", "/api/v1/skills/acme/pub-made/dist-tags/stable", tag, nil)
		if !a.hasDenial("pub", "pub-made", "promote") {
			t.Errorf("no sod.denied audit record: %+v", a.sodDenials())
		}
		a.expect(http.StatusOK, "prom", "POST", "/api/v1/artifacts/skill/acme/pub-made/promotions", promote, nil)
	})

	t.Run("missing promoter role is refused and audited", func(t *testing.T) {
		a.eligibleSkill("pub", "norole", "1.0.0", prov, ev)
		for _, user := range []string{"eve", "cons", "maint", "own"} {
			a.expect(http.StatusForbidden, user, "POST", "/api/v1/artifacts/skill/acme/norole/promotions", promote, nil)
		}
		found := false
		for _, r := range a.sodDenials() {
			if r.actor == "eve" && !r.success && strings.Contains(r.message, "promoter role required") {
				found = true
			}
		}
		if !found {
			t.Errorf("no sod.denied audit record for a missing role: %+v", a.sodDenials())
		}
		// Anonymous callers never reach the decision.
		a.expect(http.StatusUnauthorized, "nobody", "POST", "/api/v1/artifacts/skill/acme/norole/promotions", promote, nil)
		var promos []metadata.Promotion
		if p, err := a.reg.ListPromotions(context.Background(), "skill", "acme", "norole"); err == nil {
			promos = p
		}
		if len(promos) != 0 {
			t.Fatalf("refused promotions were recorded: %+v", promos)
		}
	})

	t.Run("unyank is a promotion decision: never by the publisher", func(t *testing.T) {
		a.eligibleSkill("admin", "yanked", "1.0.0", prov, ev)
		path := "/api/v1/skills/acme/yanked/versions/1.0.0"
		a.expect(http.StatusOK, "maint", "POST", path+"/yank", toJSON(map[string]string{"reason": "test"}), nil)
		out := a.expect(http.StatusForbidden, "admin", "POST", path+"/unyank", toJSON(map[string]string{}), nil)
		if !strings.Contains(string(out), "SELF_PROMOTION_FORBIDDEN") {
			t.Fatalf("expected SELF_PROMOTION_FORBIDDEN: %s", out)
		}
		a.expect(http.StatusGone, "eve", "GET", path+"/download", nil, nil)
		if !a.hasDenial("admin", "yanked", "unyank") {
			t.Errorf("no sod.denied audit record for unyank: %+v", a.sodDenials())
		}
		a.expect(http.StatusOK, "prom", "POST", path+"/unyank", toJSON(map[string]string{}), nil)
		a.expect(http.StatusOK, "eve", "GET", path+"/download", nil, nil)
	})
}

// ADP-E06-R007: administrator authority needs an administrator principal AND an admin-scoped credential. A narrowly scoped
// credential of an administrator account (here a read/write token) does not elevate.
func TestSoD_AdminAuthorityNeedsAdminScopedCredential(t *testing.T) {
	a := newAuthServer(t)
	users := a.authUsers()
	admin, err := users.GetUser(context.Background(), "admin")
	if err != nil {
		t.Fatal(err)
	}
	tok, err := users.CreateToken(context.Background(), admin.ID, "narrow", []string{"read", "write"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	a.tokens["admin-rw"] = tok.Token
	prov, ev := trusttest.NewSigner(), trusttest.NewSigner()
	a.registerKey("acme", prov.PubB64, "provenance")
	a.registerKey("acme", ev.PubB64, "evidence")
	a.eligibleSkill("pub", "scoped", "1.0.0", prov, ev)

	promote := toJSON(map[string]string{"version": "1.0.0", "channel": "stable"})
	a.expect(http.StatusForbidden, "admin-rw", "POST", "/api/v1/artifacts/skill/acme/scoped/promotions", promote, nil)
	a.expect(http.StatusForbidden, "admin-rw", "PUT", "/api/v1/skills/free/x/versions/1.0.0", buildTgzPackage(t, "free", "x", "1.0.0"), gz)
	a.expect(http.StatusForbidden, "admin-rw", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "eve", "role": "promoter"}), nil)
	a.expect(http.StatusForbidden, "admin-rw", "GET", "/api/v1/skills/acme/scoped/versions/1.0.0/download?forensic=true", nil, nil)
	a.expect(http.StatusForbidden, "admin-rw", "POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": trusttest.NewSigner().PubB64, "usage": "evidence"}), nil)
	// The same account with its admin-scoped credential keeps administrator authority.
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/artifacts/skill/acme/scoped/promotions", promote, nil)
}

func (a *authServer) authUsers() *auth.UserRepository {
	a.t.Helper()
	r, err := auth.NewUserRepository(a.repo.GetDB())
	if err != nil {
		a.t.Fatal(err)
	}
	return r
}

// ADP-E06-R032: no namespace role, the maintainer and owner included, can self-assert a trust status; every write path that
// takes a body leaves signature_status/scan_status as the server derived them.
func TestSoD_NoRoleCanSelfAssertTrustStatus(t *testing.T) {
	a := newAuthServer(t)
	pkg := buildTgzPackage(t, "acme", "assert", "1.0.0")
	a.expect(http.StatusCreated, "pub", "PUT", "/api/v1/skills/acme/assert/versions/1.0.0", pkg, gz)
	base := "/api/v1/artifacts/skill/acme/assert"
	claims := []map[string]string{{"signature_status": "verified", "scan_status": "passed"}, {"scan_status": "passed"}, {"signature_status": "verified"}}
	for _, user := range []string{"pub", "maint", "own", "prom", "admin"} {
		for _, body := range claims {
			// 400 (refused body) or 403 (no publishing role, the promoter): never a 2xx.
			if code, out := a.do(user, "PUT", base+"/versions/1.0.0/attestations", toJSON(body), nil); code != http.StatusBadRequest && code != http.StatusForbidden {
				t.Errorf("%s self-asserting %v via attestations: want 400/403, got %d %s", user, body, code, out)
			}
			a.do(user, "PATCH", base+"/versions/1.0.0", toJSON(body), nil)
			a.do(user, "PATCH", base, toJSON(body), nil)
		}
	}
	if v := a.artifactVersion("skill", "acme", "assert", "1.0.0"); v.SignatureStatus != "unsigned" || v.ScanStatus != "pending" {
		t.Fatalf("a client changed a server-derived status: %+v", v)
	}
	// Not eligible, therefore not promotable or resolvable.
	a.expect(http.StatusBadRequest, "prom", "POST", base+"/promotions", toJSON(map[string]string{"version": "1.0.0", "channel": "stable"}), nil)
	if code, _ := a.do("cons", "GET", "/api/v1/skills/acme/assert/resolve?constraint=1.0.0", nil, nil); code < 400 {
		t.Fatalf("an unverified version resolved: %d", code)
	}
}
