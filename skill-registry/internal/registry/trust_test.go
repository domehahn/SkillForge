package registry

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/skillforge/skill-registry/internal/metadata"
	"github.com/skillforge/skill-registry/internal/storage"
	"github.com/skillforge/skill-registry/internal/trust"
	"github.com/skillforge/skill-registry/internal/trust/trusttest"
)

func publishSkill(t *testing.T, reg *Registry, env *trust.Envelope, actor string) (*metadata.SkillVersion, error) {
	t.Helper()
	return reg.Publish(context.Background(), "test", "hello-skill", "1.0.0", createTestPackage(t), "tgz", PublishOptions{CreatedBy: actor, ProvenanceEnvelope: env})
}

func skillDigest(t *testing.T) string { return trusttest.Sha256Hex(createTestPackage(t)) }

func TestPublishSignatureStatusIsServerDerived(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	signer := trusttest.NewSigner()
	if _, err := reg.RegisterTrustedKey(ctx, "test", signer.PubB64, "provenance", "", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	digest := skillDigest(t)

	// No envelope: unsigned. (Nothing a client can claim in another field changes that.)
	v, err := publishSkill(t, reg, nil, "alice")
	if err != nil || v.SignatureStatus != trust.SigUnsigned || v.Trust != nil {
		t.Fatalf("expected unsigned, got %v %+v err=%v", v.SignatureStatus, v.Trust, err)
	}
	mirror, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0")
	if mirror.SignatureStatus != trust.SigUnsigned || mirror.ScanStatus != trust.ScanPending {
		t.Fatalf("mirror must be unsigned/pending, got %s/%s", mirror.SignatureStatus, mirror.ScanStatus)
	}

	// Each invalid envelope aborts the publish and stores nothing.
	other := trusttest.NewSigner()
	bad := map[string]trust.Envelope{
		"unregistered key": other.Provenance(digest),
		"wrong digest":     signer.Provenance(strings.Repeat("a", 64)),
	}
	tampered := signer.Provenance(digest)
	tampered.Signatures[0].Sig = signer.Provenance(strings.Repeat("b", 64)).Signatures[0].Sig
	bad["signature of other statement"] = tampered
	for name, env := range bad {
		env := env
		reg2, c2 := setupTestRegistry(t)
		if _, err := reg2.RegisterTrustedKey(ctx, "test", signer.PubB64, "provenance", "", nil, "admin"); err != nil {
			t.Fatal(err)
		}
		_, err := publishSkill(t, reg2, &env, "alice")
		if !errors.Is(err, ErrSignatureRejected) {
			t.Errorf("%s: expected ErrSignatureRejected, got %v", name, err)
		}
		if got, _ := reg2.repo.GetVersion(ctx, "test", "hello-skill", "1.0.0"); got != nil {
			t.Errorf("%s: rejected publish must not store a version", name)
		}
		c2()
	}

	// Valid envelope from a registered key: verified, with signer and time recorded.
	reg3, c3 := setupTestRegistry(t)
	defer c3()
	if _, err := reg3.RegisterTrustedKey(ctx, "test", signer.PubB64, "provenance", "", nil, "admin"); err != nil {
		t.Fatal(err)
	}
	env := signer.Provenance(digest)
	v, err = publishSkill(t, reg3, &env, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if v.SignatureStatus != trust.SigVerified || v.Trust == nil || v.Trust.SignerKeyID != signer.KeyID || v.Trust.SignatureVerifiedAt == nil {
		t.Fatalf("expected verified with signer record, got %s %+v", v.SignatureStatus, v.Trust)
	}
	stored, _ := reg3.GetVersion(ctx, "test", "hello-skill", "1.0.0")
	if stored.SignatureStatus != trust.SigVerified || stored.Trust.SourceRepository != "https://github.com/acme/demo" {
		t.Fatalf("stored record wrong: %s %+v", stored.SignatureStatus, stored.Trust)
	}
}

func TestRepositoryRefusesBornVerifiedWithoutRecord(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	for _, status := range []string{"verified", "signed", "rejected", "passed"} {
		sv := &metadata.SkillVersion{Name: "x", Namespace: "test", Version: "1.0.0", SignatureStatus: status, ValidationStatus: "valid"}
		if err := reg.repo.CreateVersion(ctx, sv); err == nil {
			t.Errorf("a version must not be created with signature_status %q and no verification record", status)
		}
	}
	art := &metadata.Artifact{Kind: "skill", Namespace: "test", Name: "x", Visibility: "public"}
	if err := reg.repo.CreateArtifact(ctx, art); err != nil {
		t.Fatal(err)
	}
	base := func(sig, scan string) *metadata.ArtifactVersion {
		return &metadata.ArtifactVersion{ArtifactID: art.ID, Kind: "skill", Namespace: "test", Name: "x", Version: "1.0.0", DigestSHA256: "d", PackageType: "tgz",
			SignatureStatus: sig, ScanStatus: scan, ValidationStatus: "valid", Manifest: &metadata.ArtifactManifest{}, OCIDescriptor: &metadata.OCIDescriptor{}}
	}
	for _, c := range [][2]string{{"unsigned", "passed"}, {"verified", "pending"}, {"signed", "pending"}, {"unsigned", "clean"}} {
		if err := reg.repo.CreateArtifactVersion(ctx, base(c[0], c[1])); err == nil {
			t.Errorf("artifact version born %s/%s must be refused", c[0], c[1])
		}
	}
	if err := reg.repo.CreateArtifactVersion(ctx, base("unsigned", "pending")); err != nil {
		t.Errorf("unsigned/pending must be accepted: %v", err)
	}
}

func TestEvidenceDrivesScanStatusAndTransitions(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	clock := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	reg.SetClock(func() time.Time { return clock })
	a := newAttestor(t, reg, "test")
	sv, err := publishSkill(t, reg, nil, "alice")
	if err != nil {
		t.Fatal(err)
	}
	d := sv.DigestSHA256
	submit := func(env trust.Envelope) error {
		_, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci")
		return err
	}
	scan := func() string {
		v, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0")
		return v.ScanStatus
	}

	// Rejected evidence never changes the status.
	wrongSubject := trusttest.PassingEvidence(strings.Repeat("c", 64), "hello-skill", "1.0.0", clock.Add(-time.Hour))
	expired := trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-48*time.Hour))
	stranger := trusttest.NewSigner()
	for name, env := range map[string]trust.Envelope{
		"wrong subject":                    a.ev.Evidence(wrongSubject),
		"expired":                          a.ev.Evidence(expired),
		"wrong signer":                     stranger.Evidence(trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-time.Hour))),
		"provenance key used for evidence": a.prov.Evidence(trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-time.Hour))),
	} {
		if err := submit(env); err == nil {
			t.Errorf("%s: expected rejection", name)
		}
		if s := scan(); s != trust.ScanPending {
			t.Fatalf("%s: scan status changed to %q", name, s)
		}
	}

	first := trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-2*time.Hour))
	if err := submit(a.ev.Evidence(first)); err != nil || scan() != trust.ScanPassed {
		t.Fatalf("passing evidence: err=%v scan=%s", err, scan())
	}
	// Identical bytes are an idempotent no-op; newer evidence creates a NEW reference and supersedes the old one;
	// the superseded envelope can never be replayed to roll the version back.
	if err := submit(a.ev.Evidence(first)); err != nil {
		t.Errorf("identical evidence must be idempotent: %v", err)
	}
	if err := submit(a.ev.Evidence(trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-time.Hour)))); err != nil {
		t.Errorf("newer evidence must refresh: %v", err)
	}
	if err := submit(a.ev.Evidence(first)); !errors.Is(err, ErrEvidenceReplay) {
		t.Errorf("replaying superseded evidence must be refused as replay, got %v", err)
	}
	// A failing result downgrades, and failed is terminal.
	bad := trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-30*time.Minute))
	bad.Status, bad.Verdict = "FAIL", "BLOCK"
	if err := submit(a.ev.Evidence(bad)); err != nil || scan() != trust.ScanFailed {
		t.Fatalf("failing evidence: err=%v scan=%s", err, scan())
	}
	if err := submit(a.ev.Evidence(trusttest.PassingEvidence(d, "hello-skill", "1.0.0", clock.Add(-time.Minute)))); err == nil || scan() != trust.ScanFailed {
		t.Fatalf("failed must stay failed: err=%v scan=%s", err, scan())
	}
}

