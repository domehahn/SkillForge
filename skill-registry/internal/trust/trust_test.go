package trust_test

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

var now = time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

const digest = "e75185ea2a1b27bee18dde9827019f65f6022c32a6d63eb0ad9136e8389395d0"

func keyFor(s *trusttest.Signer, usage string) trust.Key {
	return trust.Key{KeyID: s.KeyID, PublicKey: s.Pub, Usage: usage, Status: trust.KeyStatusActive}
}

func TestPAEMatchesDSSESpec(t *testing.T) {
	got := string(trust.PAE("application/vnd.in-toto+json", []byte("hello")))
	if want := "DSSEv1 28 application/vnd.in-toto+json 5 hello"; got != want {
		t.Fatalf("PAE = %q want %q", got, want)
	}
}

func TestVerifyProvenance(t *testing.T) {
	good, other := trusttest.NewSigner(), trusttest.NewSigner()
	keys := []trust.Key{keyFor(good, trust.UsageProvenance)}

	if res, err := trust.VerifyProvenance(ptr(good.Provenance(digest)), keys, digest, now); err != nil || res.KeyID != good.KeyID || res.SourceCommit == "" {
		t.Fatalf("valid provenance rejected: %v %+v", err, res)
	}

	tamperedPayload := good.Provenance(digest)
	tamperedPayload.Payload = base64.StdEncoding.EncodeToString([]byte(`{"_type":"https://in-toto.io/Statement/v1","subject":[{"digest":{"sha256":"` + digest + `"}}],"predicateType":"x","evil":true}`))
	badSig := good.Provenance(digest)
	badSig.Signatures[0].Sig = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))
	wrongType := good.SignPayload("text/plain", []byte(`{}`), good.KeyID)
	noSigs := good.Provenance(digest)
	noSigs.Signatures = nil
	notB64 := good.Provenance(digest)
	notB64.Payload = "***"
	badStatement := good.SignPayload(trust.PayloadTypeInToto, []byte(`{"_type":"other","subject":[],"predicateType":"x"}`), good.KeyID)
	noPredicate := good.SignPayload(trust.PayloadTypeInToto, []byte(`{"_type":"https://in-toto.io/Statement/v1","subject":[{"digest":{"sha256":"`+digest+`"}}]}`), good.KeyID)
	// Signed by an unregistered key but claiming the registered key's id.
	impostor := other.SignPayload(trust.PayloadTypeInToto, mustPayload(good.Provenance(digest)), good.KeyID)

	cases := map[string]struct {
		env  trust.Envelope
		keys []trust.Key
		dig  string
	}{
		"wrong subject digest":             {good.Provenance(digest), keys, strings.Repeat("0", 64)},
		"unregistered signer":              {other.Provenance(digest), keys, digest},
		"impostor claiming key id":         {impostor, keys, digest},
		"tampered payload":                 {tamperedPayload, keys, digest},
		"tampered signature":               {badSig, keys, digest},
		"wrong payload type":               {wrongType, keys, digest},
		"no signatures":                    {noSigs, keys, digest},
		"payload not base64":               {notB64, keys, digest},
		"bad statement type":               {badStatement, keys, digest},
		"missing predicate type":           {noPredicate, keys, digest},
		"key revoked":                      {good.Provenance(digest), []trust.Key{{KeyID: good.KeyID, PublicKey: good.Pub, Usage: trust.UsageProvenance, Status: trust.KeyStatusRevoked}}, digest},
		"key retired":                      {good.Provenance(digest), []trust.Key{{KeyID: good.KeyID, PublicKey: good.Pub, Usage: trust.UsageProvenance, Status: trust.KeyStatusRetired}}, digest},
		"key expired":                      {good.Provenance(digest), []trust.Key{{KeyID: good.KeyID, PublicKey: good.Pub, Usage: trust.UsageProvenance, Status: trust.KeyStatusActive, NotAfter: ptr(now.Add(-time.Second))}}, digest},
		"evidence key used for provenance": {good.Provenance(digest), []trust.Key{keyFor(good, trust.UsageEvidence)}, digest},
		"no keys at all":                   {good.Provenance(digest), nil, digest},
		"short digest":                     {good.Provenance(digest), keys, "abc"},
	}
	for name, c := range cases {
		env := c.env
		if res, err := trust.VerifyProvenance(&env, c.keys, c.dig, now); err == nil {
			t.Errorf("%s: expected rejection, got %+v", name, res)
		}
	}
	if _, err := trust.VerifyProvenance(nil, keys, digest, now); err == nil {
		t.Error("nil envelope must be rejected")
	}
}

