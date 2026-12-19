package registry

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

// trusttest.Provenance names https://github.com/acme/demo @ 0123...4567.
const (
	testProvRepo   = "https://github.com/acme/demo"
	testProvCommit = "0123456789abcdef0123456789abcdef01234567"
)

func TestCuratedNamespacePublishNeedsProvenanceFromACuratedSource(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	pkg := createTestPackage(t)
	d := trusttest.Sha256Hex(pkg)

	reg.SetNamespacePolicies(map[string]trust.NamespacePolicy{"test": {Curated: true, Sources: []string{"https://github.com/acme/other"}}})
	prov := a.prov.Provenance(d)
	if _, err := publishSkill(t, reg, nil, "alice"); !errors.Is(err, ErrSignatureRejected) {
		t.Fatalf("unsigned publish into a curated namespace must be refused, got %v", err)
	}
	if _, err := publishSkill(t, reg, &prov, "alice"); !errors.Is(err, ErrSignatureRejected) {
		t.Fatalf("provenance from an unlisted source must be refused, got %v", err)
	}
	if _, err := reg.PublishArtifactWithProvenance(ctx, "skill", "test", "hello-skill", "1.0.0", pkg, "tgz", "alice", &prov); !errors.Is(err, ErrSignatureRejected) {
		t.Fatalf("the artifact publish path must apply the same policy, got %v", err)
	}
	if got, _ := reg.repo.GetVersion(ctx, "test", "hello-skill", "1.0.0"); got != nil {
		t.Fatal("a refused publish must store nothing")
	}
	reg.SetNamespacePolicies(map[string]trust.NamespacePolicy{"test": {Curated: true, Sources: []string{testProvRepo}}})
	v, err := publishSkill(t, reg, &prov, "alice")
	if err != nil || v.SignatureStatus != trust.SigVerified {
		t.Fatalf("curated publish with listed provenance: %v %+v", err, v)
	}

	submit := func(o trusttest.EvidenceOpts) error {
		env := a.ev.Evidence(o)
		_, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci")
		return err
	}
	scan := func() string {
		v, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0")
		return v.ScanStatus
	}
	issued := reg.now().Add(-time.Hour)
	bare := passingFor(reg, d, "hello-skill", "1.0.0", issued)
	if err := submit(bare); err == nil || scan() != trust.ScanPending {
		t.Fatalf("curated evidence without declaration and BOM must be refused: %v %s", err, scan())
	}
	forked := bare
	forked.Skill, forked.SBOM = trusttest.Declaration("test", "MIT"), trusttest.BOM(pkg, "MIT", testProvRepo, "ffffffffffffffffffffffffffffffffffffffff")
	if err := submit(forked); err == nil || scan() != trust.ScanPending {
		t.Fatalf("a BOM whose upstream is not the verified provenance must be refused: %v %s", err, scan())
	}
	good := bare
	good.Skill, good.SBOM = trusttest.Declaration("test", "MIT"), trusttest.BOM(pkg, "MIT", testProvRepo, testProvCommit)
	if err := submit(good); err != nil || scan() != trust.ScanPassed {
		t.Fatalf("complete curated evidence: %v %s", err, scan())
	}
}

// Evidence for a package whose STORED bytes no longer hash to the recorded digest is refused: the tree is read from the store, never trusted.
func TestEvidenceTreeIsReadFromTheStoredPackage(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	pkg := createTestPackage(t)
	d := trusttest.Sha256Hex(pkg)
	prov := a.prov.Provenance(d)
	if _, err := publishSkill(t, reg, &prov, "alice"); err != nil {
		t.Fatal(err)
	}
	o := passingFor(reg, d, "hello-skill", "1.0.0", reg.now().Add(-time.Hour))
	other := trusttest.PassingEvidence(d, "hello-skill", "1.0.0", reg.now().Add(-time.Hour))
	other.TreeDigest = "sha256:" + d // a well-formed digest that is not the stored tree
	env := a.ev.Evidence(other)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err == nil {
		t.Fatal("evidence naming another tree must be refused")
	}
	env = a.ev.Evidence(o)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil {
		t.Fatalf("evidence bound to the stored tree: %v", err)
	}
}