func TestSignatureTransitionsAreOneWay(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	sv, _ := publishSkill(t, reg, nil, "alice")
	env := a.prov.Provenance(sv.DigestSHA256)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil {
		t.Fatal(err)
	}
	// verified -> verified is not a transition; the identical envelope is an idempotent no-op.
	if out, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil || !out.Idempotent {
		t.Errorf("identical provenance must be idempotent: %+v %v", out, err)
	}
	// Legacy skill row stays in sync.
	if v, _ := reg.GetVersion(ctx, "test", "hello-skill", "1.0.0"); v.SignatureStatus != trust.SigVerified {
		t.Errorf("skill row status = %s", v.SignatureStatus)
	}
	// After revocation the version is rejected and the state is terminal.
	if _, err := reg.RevokeTrustedKey(ctx, "test", a.prov.KeyID, "compromised", "admin"); err != nil {
		t.Fatal(err)
	}
	if v, _ := reg.GetVersion(ctx, "test", "hello-skill", "1.0.0"); v.SignatureStatus != trust.SigRejected {
		t.Errorf("revocation must reject, got %s", v.SignatureStatus)
	}
	if err := reg.repo.ApplyProvenance(ctx, "skill", "test", "hello-skill", "1.0.0", &trust.ProvenanceResult{KeyID: a.prov.KeyID}, time.Now(), []byte(`{}`), "x"); err == nil {
		t.Error("rejected -> verified must be impossible")
	}
}