func TestVerifyEvidence(t *testing.T) {
	s, other := trusttest.NewSigner(), trusttest.NewSigner()
	keys := []trust.Key{keyFor(s, trust.UsageEvidence)}
	subj := trust.EvidenceSubject{DigestHex: digest, Name: "demo", Version: "1.0.0"}
	issued := now.Add(-time.Hour)
	pass := trusttest.PassingEvidence(digest, "demo", "1.0.0", issued)

	res, err := trust.VerifyEvidence(ptr(s.Evidence(pass)), keys, subj, now)
	if err != nil || res.ScanStatus != trust.ScanPassed || res.KeyID != s.KeyID {
		t.Fatalf("valid evidence rejected: %v %+v", err, res)
	}

	fail := pass
	fail.Status, fail.Verdict = "FAIL", "BLOCK"
	if res, err := trust.VerifyEvidence(ptr(s.Evidence(fail)), keys, subj, now); err != nil || res.ScanStatus != trust.ScanFailed {
		t.Fatalf("blocking evidence must derive failed: %v %+v", err, res)
	}
	highs := pass
	highs.High = 2
	if res, err := trust.VerifyEvidence(ptr(s.Evidence(highs)), keys, subj, now); err != nil || res.ScanStatus != trust.ScanFailed {
		t.Fatalf("high findings must derive failed even with PASS status: %v %+v", err, res)
	}

	mut := func(f func(*trusttest.EvidenceOpts)) trusttest.EvidenceOpts { o := pass; f(&o); return o }
	tamperedDigest := s.Evidence(pass)
	raw, _ := base64.StdEncoding.DecodeString(tamperedDigest.Payload)
	forged := strings.Replace(string(raw), `"trust_level":"UNVERIFIED"`, `"trust_level":"HIGH"`, 1)
	if forged == string(raw) {
		t.Fatal("test bug: tamper did not change the payload")
	}
	tamperedDigest = s.SignPayload(trust.PayloadTypeEvidenceV1, []byte(forged), s.KeyID) // validly signed, but evidence_digest no longer matches

	cases := map[string]trust.Envelope{
		"wrong subject digest":     s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.DigestHex = strings.Repeat("1", 64) })),
		"wrong subject name":       s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Name = "other" })),
		"wrong subject version":    s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Version = "9.9.9" })),
		"expired":                  s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Issued, o.Expires = now.Add(-48*time.Hour), now.Add(-24*time.Hour) })),
		"issued in the future":     s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Issued, o.Expires = now.Add(time.Hour), now.Add(2*time.Hour) })),
		"no expiry":                s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Expires = time.Time{} })),
		"window longer than 90d":   s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Expires = o.Issued.Add(91 * 24 * time.Hour) })),
		"WARN is not a pass":       s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Status = "WARN" })),
		"REVIEW is not a pass":     s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Verdict = "REVIEW" })),
		"incomplete is not a pass": s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Complete = false })),
		"closure unknown":          s.Evidence(mut(func(o *trusttest.EvidenceOpts) { o.Closure = "UNKNOWN" })),
		"unregistered signer":      other.Evidence(pass),
		"claimed key id forged":    other.EvidenceAs(pass, s.KeyID),
		"evidence_digest broken":   tamperedDigest,
		"provenance envelope":      s.Provenance(digest),
	}
	for name, env := range cases {
		env := env
		if res, err := trust.VerifyEvidence(&env, keys, subj, now); err == nil {
			t.Errorf("%s: expected rejection, got %+v", name, res)
		}
	}
	// provenance-usage key must not vouch for evidence
	if _, err := trust.VerifyEvidence(ptr(s.Evidence(pass)), []trust.Key{keyFor(s, trust.UsageProvenance)}, subj, now); err == nil {
		t.Error("a provenance key must not verify evidence")
	}
}

