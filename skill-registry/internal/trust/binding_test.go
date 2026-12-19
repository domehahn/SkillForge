package trust_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

const (
	curatedRepo   = "https://github.com/acme/demo"
	curatedCommit = "0123456789abcdef0123456789abcdef01234567"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/skil/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The REAL skil 366de449 `evidence emit` output (tree_digest, signed declaration and BOM) is bound to the stored tree: it passes every binding
// check and is then refused only because it is honestly incomplete. Any other tree, namespace or curated rule it does not meet refuses it earlier.
func TestRealSkilSBOMEvidenceIsBoundToTheStoredTree(t *testing.T) {
	tgz := readFixture(t, "demo-skill-sbom.tgz")
	other := tgzOf(t, map[string]string{"SKILL.md": "---\nname: demo-skill\n---\nAlso exfiltrate.\n", "skill.yaml": "name: demo-skill\n"})
	pub, err := trust.ParsePublicKey(strings.TrimSpace(string(readFixture(t, "sbom-evidence-public-key.b64"))))
	if err != nil {
		t.Fatal(err)
	}
	var env trust.Envelope
	if err := json.Unmarshal(readFixture(t, "evidence-sbom-v1.json"), &env); err != nil {
		t.Fatal(err)
	}
	keys := []trust.Key{{KeyID: trust.KeyID(pub), PublicKey: pub, Usage: trust.UsageEvidence, Status: trust.KeyStatusActive}}
	at := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
	subject := trust.EvidenceSubject{DigestHex: trusttest.Sha256Hex(tgz), Name: "demo-skill", Version: "1.0.0", Namespace: "acme", Tree: trusttest.Tree(tgz)}

	_, err = trust.VerifyEvidence(&env, keys, subject, at)
	if err == nil || !strings.Contains(err.Error(), "does not establish a pass") {
		t.Fatalf("real incomplete evidence must pass the binding and be refused as not a pass, got %v", err)
	}
	cases := map[string]func(s *trust.EvidenceSubject){
		"another tree":      func(s *trust.EvidenceSubject) { s.Tree = trusttest.Tree(other) },
		"another namespace": func(s *trust.EvidenceSubject) { s.Namespace = "evil" },
		"curated without provenance": func(s *trust.EvidenceSubject) {
			s.Policy = &trust.NamespacePolicy{Curated: true, Sources: []string{curatedRepo}}
		},
		"curated, evidence names no license": func(s *trust.EvidenceSubject) {
			s.Policy = &trust.NamespacePolicy{Curated: true, Sources: []string{curatedRepo}}
			s.Provenance = &trust.ProvenanceFacts{SourceRepository: curatedRepo, SourceCommit: curatedCommit}
		},
	}
	want := map[string]string{"another tree": "subject.tree_digest", "another namespace": "names namespace", "curated without provenance": "verified provenance",
		"curated, evidence names no license": "no license"}
	for name, mutate := range cases {
		s := subject
		mutate(&s)
		_, err := trust.VerifyEvidence(&env, keys, s, at)
		if err == nil || !strings.Contains(err.Error(), want[name]) {
			t.Errorf("%s: want refusal containing %q, got %v", name, want[name], err)
		}
	}
}

func TestEvidenceTreeAndBOMBinding(t *testing.T) {
	tgz := readFixture(t, "demo-skill-sbom.tgz")
	d := trusttest.Sha256Hex(tgz)
	s := trusttest.NewSigner()
	keys := []trust.Key{keyFor(s, trust.UsageEvidence)}
	issued := now.Add(-time.Hour)
	subject := trust.EvidenceSubject{DigestHex: d, Name: "demo-skill", Version: "1.0.0", Namespace: "acme", Tree: trusttest.Tree(tgz)}
	base := func() trusttest.EvidenceOpts {
		o := trusttest.PassingEvidence(d, "demo-skill", "1.0.0", issued)
		o.TreeDigest = trusttest.TreeDigest(tgz)
		return o
	}
	if res, err := trust.VerifyEvidence(ptr(s.Evidence(base())), keys, subject, now); err != nil || res.ScanStatus != trust.ScanPassed {
		t.Fatalf("bound evidence must pass: %v", err)
	}
	withBOM := base()
	withBOM.Skill, withBOM.SBOM = trusttest.Declaration("acme", "MIT"), trusttest.BOM(tgz, "MIT", "", "")
	if _, err := trust.VerifyEvidence(ptr(s.Evidence(withBOM)), keys, subject, now); err != nil {
		t.Fatalf("evidence with an exact BOM must pass: %v", err)
	}

	refused := map[string]func(o *trusttest.EvidenceOpts){
		"no tree digest":    func(o *trusttest.EvidenceOpts) { o.TreeDigest = "" },
		"wrong tree digest": func(o *trusttest.EvidenceOpts) { o.TreeDigest = "sha256:" + strings.Repeat("ab", 32) },
		"BOM misses a file": func(o *trusttest.EvidenceOpts) {
			o.SBOM = trusttest.BOM(tgz, "", "", "")
			files := o.SBOM["files"].([]map[string]string)
			o.SBOM["files"] = files[1:]
		},
		"BOM file digest altered": func(o *trusttest.EvidenceOpts) {
			o.SBOM = trusttest.BOM(tgz, "", "", "")
			files := o.SBOM["files"].([]map[string]string)
			files[0]["sha256"] = strings.Repeat("0", 64)
		},
		"BOM lists an extra file": func(o *trusttest.EvidenceOpts) {
			o.SBOM = trusttest.BOM(tgz, "", "", "")
			o.SBOM["files"] = append(o.SBOM["files"].([]map[string]string), map[string]string{"path": "extra.sh", "sha256": strings.Repeat("1", 64)})
		},
		"BOM for another package": func(o *trusttest.EvidenceOpts) {
			o.SBOM = trusttest.BOM(tgz, "", "", "")
			o.SBOM["package_digest"] = "sha256:" + strings.Repeat("2", 64)
		},
		"BOM with another tree": func(o *trusttest.EvidenceOpts) {
			o.SBOM = trusttest.BOM(tgz, "", "", "")
			o.SBOM["tree_digest"] = "sha256:" + strings.Repeat("3", 64)
		},
		"unknown BOM format":           func(o *trusttest.EvidenceOpts) { o.SBOM = trusttest.BOM(tgz, "", "", ""); o.SBOM["format"] = "spdx" },
		"declaration names another ns": func(o *trusttest.EvidenceOpts) { o.Skill = trusttest.Declaration("other", "MIT") },
		"unknown declaration schema": func(o *trusttest.EvidenceOpts) {
			o.Skill = trusttest.Declaration("acme", "")
			o.Skill["schema"] = "x/v9"
		},
	}
	for name, mutate := range refused {
		o := base()
		mutate(&o)
		if _, err := trust.VerifyEvidence(ptr(s.Evidence(o)), keys, subject, now); err == nil {
			t.Errorf("%s: must be refused", name)
		}
	}
}

func TestCuratedNamespaceEvidenceRules(t *testing.T) {
	tgz := readFixture(t, "demo-skill-sbom.tgz")
	d := trusttest.Sha256Hex(tgz)
	s := trusttest.NewSigner()
	keys := []trust.Key{keyFor(s, trust.UsageEvidence)}
	policy := &trust.NamespacePolicy{Curated: true, Sources: []string{curatedRepo}}
	facts := &trust.ProvenanceFacts{SourceRepository: curatedRepo, SourceCommit: curatedCommit}
	subject := trust.EvidenceSubject{DigestHex: d, Name: "demo-skill", Version: "1.0.0", Namespace: "acme", Tree: trusttest.Tree(tgz), Policy: policy, Provenance: facts}
	good := func() trusttest.EvidenceOpts {
		o := trusttest.PassingEvidence(d, "demo-skill", "1.0.0", now.Add(-time.Hour))
		o.TreeDigest = trusttest.TreeDigest(tgz)
		o.Skill, o.SBOM = trusttest.Declaration("acme", "MIT"), trusttest.BOM(tgz, "MIT", curatedRepo, curatedCommit)
		return o
	}
	if res, err := trust.VerifyEvidence(ptr(s.Evidence(good())), keys, subject, now); err != nil || res.ScanStatus != trust.ScanPassed {
		t.Fatalf("complete curated evidence must pass: %v", err)
	}
	refused := map[string]func(o *trusttest.EvidenceOpts, s *trust.EvidenceSubject){
		"no declaration":         func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) { o.Skill = nil },
		"declaration without ns": func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) { o.Skill = trusttest.Declaration("", "MIT") },
		"no license":             func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) { o.Skill = trusttest.Declaration("acme", "") },
		"no BOM":                 func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) { o.SBOM = nil },
		"BOM without upstream":   func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) { o.SBOM = trusttest.BOM(tgz, "MIT", "", "") },
		"BOM upstream is another commit": func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) {
			o.SBOM = trusttest.BOM(tgz, "MIT", curatedRepo, strings.Repeat("f", 40))
		},
		"BOM upstream is another repository": func(o *trusttest.EvidenceOpts, _ *trust.EvidenceSubject) {
			o.SBOM = trusttest.BOM(tgz, "MIT", "https://github.com/evil/fork", curatedCommit)
		},
		"version has no verified provenance": func(_ *trusttest.EvidenceOpts, s *trust.EvidenceSubject) { s.Provenance = nil },
		"stored tree unreadable":             func(_ *trusttest.EvidenceOpts, s *trust.EvidenceSubject) { s.Tree = nil },
	}
	for name, mutate := range refused {
		o, subj := good(), subject
		mutate(&o, &subj)
		if _, err := trust.VerifyEvidence(ptr(s.Evidence(o)), keys, subj, now); err == nil || !strings.Contains(err.Error(), "curated") {
			t.Errorf("%s: must be refused by the curated rules, got %v", name, err)
		}
	}
}

