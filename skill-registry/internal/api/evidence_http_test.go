package api_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// evidenceFixture publishes a provenance-verified skill version and gets scan evidence accepted for it.
type evidenceFixture struct {
	a        *authServer
	prov, ev *trusttest.Signer
}

func newEvidenceFixture(t *testing.T) *evidenceFixture {
	t.Helper()
	a := newAuthServer(t)
	f := &evidenceFixture{a: a, prov: trusttest.NewSigner(), ev: trusttest.NewSigner()}
	a.registerKey("acme", f.prov.PubB64, "provenance")
	a.registerKey("acme", f.ev.PubB64, "evidence")
	return f
}

type accepted struct {
	version string
	digest  string // package digest, hex
	tree    string // skillspec tree digest of the package
	evRaw   []byte // exact evidence bytes submitted
	evRef   string // evidence reference digest ("sha256:...")
}

func (f *evidenceFixture) publish(t *testing.T, name, version string, signed bool) accepted {
	t.Helper()
	pkg := buildTgzPackage(t, "acme", name, version)
	d := trusttest.Sha256Hex(pkg)
	headers := gz
	if signed {
		headers = provHeader(f.prov.Provenance(d))
	}
	f.a.expect(http.StatusCreated, "pub", "PUT", "/api/v1/skills/acme/"+name+"/versions/"+version, pkg, headers)
	return accepted{version: version, digest: d, tree: trusttest.TreeDigest(pkg)}
}

func (f *evidenceFixture) attest(t *testing.T, name string, ac accepted, age time.Duration) accepted {
	t.Helper()
	raw := trusttest.JSON(f.ev.Evidence(withTree(trusttest.PassingEvidence(ac.digest, name, ac.version, f.a.clock.Add(-age)), ac.tree)))
	out := f.a.expect(http.StatusOK, "pub", "PUT", "/api/v1/artifacts/skill/acme/"+name+"/versions/"+ac.version+"/attestations", raw, nil)
	var o struct {
		EvidenceDigest string `json:"evidence_digest"`
	}
	if err := json.Unmarshal(out, &o); err != nil || !strings.HasPrefix(o.EvidenceDigest, "sha256:") {
		t.Fatalf("attestation answer: %s (%v)", out, err)
	}
	ac.evRaw, ac.evRef = raw, o.EvidenceDigest
	return ac
}

// withTree binds evidence options to a package tree (subject.tree_digest), as skil >= #131 emits it.
func withTree(o trusttest.EvidenceOpts, tree string) trusttest.EvidenceOpts {
	o.TreeDigest = tree
	return o
}

func evPath(name, version, digest string) string {
	p := "/api/v1/skills/acme/" + name + "/versions/" + version + "/evidence"
	if digest != "" {
		p += "/" + digest
	}
	return p
}

func sha256Ref(b []byte) string { s := sha256.Sum256(b); return "sha256:" + hex.EncodeToString(s[:]) }