// The golden fixtures were produced by the real skil binary and skil's own
// internal/evidence code (see testdata/skil/README.md).
func TestSkilGeneratedFixtures(t *testing.T) {
	read := func(name string) []byte {
		b, err := os.ReadFile("testdata/skil/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pubKey := func(name string) ed25519.PublicKey {
		pub, err := trust.ParsePublicKey(strings.TrimSpace(string(read(name))))
		if err != nil {
			t.Fatal(err)
		}
		return pub
	}
	tgz := read("demo-skill.tgz")
	sum := trusttest.Sha256Hex(tgz)

	var prov trust.Envelope
	if err := json.Unmarshal(read("provenance.json"), &prov); err != nil {
		t.Fatal(err)
	}
	pp := pubKey("provenance-public-key.b64")
	res, err := trust.VerifyProvenance(&prov, []trust.Key{{KeyID: trust.KeyID(pp), PublicKey: pp, Usage: trust.UsageProvenance, Status: trust.KeyStatusActive}}, sum, now)
	if err != nil {
		t.Fatalf("skil provenance rejected: %v", err)
	}
	if res.SourceRepository != "https://github.com/acme/demo" || res.Builder != "ci" {
		t.Fatalf("unexpected provenance fields: %+v", res)
	}

	var ev trust.Envelope
	if err := json.Unmarshal(read("evidence-v1.json"), &ev); err != nil {
		t.Fatal(err)
	}
	ep := pubKey("evidence-public-key.b64")
	evKeys := []trust.Key{{KeyID: trust.KeyID(ep), PublicKey: ep, Usage: trust.UsageEvidence, Status: trust.KeyStatusActive}}
	at := time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC) // fixture is valid for 24h from 2026-12-14T19:01Z
	out, err := trust.VerifyEvidence(&ev, evKeys, trust.EvidenceSubject{DigestHex: sum, Name: "demo-skill", Version: "1.0.0"}, at)
	if err != nil || out.ScanStatus != trust.ScanPassed {
		t.Fatalf("skil evidence rejected: %v %+v", err, out)
	}
	if _, err := trust.VerifyEvidence(&ev, evKeys, trust.EvidenceSubject{DigestHex: sum}, at.Add(48*time.Hour)); err == nil {
		t.Fatal("skil evidence must expire")
	}
}

func TestStateMachines(t *testing.T) {
	type tr struct {
		from, to string
		ok       bool
	}
	sig := []tr{
		{trust.SigUnsigned, trust.SigVerified, true}, {trust.SigVerified, trust.SigRejected, true},
		{trust.SigUnsigned, trust.SigRejected, false}, {trust.SigVerified, trust.SigUnsigned, false},
		{trust.SigRejected, trust.SigVerified, false}, {trust.SigRejected, trust.SigUnsigned, false},
		{trust.SigVerified, trust.SigVerified, false}, {trust.SigUnsigned, "signed", false}, {"signed", trust.SigVerified, false}, {"", trust.SigVerified, false},
	}
	for _, c := range sig {
		if err := trust.CheckSignatureTransition(c.from, c.to); (err == nil) != c.ok {
			t.Errorf("signature %s->%s: ok=%v err=%v", c.from, c.to, c.ok, err)
		}
	}
	scan := []tr{
		{trust.ScanPending, trust.ScanPassed, true}, {trust.ScanPending, trust.ScanFailed, true}, {trust.ScanPassed, trust.ScanFailed, true},
		{trust.ScanPassed, trust.ScanPassed, true}, {trust.ScanPassed, trust.ScanRejected, true},
		{trust.ScanPending, trust.ScanRejected, false}, {trust.ScanFailed, trust.ScanPassed, false}, {trust.ScanFailed, trust.ScanPending, false},
		{trust.ScanRejected, trust.ScanPassed, false}, {trust.ScanPassed, trust.ScanPending, false}, {trust.ScanPending, "clean", false}, {trust.ScanPending, "verified", false},
	}
	for _, c := range scan {
		if err := trust.CheckScanTransition(c.from, c.to); (err == nil) != c.ok {
			t.Errorf("scan %s->%s: ok=%v err=%v", c.from, c.to, c.ok, err)
		}
	}
	keys := []tr{
		{trust.KeyStatusActive, trust.KeyStatusRetired, true}, {trust.KeyStatusActive, trust.KeyStatusRevoked, true}, {trust.KeyStatusRetired, trust.KeyStatusRevoked, true},
		{trust.KeyStatusRevoked, trust.KeyStatusActive, false}, {trust.KeyStatusRetired, trust.KeyStatusActive, false}, {trust.KeyStatusRevoked, trust.KeyStatusRetired, false},
	}
	for _, c := range keys {
		if err := trust.CheckKeyTransition(c.from, c.to); (err == nil) != c.ok {
			t.Errorf("key %s->%s: ok=%v err=%v", c.from, c.to, c.ok, err)
		}
	}
}

func TestParsePublicKey(t *testing.T) {
	for _, bad := range []string{"", "!!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := trust.ParsePublicKey(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
}

func ptr[T any](v T) *T { return &v }

func mustPayload(e trust.Envelope) []byte {
	b, err := base64.StdEncoding.DecodeString(e.Payload)
	if err != nil {
		panic(err)
	}
	return b
}