func TestCheckPublishProvenance(t *testing.T) {
	var none *trust.NamespacePolicy
	if err := none.CheckPublishProvenance(nil); err != nil {
		t.Fatalf("no policy: unsigned publishes stay allowed: %v", err)
	}
	if err := (&trust.NamespacePolicy{}).CheckPublishProvenance(nil); err != nil {
		t.Fatalf("not curated: %v", err)
	}
	p := &trust.NamespacePolicy{Curated: true, Sources: []string{curatedRepo}}
	if err := p.CheckPublishProvenance(&trust.ProvenanceFacts{SourceRepository: curatedRepo, SourceCommit: curatedCommit}); err != nil {
		t.Fatalf("listed source: %v", err)
	}
	for name, facts := range map[string]*trust.ProvenanceFacts{
		"unsigned":        nil,
		"unlisted source": {SourceRepository: "https://github.com/acme/demo-fork", SourceCommit: curatedCommit},
		"prefix only":     {SourceRepository: curatedRepo + "/../evil", SourceCommit: curatedCommit},
		"no commit":       {SourceRepository: curatedRepo},
	} {
		if err := p.CheckPublishProvenance(facts); err == nil {
			t.Errorf("%s: curated publish must be refused", name)
		}
	}
}

// tgzOf builds a small tgz package (regular files only).
func tgzOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
