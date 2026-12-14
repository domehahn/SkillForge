package metadata

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// Legacy rows could carry statuses any maintainer set by hand. The migration
// must demote every claim that has no server-side verification record.
func TestLegacyUnverifiedStatusesAreDowngraded(t *testing.T) {
	repo, err := NewRepository(filepath.Join(t.TempDir(), "legacy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	ctx := context.Background()
	db := repo.GetDB()
	now := time.Now().UTC()

	if _, err := db.ExecContext(ctx, `INSERT INTO artifacts (kind, namespace, name, created_at, updated_at) VALUES ('skill','ns','a',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	for i, st := range [][2]string{{"signed", "passed"}, {"verified", "clean"}, {"verified", "verified"}, {"unsigned", "pending"}, {"rejected", "failed"}} {
		if _, err := db.ExecContext(ctx, `INSERT INTO artifact_versions (artifact_id, kind, namespace, name, version, digest_sha256, package_type, size_bytes, manifest, oci_descriptor, signature_status, scan_status, created_at)
			VALUES (1,'skill','ns','a',?, 'd', 'tgz', 1, '{}', '{}', ?, ?, ?)`, "1.0."+string(rune('0'+i)), st[0], st[1], now); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateServerVerifiedTrust(tx); err != nil {
		t.Fatalf("migration must be re-runnable: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		"1.0.0": {"unsigned", "pending"}, "1.0.1": {"unsigned", "pending"}, "1.0.2": {"unsigned", "pending"},
		"1.0.3": {"unsigned", "pending"}, "1.0.4": {"rejected", "failed"},
	}
	for v, w := range want {
		var sig, scan string
		if err := db.QueryRowContext(ctx, `SELECT signature_status, scan_status FROM artifact_versions WHERE version = ?`, v).Scan(&sig, &scan); err != nil {
			t.Fatal(err)
		}
		if sig != w[0] || scan != w[1] {
			t.Errorf("%s: got %s/%s want %s/%s", v, sig, scan, w[0], w[1])
		}
	}
}