func TestEvidence_RetrievalReturnsExactStoredBytes(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	ac := f.attest(t, "ev-skill", f.publish(t, "ev-skill", "1.0.0", true), time.Hour)
	if ac.evRef != sha256Ref(ac.evRaw) {
		t.Fatalf("reference digest %s is not the sha256 of the submitted bytes %s", ac.evRef, sha256Ref(ac.evRaw))
	}

	req, _ := http.NewRequest("GET", a.srv.URL+evPath("ev-skill", "1.0.0", ac.evRef), nil)
	req.Header.Set("Authorization", "Bearer "+a.tokens["cons"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body := make([]byte, len(ac.evRaw)+10)
	n, _ := resp.Body.Read(body)
	for n < len(ac.evRaw) { // drain fully
		m, e := resp.Body.Read(body[n:])
		n += m
		if e != nil {
			break
		}
	}
	body = body[:n]
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if string(body) != string(ac.evRaw) {
		t.Fatalf("the response is not byte-identical to the accepted envelope:\n got %q\nwant %q", body, ac.evRaw)
	}
	if got := resp.Header.Get("X-Evidence-Digest"); got != ac.evRef || sha256Ref(body) != ac.evRef {
		t.Fatalf("digest header %q / body digest %q / reference %q", got, sha256Ref(body), ac.evRef)
	}
	if resp.Header.Get("Content-Type") != "application/vnd.dsse.envelope.v1+json" {
		t.Errorf("content type %q", resp.Header.Get("Content-Type"))
	}

	// The version record points to the accepted reference.
	var v struct {
		Trust struct {
			ScanEvidenceRef string `json:"scan_evidence_ref"`
			ProvenanceRef   string `json:"provenance_ref"`
		} `json:"trust"`
	}
	if err := json.Unmarshal(a.expect(http.StatusOK, "pub", "GET", "/api/v1/artifacts/skill/acme/ev-skill/versions/1.0.0", nil, nil), &v); err != nil {
		t.Fatal(err)
	}
	if v.Trust.ScanEvidenceRef != ac.evRef || !strings.HasPrefix(v.Trust.ProvenanceRef, "sha256:") {
		t.Fatalf("version record pointers: %+v", v.Trust)
	}
	// The generic artifact route serves the same bytes.
	if code, out := a.do("cons", "GET", "/api/v1/artifacts/skill/acme/ev-skill/versions/1.0.0/evidence/"+ac.evRef, nil, nil); code != http.StatusOK || string(out) != string(ac.evRaw) {
		t.Fatalf("artifact route: %d", code)
	}
	// The listing names the current references.
	var list struct {
		Current map[string]struct {
			Digest string `json:"digest"`
		} `json:"current"`
	}
	if err := json.Unmarshal(a.expect(http.StatusOK, "cons", "GET", evPath("ev-skill", "1.0.0", ""), nil, nil), &list); err != nil || list.Current["scan"].Digest != ac.evRef {
		t.Fatalf("listing: %+v %v", list, err)
	}
}

func TestEvidence_AuthenticationAndTenantAuthorisation(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	ac := f.attest(t, "ev-skill", f.publish(t, "ev-skill", "1.0.0", true), time.Hour)
	path := evPath("ev-skill", "1.0.0", ac.evRef)

	if code, _ := a.do("", "GET", path, nil, nil); code != http.StatusUnauthorized {
		t.Errorf("anonymous: want 401, got %d", code)
	}
	if code, _ := a.do("eve", "GET", path, nil, nil); code != http.StatusForbidden {
		t.Errorf("authenticated user without membership: want 403, got %d", code)
	}
	if code, _ := a.do("cons2", "GET", path, nil, nil); code != http.StatusForbidden {
		t.Errorf("consumer of ANOTHER namespace: want 403, got %d", code)
	}
	for _, user := range []string{"cons", "pub", "prom", "maint", "own", "admin"} {
		if code, _ := a.do(user, "GET", path, nil, nil); code != http.StatusOK {
			t.Errorf("%s must be able to read evidence of the namespace, got %d", user, code)
		}
	}
	// The consumer role is least privilege: it reads evidence and nothing else.
	for _, c := range []struct {
		method, path string
		body         []byte
		headers      map[string]string
	}{
		{"PUT", "/api/v1/skills/acme/other/versions/1.0.0", buildTgzPackage(t, "acme", "other", "1.0.0"), gz},
		{"POST", "/api/v1/artifacts/skill/acme/ev-skill/promotions", toJSON(map[string]string{"version": "1.0.0", "channel": "stable"}), nil},
		{"POST", "/api/v1/skills/acme/ev-skill/versions/1.0.0/yank", toJSON(map[string]string{"reason": "x"}), nil},
		{"PUT", "/api/v1/artifacts/skill/acme/ev-skill/versions/1.0.0/attestations", ac.evRaw, nil},
		{"POST", "/api/v1/namespaces/acme/keys", toJSON(map[string]string{"public_key": f.ev.PubB64, "usage": "evidence"}), nil},
	} {
		if code, _ := a.do("cons", c.method, c.path, c.body, c.headers); code != http.StatusForbidden {
			t.Errorf("consumer %s %s: want 403, got %d", c.method, c.path, code)
		}
	}
	// forensic reads are for administrators only.
	if code, _ := a.do("cons", "GET", path+"?forensic=true", nil, nil); code != http.StatusForbidden {
		t.Errorf("consumer forensic: want 403, got %d", code)
	}
	// Only an administrator can grant the consumer role? No: owners manage membership; the role carries no write power.
	a.expect(http.StatusOK, "own", "PUT", "/api/v1/namespaces/acme/members", toJSON(map[string]string{"username": "eve", "role": "consumer"}), nil)
	if code, _ := a.do("eve", "GET", path, nil, nil); code != http.StatusOK {
		t.Errorf("after the grant the consumer must read, got %d", code)
	}
}

func TestEvidence_OtherDigestAndMalformedDigest(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	one := f.attest(t, "ev-skill", f.publish(t, "ev-skill", "1.0.0", true), time.Hour)
	two := f.attest(t, "ev-skill", f.publish(t, "ev-skill", "1.1.0", true), time.Hour)
	if one.evRef == two.evRef {
		t.Fatal("different versions must have different evidence")
	}
	// Evidence of another version is not served under this version's coordinates.
	a.expect(http.StatusNotFound, "cons", "GET", evPath("ev-skill", "1.0.0", two.evRef), nil, nil)
	a.expect(http.StatusNotFound, "cons", "GET", evPath("ev-skill", "1.0.0", "sha256:"+strings.Repeat("0", 64)), nil, nil)
	for _, bad := range []string{"sha256:xyz", strings.TrimPrefix(one.evRef, "sha256:"), strings.ToUpper(one.evRef), "md5:abc"} {
		a.expect(http.StatusNotFound, "cons", "GET", evPath("ev-skill", "1.0.0", bad), nil, nil)
	}
	a.expect(http.StatusNotFound, "cons", "GET", evPath("ev-skill", "9.9.9", one.evRef), nil, nil)
}

func TestEvidence_AcceptedEvidenceIsNeverReplaced(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	first := f.attest(t, "ev-skill", f.publish(t, "ev-skill", "1.0.0", true), 2*time.Hour)

	// Identical bytes: idempotent, nothing changes.
	out := a.expect(http.StatusOK, "pub", "PUT", "/api/v1/artifacts/skill/acme/ev-skill/versions/1.0.0/attestations", first.evRaw, nil)
	if !strings.Contains(string(out), `"idempotent":true`) || !strings.Contains(string(out), first.evRef) {
		t.Fatalf("identical resubmission: %s", out)
	}
	// Newer evidence creates a NEW immutable reference and moves the pointer; the old reference is not rewritten.
	second := f.attest(t, "ev-skill", accepted{version: "1.0.0", digest: first.digest, tree: first.tree}, time.Hour)
	if second.evRef == first.evRef {
		t.Fatal("new evidence must have a new reference")
	}
	// The superseded reference is gone for consumers (410) ...
	a.expect(http.StatusGone, "cons", "GET", evPath("ev-skill", "1.0.0", first.evRef), nil, nil)
	a.expect(http.StatusOK, "cons", "GET", evPath("ev-skill", "1.0.0", second.evRef), nil, nil)
	// ... but its bytes still exist unchanged for forensics (admin).
	if code, body := a.do("admin", "GET", evPath("ev-skill", "1.0.0", first.evRef)+"?forensic=true", nil, nil); code != http.StatusOK || string(body) != string(first.evRaw) {
		t.Fatalf("forensic read of the superseded reference: %d", code)
	}
	// ... and cannot be replayed to roll the version back to older evidence.
	a.expect(http.StatusConflict, "pub", "PUT", "/api/v1/artifacts/skill/acme/ev-skill/versions/1.0.0/attestations", first.evRaw, nil)

	// The database refuses to rewrite or delete an accepted envelope (even with raw SQL).
	db := a.repo.GetDB()
	if _, err := db.Exec(`UPDATE evidence_refs SET envelope_b64 = 'AAAA' WHERE digest = ?`, second.evRef); err == nil {
		t.Fatal("rewriting an accepted envelope must be impossible")
	}
	if _, err := db.Exec(`UPDATE evidence_refs SET digest = 'sha256:x' WHERE digest = ?`, second.evRef); err == nil {
		t.Fatal("re-pointing a digest must be impossible")
	}
	if _, err := db.Exec(`DELETE FROM evidence_refs WHERE digest = ?`, second.evRef); err == nil {
		t.Fatal("deleting an accepted reference must be impossible")
	}
	if _, err := db.Exec(`UPDATE evidence_refs SET status = 'accepted' WHERE digest = ?`, first.evRef); err == nil {
		t.Fatal("a superseded reference must never become accepted again")
	}

	// If storage is nevertheless tampered with (trigger dropped by an attacker with DB access), the server
	// recomputes the digest on every read and refuses to serve the bytes.
	if _, err := db.Exec(`DROP TRIGGER evidence_refs_no_rewrite`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE evidence_refs SET envelope_b64 = 'e30=' WHERE digest = ?`, second.evRef); err != nil {
		t.Fatal(err)
	}
	if code, body := a.do("cons", "GET", evPath("ev-skill", "1.0.0", second.evRef), nil, nil); code != http.StatusInternalServerError || !strings.Contains(string(body), "INTEGRITY_FAILURE") {
		t.Fatalf("tampered storage must fail closed: %d %s", code, body)
	}
}

func TestEvidence_RevocationPropagates(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	v1 := f.attest(t, "rev-skill", f.publish(t, "rev-skill", "1.0.0", true), time.Hour)
	a.expect(http.StatusOK, "cons", "GET", evPath("rev-skill", "1.0.0", v1.evRef), nil, nil)
	resolve := func() (int, string) {
		code, body := a.do("cons", "GET", "/api/v1/skills/acme/rev-skill/resolve", nil, nil)
		return code, string(body)
	}
	if code, body := resolve(); code != http.StatusOK || !strings.Contains(body, v1.evRef) {
		t.Fatalf("resolve before revocation: %d %s", code, body)
	}

	// Revoking the EVIDENCE key: retrieval 410, resolution skips the version.
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": f.ev.KeyID, "reason": "compromised"}), nil)
	if code, body := a.do("cons", "GET", evPath("rev-skill", "1.0.0", v1.evRef), nil, nil); code != http.StatusGone {
		t.Fatalf("revoked key: evidence must be 410, got %d %s", code, body)
	}
	if code, body := resolve(); code != http.StatusNotFound || !strings.Contains(body, "NO_ELIGIBLE_VERSION") {
		t.Fatalf("revoked key: resolution must skip the version: %d %s", code, body)
	}
	if code, _ := a.do("cons", "GET", "/api/v1/skills/acme/rev-skill/resolve?constraint=1.0.0", nil, nil); code != http.StatusConflict {
		t.Errorf("exact reference to a revoked version must be refused, got %d", code)
	}
	// Forensic admin can still read the (immutable) bytes and sees them labelled revoked.
	req, _ := http.NewRequest("GET", a.srv.URL+evPath("rev-skill", "1.0.0", v1.evRef)+"?forensic=true", nil)
	req.Header.Set("Authorization", "Bearer "+a.tokens["admin"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("X-Evidence-State") != "revoked" {
		t.Fatalf("forensic read: %d state=%q", resp.StatusCode, resp.Header.Get("X-Evidence-State"))
	}
}

// A version whose signer was revoked is flagged in the listing (yanked with the reason) and is never advertised as the latest version.
func TestListing_FlagsRevokedVersionsAndNeverAdvertisesThemAsLatest(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	f.attest(t, "lst-skill", f.publish(t, "lst-skill", "1.0.0", true), time.Hour)
	listing := func() (latest string, yanked map[string]string) {
		var out struct {
			LatestVersion string `json:"latest_version"`
			Versions      []struct {
				Version    string `json:"version"`
				Yanked     bool   `json:"yanked"`
				YankReason string `json:"yank_reason"`
			} `json:"versions"`
		}
		body := a.expect(http.StatusOK, "cons", "GET", "/api/v1/skills/acme/lst-skill", nil, nil)
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatal(err)
		}
		yanked = map[string]string{}
		for _, v := range out.Versions {
			if v.Yanked {
				yanked[v.Version] = v.YankReason
			}
		}
		return out.LatestVersion, yanked
	}
	if latest, y := listing(); latest != "1.0.0" || len(y) != 0 {
		t.Fatalf("before the revocation: latest=%q flagged=%v", latest, y)
	}
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": f.ev.KeyID, "reason": "compromised"}), nil)
	latest, y := listing()
	if latest != "" {
		t.Fatalf("a revoked version is advertised as latest: %q", latest)
	}
	if !strings.Contains(y["1.0.0"], "revoked") {
		t.Fatalf("the revoked version is not flagged in the listing: %v", y)
	}
}

func TestEvidence_ProvenanceKeyRevocationAndYank(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	y := f.attest(t, "y-skill", f.publish(t, "y-skill", "1.0.0", true), time.Hour)
	p := f.attest(t, "p-skill", f.publish(t, "p-skill", "1.0.0", true), time.Hour)

	// Yank: evidence 410 for consumers, version skipped by resolution, forensic still readable.
	a.expect(http.StatusOK, "maint", "POST", "/api/v1/skills/acme/y-skill/versions/1.0.0/yank", toJSON(map[string]string{"reason": "bad"}), nil)
	if code, _ := a.do("cons", "GET", evPath("y-skill", "1.0.0", y.evRef), nil, nil); code != http.StatusGone {
		t.Errorf("yanked: want 410, got %d", code)
	}
	if code, _ := a.do("cons", "GET", "/api/v1/skills/acme/y-skill/resolve", nil, nil); code != http.StatusNotFound {
		t.Errorf("yanked version must not resolve, got %d", code)
	}
	if code, _ := a.do("admin", "GET", evPath("y-skill", "1.0.0", y.evRef)+"?forensic=true", nil, nil); code != http.StatusOK {
		t.Errorf("forensic admin must read yanked evidence, got %d", code)
	}

	// Revoking the PROVENANCE key rejects the signature: rejected version -> evidence 410, no resolution.
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": f.prov.KeyID, "reason": "leak"}), nil)
	if code, _ := a.do("cons", "GET", evPath("p-skill", "1.0.0", p.evRef), nil, nil); code != http.StatusGone {
		t.Errorf("rejected signature: want 410, got %d", code)
	}
	if code, _ := a.do("cons", "GET", "/api/v1/skills/acme/p-skill/resolve", nil, nil); code != http.StatusNotFound {
		t.Errorf("rejected version must not resolve, got %d", code)
	}
}

func TestResolve_LatestIsOnlyAHintAndTagsCannotPointToUnverifiedVersions(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	good := f.attest(t, "pol-skill", f.publish(t, "pol-skill", "1.0.0", true), time.Hour)
	f.publish(t, "pol-skill", "1.1.0", false)              // newest, but unsigned
	signedOnly := f.publish(t, "pol-skill", "1.2.0", true) // verified signature, no scan evidence
	_ = signedOnly
	f.publish(t, "pol-skill", "2.0.0", false)

	type resolved struct {
		Version        string `json:"version"`
		SHA256         string `json:"sha256"`
		DownloadURL    string `json:"download_url"`
		PackageType    string `json:"package_type"`
		EvidenceDigest string `json:"evidence_digest"`
		EvidenceURL    string `json:"evidence_url"`
		Signature      string `json:"signature_status"`
		Scan           string `json:"scan_status"`
		Policy         string `json:"policy"`
	}
	resolve := func(q string) (int, resolved) {
		code, body := a.do("cons", "GET", "/api/v1/skills/acme/pol-skill/resolve"+q, nil, nil)
		var r resolved
		_ = json.Unmarshal(body, &r)
		return code, r
	}
	for _, q := range []string{"", "?constraint=latest", "?constraint=*", "?constraint=^1.0.0", "?constraint=~1.0.0", "?policy=verified-evidence"} {
		code, r := resolve(q)
		if code != http.StatusOK || r.Version != "1.0.0" {
			t.Fatalf("resolve%s: want 1.0.0 (the only verified version with accepted evidence), got %d %+v", q, code, r)
		}
		if r.EvidenceDigest != good.evRef || r.SHA256 != good.digest || r.Signature != "verified" || r.Scan != "passed" || r.Policy != "verified-evidence" ||
			!strings.HasSuffix(r.EvidenceURL, "/evidence/"+good.evRef) || r.DownloadURL == "" || r.PackageType == "" {
			t.Fatalf("resolve%s: incomplete answer %+v", q, r)
		}
	}
	// An explicit but ineligible version is refused, never replaced by another one.
	for _, v := range []string{"1.1.0", "1.2.0", "2.0.0"} {
		if code, _ := resolve("?constraint=" + v); code != http.StatusConflict {
			t.Errorf("explicit ineligible %s: want 409, got %d", v, code)
		}
	}
	if code, _ := resolve("?constraint=^2.0.0"); code != http.StatusNotFound {
		t.Errorf("a range with no eligible version must be 404, got %d", code)
	}
	if code, _ := resolve("?policy=newest-wins"); code != http.StatusBadRequest {
		t.Errorf("unknown policy: want 400, got %d", code)
	}

	// Publishing never moves a floating tag.
	var tags struct {
		DistTags map[string]string `json:"dist_tags"`
	}
	_ = json.Unmarshal(a.expect(http.StatusOK, "pub", "GET", "/api/v1/skills/acme/pol-skill/dist-tags", nil, nil), &tags)
	if len(tags.DistTags) != 0 {
		t.Fatalf("publish must not create floating tags: %v", tags.DistTags)
	}
	// Promotion needs the promoter role AND a verified version with accepted evidence; the promoted state records the digest.
	promote := func(user, version string) int {
		code, _ := a.do(user, "POST", "/api/v1/artifacts/skill/acme/pol-skill/promotions", toJSON(map[string]string{"version": version, "channel": "stable"}), nil)
		return code
	}
	for _, v := range []string{"1.1.0", "1.2.0", "2.0.0"} {
		if code := promote("prom", v); code == http.StatusOK {
			t.Errorf("promoting ineligible %s must fail", v)
		}
	}
	for _, user := range []string{"cons", "pub", "own", "eve"} {
		if code := promote(user, "1.0.0"); code != http.StatusForbidden {
			t.Errorf("%s must not promote, got %d", user, code)
		}
	}
	if code := promote("prom", "1.0.0"); code != http.StatusOK {
		t.Fatalf("promoter: %d", code)
	}
	var promos struct {
		Promotions []struct {
			Version        string `json:"version"`
			Channel        string `json:"channel"`
			Actor          string `json:"actor"`
			EvidenceDigest string `json:"evidence_digest"`
		} `json:"promotions"`
	}
	_ = json.Unmarshal(a.expect(http.StatusOK, "cons", "GET", "/api/v1/artifacts/skill/acme/pol-skill/promotions", nil, nil), &promos)
	if len(promos.Promotions) != 1 || promos.Promotions[0].EvidenceDigest != good.evRef || promos.Promotions[0].Actor != "prom" {
		t.Fatalf("the promoted state must record the evidence digest and the promoter: %+v", promos)
	}
	var audit struct {
		Entries []struct{ Action, Target, Message string } `json:"entries"`
	}
	_ = audit
	// The tag now resolves; moving it to an unverified version is refused (also via the legacy dist-tag route).
	if code, r := resolve("?constraint=stable"); code != http.StatusOK || r.Version != "1.0.0" {
		t.Fatalf("promoted tag: %d %+v", code, r)
	}
	a.expect(http.StatusBadRequest, "prom", "PUT", "/api/v1/skills/acme/pol-skill/dist-tags/latest", toJSON(map[string]string{"version": "2.0.0"}), nil)
	a.expect(http.StatusBadRequest, "prom", "PUT", "/api/v1/skills/acme/pol-skill/dist-tags/latest", toJSON(map[string]string{"version": "1.2.0"}), nil)
	// Download through a floating tag only serves eligible versions.
	if code, _ := a.do("pub", "GET", "/api/v1/artifacts/skill/acme/pol-skill/versions/stable/download", nil, nil); code != http.StatusOK {
		t.Errorf("promoted tag download: %d", code)
	}
	if code, _ := a.do("pub", "GET", "/api/v1/artifacts/skill/acme/pol-skill/versions/latest/download", nil, nil); code == http.StatusOK {
		// "latest" resolves by semver to the highest version, which is unverified: it must be refused.
		t.Errorf("download of the floating reference 'latest' must not hand out an unverified version")
	}
	// A hand-edited tag (attacker with DB access) cannot widen the policy: resolution re-checks the target.
	if _, err := a.repo.GetDB().Exec(`INSERT INTO artifact_dist_tags (artifact_id, tag, version, updated_at, updated_by) SELECT id, 'rogue', '2.0.0', ?, 'x' FROM artifacts WHERE name = 'pol-skill'`, time.Now()); err != nil {
		t.Fatal(err)
	}
	if code, _ := resolve("?constraint=rogue"); code != http.StatusConflict {
		t.Errorf("a tag pointing at an unverified version must not resolve, got %d", code)
	}
	// Revoking the evidence key invalidates the promoted tag as well.
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": f.ev.KeyID, "reason": "x"}), nil)
	if code, _ := resolve("?constraint=stable"); code != http.StatusConflict {
		t.Errorf("tag target lost eligibility: want 409, got %d", code)
	}
}

func TestResolve_YankedAndDeprecatedHandling(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	for _, v := range []string{"1.0.0", "1.1.0"} {
		f.attest(t, "dep-skill", f.publish(t, "dep-skill", v, true), time.Hour)
	}
	version := func() string {
		_, body := a.do("cons", "GET", "/api/v1/skills/acme/dep-skill/resolve", nil, nil)
		var r struct {
			Version string `json:"version"`
		}
		_ = json.Unmarshal(body, &r)
		return r.Version
	}
	if v := version(); v != "1.1.0" {
		t.Fatalf("highest eligible: %q", v)
	}
	a.expect(http.StatusOK, "maint", "POST", "/api/v1/skills/acme/dep-skill/versions/1.1.0/deprecate", toJSON(map[string]string{"reason": "old"}), nil)
	if v := version(); v != "1.0.0" {
		t.Fatalf("deprecated versions are only a fallback, got %q", v)
	}
	a.expect(http.StatusOK, "maint", "POST", "/api/v1/skills/acme/dep-skill/versions/1.0.0/yank", toJSON(map[string]string{"reason": "bad"}), nil)
	if v := version(); v != "1.1.0" {
		t.Fatalf("yanked 1.0.0 excluded, deprecated 1.1.0 is the fallback, got %q", v)
	}
	a.expect(http.StatusOK, "maint", "POST", "/api/v1/skills/acme/dep-skill/versions/1.1.0/yank", toJSON(map[string]string{"reason": "bad"}), nil)
	if v := version(); v != "" {
		t.Fatalf("all yanked: nothing resolves, got %q", v)
	}
}

func TestKeyRotationOverlapWindow(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	old := f.attest(t, "rot-skill", f.publish(t, "rot-skill", "1.0.0", true), time.Hour)

	next := trusttest.NewSigner()
	a.expect(http.StatusBadRequest, "admin", "POST", "/api/v1/namespaces/acme/keys/rotate",
		toJSON(map[string]interface{}{"key_id": f.ev.KeyID, "new_public_key": next.PubB64, "overlap_hours": 24 * 365}), nil)
	a.expect(http.StatusCreated, "admin", "POST", "/api/v1/namespaces/acme/keys/rotate",
		toJSON(map[string]interface{}{"key_id": f.ev.KeyID, "new_public_key": next.PubB64, "overlap_hours": 24}), nil)

	submit := func(name string, ac accepted, s *trusttest.Signer, wantCode int) {
		t.Helper()
		raw := trusttest.JSON(s.Evidence(withTree(trusttest.PassingEvidence(ac.digest, name, ac.version, a.clock.Add(-time.Hour)), ac.tree)))
		a.expect(wantCode, "pub", "PUT", "/api/v1/artifacts/skill/acme/"+name+"/versions/"+ac.version+"/attestations", raw, nil)
	}
	// Inside the window the retired key still verifies NEW submissions, and so does its replacement.
	submit("rot-skill", f.publish(t, "rot-skill", "1.1.0", true), f.ev, http.StatusOK)
	submit("rot-skill", f.publish(t, "rot-skill", "1.2.0", true), next, http.StatusOK)
	// Evidence verified before the rotation stays valid and retrievable (retired is not revoked).
	a.expect(http.StatusOK, "cons", "GET", evPath("rot-skill", "1.0.0", old.evRef), nil, nil)

	// After the window the retired key verifies nothing new.
	a.clock = a.clock.Add(25 * time.Hour)
	ac := f.publish(t, "rot-skill", "1.3.0", true)
	submit("rot-skill", ac, f.ev, http.StatusUnprocessableEntity)
	submit("rot-skill", ac, next, http.StatusOK)

	// Rotation without overlap closes the old key immediately.
	third := trusttest.NewSigner()
	a.expect(http.StatusCreated, "admin", "POST", "/api/v1/namespaces/acme/keys/rotate",
		toJSON(map[string]interface{}{"key_id": next.KeyID, "new_public_key": third.PubB64}), nil)
	submit("rot-skill", f.publish(t, "rot-skill", "1.4.0", true), next, http.StatusUnprocessableEntity)
	submit("rot-skill", f.publish(t, "rot-skill", "1.5.0", true), third, http.StatusOK)
	// A retired key can still be revoked afterwards, which propagates to what it vouched for.
	a.expect(http.StatusOK, "admin", "POST", "/api/v1/namespaces/acme/keys/revoke", toJSON(map[string]string{"key_id": f.ev.KeyID, "reason": "retired key leaked"}), nil)
	a.expect(http.StatusGone, "cons", "GET", evPath("rot-skill", "1.0.0", old.evRef), nil, nil)
	// Only administrators rotate.
	a.expect(http.StatusForbidden, "own", "POST", "/api/v1/namespaces/acme/keys/rotate", toJSON(map[string]interface{}{"key_id": third.KeyID, "new_public_key": trusttest.NewSigner().PubB64}), nil)
}

// Every condition of the consumption policy is enforced on its own (each is broken in isolation through the database,
// the way a corrupted or tampered store would look, while everything else stays valid).
func TestEligibility_EachConditionIsEnforcedIndependently(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	ac := f.attest(t, "elig-skill", f.publish(t, "elig-skill", "1.0.0", true), time.Hour)
	db := a.repo.GetDB()
	where := `kind='skill' AND namespace='acme' AND name='elig-skill' AND version='1.0.0'`
	resolveOK := func() bool {
		code, _ := a.do("cons", "GET", "/api/v1/skills/acme/elig-skill/resolve", nil, nil)
		return code == http.StatusOK
	}
	if !resolveOK() {
		t.Fatal("baseline must resolve")
	}
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := db.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, breakSQL, fixSQL string
	}{
		{"scan not passed", `UPDATE artifact_versions SET scan_status='pending' WHERE ` + where, `UPDATE artifact_versions SET scan_status='passed' WHERE ` + where},
		{"no evidence reference", `UPDATE version_trust SET scan_evidence_ref='' WHERE ` + where, `UPDATE version_trust SET scan_evidence_ref='` + ac.evRef + `' WHERE ` + where},
		{"evidence expired", `UPDATE version_trust SET scan_expires_at='2020-01-01 00:00:00' WHERE ` + where, `UPDATE version_trust SET scan_expires_at='2099-01-01 00:00:00' WHERE ` + where},
		{"reference revoked", `UPDATE evidence_refs SET status='revoked' WHERE digest='` + ac.evRef + `'`, ``},
	} {
		exec(c.breakSQL)
		if resolveOK() {
			t.Errorf("%s: the version must not resolve", c.name)
		}
		if c.fixSQL == "" {
			continue
		}
		exec(c.fixSQL)
		if !resolveOK() {
			t.Fatalf("%s: restoring must make the version resolvable again", c.name)
		}
	}
	// reference revoked in isolation: retrieval is refused (410) although the version itself still looks verified and passed.
	if code, _ := a.do("cons", "GET", evPath("elig-skill", "1.0.0", ac.evRef), nil, nil); code != http.StatusGone {
		t.Errorf("revoked reference: want 410, got %d", code)
	}
}

// Evidence is bound to the package digest of its version: if the version's digest no longer matches, retrieval and resolution refuse.
func TestEvidence_BoundToThePackageDigest(t *testing.T) {
	f := newEvidenceFixture(t)
	a := f.a
	ac := f.attest(t, "bind-skill", f.publish(t, "bind-skill", "1.0.0", true), time.Hour)
	if _, err := a.repo.GetDB().Exec(`UPDATE artifact_versions SET digest_sha256 = ? WHERE name = 'bind-skill'`, strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if code, _ := a.do("cons", "GET", evPath("bind-skill", "1.0.0", ac.evRef), nil, nil); code != http.StatusGone {
		t.Errorf("evidence of another package must be refused with 410, got %d", code)
	}
	if code, _ := a.do("cons", "GET", "/api/v1/skills/acme/bind-skill/resolve", nil, nil); code == http.StatusOK {
		t.Error("a version whose evidence is bound to another digest must not resolve")
	}
}