func TestKeyRevocationCascadeRotationAndRegistrationRules(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	sv, _ := publishSkill(t, reg, nil, "alice")
	a.attest("skill", "hello-skill", "1.0.0", sv.DigestSHA256)

	// Duplicate and malformed registrations.
	if _, err := reg.RegisterTrustedKey(ctx, "test", a.prov.PubB64, "provenance", "", nil, "admin"); !errors.Is(err, metadata.ErrKeyExists) {
		t.Errorf("duplicate key must be refused, got %v", err)
	}
	if _, err := reg.RegisterTrustedKey(ctx, "test", "AAAA", "provenance", "", nil, "admin"); err == nil {
		t.Error("short key must be refused")
	}
	if _, err := reg.RegisterTrustedKey(ctx, "test", trusttest.NewSigner().PubB64, "signing", "", nil, "admin"); err == nil {
		t.Error("unknown usage must be refused")
	}
	past := time.Now().Add(-time.Hour)
	if _, err := reg.RegisterTrustedKey(ctx, "test", trusttest.NewSigner().PubB64, "provenance", "", &past, "admin"); err == nil {
		t.Error("already expired key must be refused")
	}

	// Rotation retires the old key (existing verifications stay) and the old key can't verify new submissions.
	next := trusttest.NewSigner()
	if _, err := reg.RotateTrustedKey(ctx, "test", a.prov.KeyID, next.PubB64, nil, "rotated", "admin", 0); err != nil {
		t.Fatal(err)
	}
	if v, _ := reg.GetVersion(ctx, "test", "hello-skill", "1.0.0"); v.SignatureStatus != trust.SigVerified {
		t.Errorf("rotation must keep prior verification, got %s", v.SignatureStatus)
	}
	_, err := reg.Publish(ctx, "test", "hello-skill", "1.0.1", createTestPackageVersion(t, "1.0.1"), "tgz",
		PublishOptions{CreatedBy: "alice", ProvenanceEnvelope: ptrEnv(a.prov.Provenance(trusttest.Sha256Hex(createTestPackageVersion(t, "1.0.1"))))})
	if !errors.Is(err, ErrSignatureRejected) {
		t.Errorf("retired key must not verify new publishes, got %v", err)
	}
	env := next.Provenance(trusttest.Sha256Hex(createTestPackageVersion(t, "1.0.1")))
	if v, err := reg.Publish(ctx, "test", "hello-skill", "1.0.1", createTestPackageVersion(t, "1.0.1"), "tgz", PublishOptions{CreatedBy: "alice", ProvenanceEnvelope: &env}); err != nil || v.SignatureStatus != trust.SigVerified {
		t.Fatalf("replacement key must verify: %v", err)
	}

	// Revoke the evidence key: the passed scan becomes rejected.
	impact, err := reg.RevokeTrustedKey(ctx, "test", a.ev.KeyID, "leaked", "admin")
	if err != nil || impact.ScansRejected != 1 {
		t.Fatalf("revoke impact: %v %+v", err, impact)
	}
	if v, _ := reg.repo.GetArtifactVersion(ctx, "skill", "test", "hello-skill", "1.0.0"); v.ScanStatus != trust.ScanRejected {
		t.Errorf("scan must be rejected after signer revocation, got %s", v.ScanStatus)
	}
	// Revoked keys never come back, revoking needs a reason, and revoked -> retired is not a move.
	if _, err := reg.RevokeTrustedKey(ctx, "test", a.ev.KeyID, "again", "admin"); err == nil {
		t.Error("revoking twice must fail")
	}
	if _, err := reg.RevokeTrustedKey(ctx, "test", next.KeyID, " ", "admin"); err == nil {
		t.Error("revocation needs a reason")
	}
	if _, err := reg.RegisterTrustedKey(ctx, "test", a.ev.PubB64, "evidence", "", nil, "admin"); !errors.Is(err, metadata.ErrKeyExists) {
		t.Error("a revoked key must not be re-registrable")
	}
	// Audit trail exists.
	rows, err := reg.repo.GetDB().QueryContext(ctx, `SELECT action FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for rows.Next() {
		var a string
		_ = rows.Scan(&a)
		kinds = append(kinds, a)
	}
	rows.Close()
	for _, want := range []string{"key.register", "key.rotate", "key.revoke", "attestation.verified"} {
		if !strings.Contains(strings.Join(kinds, ","), want) {
			t.Errorf("audit log lacks %s: %v", want, kinds)
		}
	}
}

func TestPromotionAndActivationGatesNeedFreshVerifiedEvidence(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	clock := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	reg.SetClock(func() time.Time { return clock })
	a := newAttestor(t, reg, "test")
	sv, _ := publishSkill(t, reg, nil, "alice")

	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "bob"); err == nil {
		t.Fatal("unsigned+unscanned must not be taggable")
	}
	// Signature alone is not enough.
	prov := a.prov.Provenance(sv.DigestSHA256)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &prov, "ci"); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "bob"); err == nil {
		t.Fatal("verified but unscanned must not be taggable")
	}
	ev := a.ev.Evidence(trusttest.PassingEvidence(sv.DigestSHA256, "hello-skill", "1.0.0", clock.Add(-time.Hour)))
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &ev, "ci"); err != nil {
		t.Fatal(err)
	}
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "alice"); !errors.Is(err, ErrSelfPromotion) {
		t.Fatalf("self-promotion must be refused, got %v", err)
	}
	// Evidence expires: gates close again.
	clock = clock.Add(48 * time.Hour)
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "bob"); err == nil {
		t.Fatal("expired evidence must not satisfy the gate")
	}
	clock = clock.Add(-48 * time.Hour)
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "bob"); err != nil {
		t.Fatalf("fresh verified evidence must satisfy the gate: %v", err)
	}
}

func TestDownloadRefusesWithdrawnVersionsAndVerifiesDigest(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	sv, _ := publishSkill(t, reg, nil, "alice")
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "1.0.0"); err != nil {
		t.Fatalf("plain unsigned download must work: %v", err)
	}

	// yanked
	if err := reg.YankVersion(ctx, "test", "hello-skill", "1.0.0", "bad", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrWithdrawn) {
		t.Fatalf("yanked download must be withdrawn, got %v", err)
	}
	if _, _, err := reg.DownloadArtifact(ctx, "skill", "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrWithdrawn) {
		t.Fatalf("yanked artifact download must be withdrawn, got %v", err)
	}
	if data, _, err := reg.DownloadForensic(ctx, "test", "hello-skill", "1.0.0", "admin"); err != nil || len(data) == 0 {
		t.Fatalf("forensic read must work: %v", err)
	}
	if _, _, err := reg.DownloadArtifactForensic(ctx, "skill", "test", "hello-skill", "1.0.0", "admin"); err != nil {
		t.Fatalf("forensic artifact read must work: %v", err)
	}
	if err := reg.UnyankVersion(ctx, "test", "hello-skill", "1.0.0", "admin"); err != nil {
		t.Fatal(err)
	}

	// failed scan
	bad := trusttest.PassingEvidence(sv.DigestSHA256, "hello-skill", "1.0.0", time.Now().Add(-time.Minute))
	bad.Status, bad.Verdict = "FAIL", "BLOCK"
	env := a.ev.Evidence(bad)
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &env, "ci"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrWithdrawn) {
		t.Fatalf("failed scan must withdraw, got %v", err)
	}

	// rejected signature (revoked signer) on a second version
	reg2, c2 := setupTestRegistry(t)
	defer c2()
	a2 := newAttestor(t, reg2, "test")
	sv2, _ := publishSkill(t, reg2, nil, "alice")
	pe := a2.prov.Provenance(sv2.DigestSHA256)
	if _, err := reg2.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &pe, "ci"); err != nil {
		t.Fatal(err)
	}
	if _, err := reg2.RevokeTrustedKey(ctx, "test", a2.prov.KeyID, "compromised", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg2.Download(ctx, "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrWithdrawn) {
		t.Fatalf("rejected signature must withdraw, got %v", err)
	}
}

func TestDownloadDetectsTamperedBlob(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	sv, _ := publishSkill(t, reg, nil, "alice")
	var found string
	_ = filepath.Walk(testDataDir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && strings.Contains(p, sv.DigestSHA256) {
			found = p
		}
		return nil
	})
	if found == "" {
		t.Fatal("blob not found")
	}
	if err := os.WriteFile(found, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "1.0.0"); err == nil {
		t.Fatal("tampered blob must not be served")
	}
	if _, _, err := reg.DownloadArtifact(ctx, "skill", "test", "hello-skill", "1.0.0"); err == nil {
		t.Fatal("tampered blob must not be served via artifact path")
	}
}

func TestPublishedDigestIsImmutable(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	first, _ := publishSkill(t, reg, nil, "alice")
	other := createTestPackageVersion(t, "1.0.0")
	other = append(other[:len(other):len(other)], 0) // different bytes, same coordinates
	if _, err := reg.Publish(ctx, "test", "hello-skill", "1.0.0", other, "tgz", PublishOptions{CreatedBy: "mallory", Force: true}); err == nil {
		t.Fatal("republishing an existing version must fail even with force")
	}
	got, _ := reg.GetVersion(ctx, "test", "hello-skill", "1.0.0")
	if got.DigestSHA256 != first.DigestSHA256 || got.CreatedBy != "alice" {
		t.Fatalf("published version was altered: %+v", got)
	}
}

func TestUnclaimedNamespaceAndRoleModel(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	for _, role := range []string{"publisher", "maintainer", "owner", "promoter"} {
		if ok, _ := reg.AuthorizeNamespace(ctx, "unclaimed", "mallory", role); ok {
			t.Errorf("anyone must not get %s in an unclaimed namespace", role)
		}
	}
	if ok, _ := reg.AuthorizeNamespace(ctx, "unclaimed", "anyone", "reader"); !ok {
		t.Error("unclaimed namespaces stay readable")
	}
	// Publishing does not make the publisher an owner.
	data := artifactPackage(t, map[string]string{"artifact.yaml": artifactManifest("prompt", "fresh", "p", "1.0.0", "PROMPT.md", ""), "PROMPT.md": "# p"})
	if _, err := reg.PublishArtifact(ctx, "prompt", "fresh", "p", "1.0.0", data, "tgz", "mallory"); err != nil {
		t.Fatal(err)
	}
	if members, _ := reg.ListNamespaceMembers(ctx, "fresh"); len(members) != 0 {
		t.Fatalf("publish must not create ownership: %+v", members)
	}
	if ok, _ := reg.AuthorizeNamespace(ctx, "fresh", "mallory", "publisher"); ok {
		t.Fatal("first publisher must not gain write access")
	}

	cases := []struct {
		role, need string
		want       bool
	}{
		{"reader", "publisher", false}, {"publisher", "publisher", true}, {"publisher", "maintainer", false}, {"maintainer", "publisher", true},
		{"owner", "maintainer", true}, {"owner", "promoter", false}, {"maintainer", "promoter", false}, {"publisher", "promoter", false},
		{"promoter", "promoter", true}, {"promoter", "reader", true}, {"promoter", "publisher", false}, {"promoter", "maintainer", false},
		{"", "reader", false}, {"bogus", "reader", false},
	}
	for _, c := range cases {
		if got := RoleAllows(c.role, c.need); got != c.want {
			t.Errorf("RoleAllows(%q,%q)=%v want %v", c.role, c.need, got, c.want)
		}
	}
	if _, err := reg.UpsertNamespaceMember(ctx, "fresh", "x", "root"); err == nil {
		t.Error("unknown role must be refused")
	}
}

func ptrEnv(e trust.Envelope) *trust.Envelope { return &e }

func TestPromotionNeedsVerifiedSignatureEvenWithPassedScan(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	a := newAttestor(t, reg, "test")
	sv, _ := publishSkill(t, reg, nil, "alice")
	ev := a.ev.Evidence(trusttest.PassingEvidence(sv.DigestSHA256, "hello-skill", "1.0.0", reg.now().Add(-time.Hour)))
	if _, err := reg.SubmitSignedEvidence(ctx, "skill", "test", "hello-skill", "1.0.0", &ev, "ci"); err != nil {
		t.Fatal(err)
	}
	if err := reg.PromoteArtifact(ctx, "skill", "test", "hello-skill", "1.0.0", "stable", "bob"); err == nil {
		t.Fatal("a passed scan without a verified signature must not be promotable")
	}
	if err := reg.SetDistTag(ctx, "test", "hello-skill", "stable", "1.0.0", "bob"); err == nil {
		t.Fatal("a passed scan without a verified signature must not be taggable")
	}
}

// tamperingBackend serves different bytes than were stored, as a corrupted or
// malicious object store would, without the storage layer noticing.
type tamperingBackend struct{ storage.Backend }

func (b tamperingBackend) Retrieve(digest string) ([]byte, error) {
	data, err := b.Backend.Retrieve(digest)
	if err != nil {
		return nil, err
	}
	return append(data[:len(data):len(data)], 0), nil
}

func TestDownloadRechecksDigestIndependentlyOfStorage(t *testing.T) {
	reg, cleanup := setupTestRegistry(t)
	defer cleanup()
	ctx := context.Background()
	if _, err := publishSkill(t, reg, nil, "alice"); err != nil {
		t.Fatal(err)
	}
	reg.storage = tamperingBackend{reg.storage}
	if _, _, err := reg.Download(ctx, "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("skill download must fail integrity, got %v", err)
	}
	if _, _, err := reg.DownloadArtifact(ctx, "skill", "test", "hello-skill", "1.0.0"); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("artifact download must fail integrity, got %v", err)
	}
	if _, _, err := reg.DownloadForensic(ctx, "test", "hello-skill", "1.0.0", "admin"); !errors.Is(err, ErrIntegrity) {
		t.Fatalf("forensic reads are integrity checked too, got %v", err)
	}
}
