package metadata

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A deployment that predates evidence references may hold versions that are "passed" or tagged although no
// accepted evidence reference backs them. The migration demotes them and removes the tags; it never invents evidence.
func TestMigrateTrustStateDemotesLegacyStatusesAndTags(t *testing.T) {
	repo, err := NewRepository(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	db := repo.GetDB()
	now := time.Now().UTC()
	exec := func(q string, args ...interface{}) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	exec(`INSERT INTO artifacts (kind, namespace, name, created_at, updated_at) VALUES ('skill','ns','a',?,?)`, now, now)
	ver := func(v, sig, scan string) {
		exec(`INSERT INTO artifact_versions (artifact_id, kind, namespace, name, version, digest_sha256, package_type, size_bytes, manifest, oci_descriptor, signature_status, scan_status, created_at)
			VALUES (1,'skill','ns','a',?, ?, 'tgz', 1, '{}', '{}', ?, ?, ?)`, v, "d"+v, sig, scan, now)
	}
	ver("1.0.0", "verified", "passed") // legacy: passed without any evidence reference
	ver("1.1.0", "verified", "passed") // proper: gets an accepted reference below
	ver("1.2.0", "unsigned", "pending")
	exec(`INSERT INTO version_trust (kind, namespace, name, version, signer_key_id, signature_verified_at) VALUES ('skill','ns','a','1.0.0','sha256:k',?)`, now)
	exec(`INSERT INTO version_trust (kind, namespace, name, version, signer_key_id, signature_verified_at) VALUES ('skill','ns','a','1.1.0','sha256:k',?)`, now)
	ref, _, err := insertEvidenceRef(ctx, db, &EvidenceRef{Kind: "skill", Namespace: "ns", Name: "a", Version: "1.1.0", Type: EvidenceTypeScan,
		PayloadType: "application/vnd.skil.security-evidence.v1+json", SubjectDigest: "d1.1.0", SignerKeyID: "sha256:k", AcceptedAt: now, AcceptedBy: "ci", Envelope: []byte(`{"payloadType":"x"}`)})
	if err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE version_trust SET scan_evidence_ref = ? WHERE version = '1.1.0'`, ref.Digest)
	for tag, v := range map[string]string{"latest": "1.2.0", "old": "1.0.0", "stable": "1.1.0"} {
		exec(`INSERT INTO artifact_dist_tags (artifact_id, tag, version, updated_at, updated_by) VALUES (1, ?, ?, ?, 'x')`, tag, v, now)
	}

	dry, err := repo.MigrateTrustState(ctx, true, "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(dry.ScanDemoted) != 1 || dry.ScanDemoted[0] != "skill/ns/a@1.0.0" || len(dry.TagsRemoved) != 2 || !dry.DryRun {
		t.Fatalf("dry run report: %+v", dry)
	}
	var scan string
	_ = db.QueryRow(`SELECT scan_status FROM artifact_versions WHERE version = '1.0.0'`).Scan(&scan)
	if scan != "passed" {
		t.Fatalf("a dry run must not change anything, scan=%s", scan)
	}

	rep, err := repo.MigrateTrustState(ctx, false, "migrate")
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.ScanDemoted) != 1 || len(rep.TagsRemoved) != 2 || rep.VersionsEligible != 1 || rep.VersionsNeedingWork != 2 {
		t.Fatalf("report: %+v", rep)
	}
	_ = db.QueryRow(`SELECT scan_status FROM artifact_versions WHERE version = '1.0.0'`).Scan(&scan)
	if scan != "pending" {
		t.Fatalf("legacy passed scan without evidence must be demoted, got %s", scan)
	}
	_ = db.QueryRow(`SELECT scan_status FROM artifact_versions WHERE version = '1.1.0'`).Scan(&scan)
	if scan != "passed" {
		t.Fatalf("backed scan must be kept, got %s", scan)
	}
	tags, _ := repo.ListArtifactDistTags(ctx, 1)
	if len(tags) != 1 || tags["stable"] != "1.1.0" {
		t.Fatalf("only the tag on the verified, referenced version survives: %v", tags)
	}
	// Idempotent.
	again, err := repo.MigrateTrustState(ctx, false, "migrate")
	if err != nil || len(again.ScanDemoted)+len(again.TagsRemoved)+len(again.SignatureDemoted) != 0 {
		t.Fatalf("second run must be a no-op: %+v %v", again, err)
	}
}

func TestEvidenceMonotonicAcceptanceTime(t *testing.T) {
	repo, err := NewRepository(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	later := time.Now().UTC().Add(time.Hour)
	earlier := time.Now().UTC()
	a, _, err := insertEvidenceRef(ctx, repo.GetDB(), &EvidenceRef{Kind: "skill", Namespace: "n", Name: "a", Version: "1", Type: EvidenceTypeScan, PayloadType: "p", SubjectDigest: "d", SignerKeyID: "k", AcceptedAt: later, Envelope: []byte("one")})
	if err != nil {
		t.Fatal(err)
	}
	// A clock that stepped backwards (or a skewed replica) must not make a later acceptance look older.
	b, _, err := insertEvidenceRef(ctx, repo.GetDB(), &EvidenceRef{Kind: "skill", Namespace: "n", Name: "a", Version: "1", Type: EvidenceTypeScan, PayloadType: "p", SubjectDigest: "d", SignerKeyID: "k", AcceptedAt: earlier, Envelope: []byte("two")})
	if err != nil {
		t.Fatal(err)
	}
	if b.AcceptedAt.Before(a.AcceptedAt) || b.ID <= a.ID {
		t.Fatalf("acceptance must be monotonic: a=%v/%d b=%v/%d", a.AcceptedAt, a.ID, b.AcceptedAt, b.ID)
	}
}
