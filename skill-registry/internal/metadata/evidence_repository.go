package metadata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/database"
)

// Evidence reference types.
const (
	EvidenceTypeScan       = "scan"
	EvidenceTypeProvenance = "provenance"
	// EvidenceTypeEvaluation is a skeval Verified Evaluation. The current one of a version is its single accepted evaluation reference: a new
	// one supersedes the previous one (ApplyEvaluationEvidence).
	EvidenceTypeEvaluation = "evaluation"
)

// Evidence reference states. Only "accepted" references are served to consumers.
// The envelope of a reference never changes; only this state moves, forward only.
const (
	EvidenceAccepted   = "accepted"
	EvidenceSuperseded = "superseded" // newer evidence for the same version was accepted
	EvidenceRevoked    = "revoked"    // the signing key was revoked
)

// ErrEvidenceImmutable is returned when something tries to rewrite an accepted reference.
var ErrEvidenceImmutable = errors.New("evidence references are immutable")

// EvidenceRef is an immutable, content-addressed reference to a signed DSSE
// envelope that the server verified and accepted for exactly one version.
// Digest is "sha256:" + hex of the exact envelope bytes. A version record
// points at the reference accepted by the verifier (VersionTrust.ScanEvidenceRef
// and ProvenanceRef); new evidence never replaces a reference, it creates a new one.
type EvidenceRef struct {
	ID            int64     `json:"seq"`
	Kind          string    `json:"kind"`
	Namespace     string    `json:"namespace"`
	Name          string    `json:"name"`
	Version       string    `json:"version"`
	Type          string    `json:"type"`
	Digest        string    `json:"digest"`
	PayloadType   string    `json:"payload_type"`
	SubjectDigest string    `json:"subject_digest"`
	SignerKeyID   string    `json:"signer_key_id"`
	Status        string    `json:"status"`
	StatusReason  string    `json:"status_reason,omitempty"`
	AcceptedAt    time.Time `json:"accepted_at"`
	AcceptedBy    string    `json:"accepted_by"`
	// Envelope holds the exact accepted bytes; never serialised in listings.
	Envelope []byte `json:"-"`
}

// EvidenceDigest returns the canonical reference digest of envelope bytes.
func EvidenceDigest(envelope []byte) string {
	sum := sha256.Sum256(envelope)
	return "sha256:" + hex.EncodeToString(sum[:])
}

const evidenceColumns = `id, kind, namespace, name, version, ref_type, digest, payload_type, subject_digest, signer_key_id,
	status, status_reason, accepted_at, accepted_by, envelope_b64`

func scanEvidence(row interface{ Scan(...interface{}) error }) (*EvidenceRef, error) {
	var e EvidenceRef
	var b64 string
	if err := row.Scan(&e.ID, &e.Kind, &e.Namespace, &e.Name, &e.Version, &e.Type, &e.Digest, &e.PayloadType, &e.SubjectDigest,
		&e.SignerKeyID, &e.Status, &e.StatusReason, &e.AcceptedAt, &e.AcceptedBy, &b64); err != nil {
		return nil, err
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("stored evidence envelope is corrupt: %w", err)
	}
	e.Envelope = raw
	e.AcceptedAt = e.AcceptedAt.UTC()
	return &e, nil
}

// migrateEvidenceRefs is migration meta_017: immutable evidence references and the
// pointers from the version record to them.
func (r *Repository) migrateEvidenceRefs(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS evidence_refs (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			kind TEXT NOT NULL,
			namespace TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			ref_type TEXT NOT NULL,
			digest TEXT NOT NULL,
			payload_type TEXT NOT NULL,
			subject_digest TEXT NOT NULL,
			signer_key_id TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'accepted',
			status_reason TEXT NOT NULL DEFAULT '',
			accepted_at DATETIME NOT NULL,
			accepted_by TEXT NOT NULL DEFAULT '',
			envelope_b64 TEXT NOT NULL,
			UNIQUE(kind, namespace, name, version, digest)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_evidence_refs_version ON evidence_refs(kind, namespace, name, version)`,
		`CREATE INDEX IF NOT EXISTS idx_evidence_refs_signer ON evidence_refs(namespace, signer_key_id)`,
		`ALTER TABLE version_trust ADD COLUMN scan_evidence_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE version_trust ADD COLUMN provenance_ref TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE promotions ADD COLUMN evidence_digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE artifact_dist_tags ADD COLUMN evidence_digest TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE trusted_keys ADD COLUMN overlap_until DATETIME`,
	}
	if r.driver == database.DriverSQLite || r.driver == "" {
		// Defence in depth: even a direct UPDATE/DELETE cannot rewrite an accepted
		// envelope. Only the lifecycle columns (status, status_reason) may change,
		// and a non-accepted state is terminal.
		stmts = append(stmts,
			`CREATE TRIGGER IF NOT EXISTS evidence_refs_no_rewrite BEFORE UPDATE ON evidence_refs
			WHEN OLD.id != NEW.id OR OLD.kind != NEW.kind OR OLD.namespace != NEW.namespace OR OLD.name != NEW.name
				OR OLD.version != NEW.version OR OLD.ref_type != NEW.ref_type OR OLD.digest != NEW.digest
				OR OLD.payload_type != NEW.payload_type OR OLD.subject_digest != NEW.subject_digest
				OR OLD.signer_key_id != NEW.signer_key_id OR OLD.accepted_at != NEW.accepted_at
				OR OLD.accepted_by != NEW.accepted_by OR OLD.envelope_b64 != NEW.envelope_b64
				OR (OLD.status != 'accepted' AND NEW.status != OLD.status)
			BEGIN SELECT RAISE(ABORT, 'evidence references are immutable'); END`,
			`CREATE TRIGGER IF NOT EXISTS evidence_refs_no_delete BEFORE DELETE ON evidence_refs
			BEGIN SELECT RAISE(ABORT, 'evidence references are immutable'); END`,
		)
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			msg := err.Error()
			if strings.Contains(msg, "duplicate column name") || strings.Contains(msg, "already exists") {
				continue
			}
			return fmt.Errorf("%s: %w", firstLine(stmt), err)
		}
	}
	return nil
}

// insertEvidenceRef stores a new accepted reference. Re-inserting the same bytes is a
// no-op that returns the existing reference (inserted=false). accepted_at never
// goes backwards relative to the references already stored (monotonic ordering on
// top of the server clock); the autoincrement id is the authoritative order.
func insertEvidenceRef(ctx context.Context, db execer, ref *EvidenceRef) (*EvidenceRef, bool, error) {
	if len(ref.Envelope) == 0 {
		return nil, false, errors.New("evidence envelope is empty")
	}
	ref.Digest = EvidenceDigest(ref.Envelope)
	var prev sql.NullTime
	if err := db.QueryRowContext(ctx, `SELECT accepted_at FROM evidence_refs ORDER BY id DESC LIMIT 1`).Scan(&prev); err != nil && err != sql.ErrNoRows {
		return nil, false, err
	}
	at := ref.AcceptedAt.UTC()
	if prev.Valid && at.Before(prev.Time) {
		at = prev.Time.UTC()
	}
	res, err := db.ExecContext(ctx, `
		INSERT INTO evidence_refs (kind, namespace, name, version, ref_type, digest, payload_type, subject_digest, signer_key_id,
			status, status_reason, accepted_at, accepted_by, envelope_b64)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'accepted', '', ?, ?, ?)
		ON CONFLICT(kind, namespace, name, version, digest) DO NOTHING
	`, ref.Kind, ref.Namespace, ref.Name, ref.Version, ref.Type, ref.Digest, ref.PayloadType, ref.SubjectDigest, ref.SignerKeyID,
		at, ref.AcceptedBy, base64.StdEncoding.EncodeToString(ref.Envelope))
	if err != nil {
		return nil, false, err
	}
	n, _ := res.RowsAffected()
	got, err := scanEvidence(db.QueryRowContext(ctx, `SELECT `+evidenceColumns+` FROM evidence_refs
		WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND digest = ?`, ref.Kind, ref.Namespace, ref.Name, ref.Version, ref.Digest))
	if err != nil {
		return nil, false, err
	}
	return got, n == 1, nil
}

// GetEvidenceRef returns the reference with the given digest for exactly this version.
func (r *Repository) GetEvidenceRef(ctx context.Context, kind, namespace, name, version, digest string) (*EvidenceRef, error) {
	e, err := scanEvidence(r.db.QueryRowContext(ctx, `SELECT `+evidenceColumns+` FROM evidence_refs
		WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND digest = ?`, kind, namespace, name, version, digest))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return e, err
}

// ListEvidenceRefs returns every reference of a version, oldest first.
func (r *Repository) ListEvidenceRefs(ctx context.Context, kind, namespace, name, version string) ([]EvidenceRef, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+evidenceColumns+` FROM evidence_refs
		WHERE kind = ? AND namespace = ? AND name = ? AND version = ? ORDER BY id`, kind, namespace, name, version)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []EvidenceRef{}
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *e)
	}
	return out, rows.Err()
}

// storeProvenanceRef records the provenance envelope that made a version verified.
func storeProvenanceRef(ctx context.Context, db execer, kind, namespace, name, version, digestHex, signer string, raw []byte, at time.Time, actor string) error {
	ref := &EvidenceRef{Kind: kind, Namespace: namespace, Name: name, Version: version, Type: EvidenceTypeProvenance,
		PayloadType: "application/vnd.in-toto+json", SubjectDigest: digestHex, SignerKeyID: signer, AcceptedAt: at, AcceptedBy: actor, Envelope: raw}
	stored, _, err := insertEvidenceRef(ctx, db, ref)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE version_trust SET provenance_ref = ? WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		stored.Digest, kind, namespace, name, version)
	return err
}

// ApplyEvaluationEvidence stores a verified skeval Verified Evaluation for a version and supersedes the evaluation reference it replaces, in
// one transaction. It does not touch the version's signature or scan state.
func (r *Repository) ApplyEvaluationEvidence(ctx context.Context, kind, namespace, name, version, subjectDigestHex, signer string, raw []byte, at time.Time, actor string) error {
	return retryBusy(func() error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		ref, _, err := insertEvidenceRef(ctx, tx, &EvidenceRef{Kind: kind, Namespace: namespace, Name: name, Version: version, Type: EvidenceTypeEvaluation,
			PayloadType: "application/vnd.skeval.verified-evaluation.v1+json", SubjectDigest: subjectDigestHex, SignerKeyID: signer, AcceptedAt: at, AcceptedBy: actor, Envelope: raw})
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE evidence_refs SET status = 'superseded', status_reason = ?
			WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND ref_type = ? AND digest <> ? AND status = 'accepted'`,
			"superseded by "+ref.Digest, kind, namespace, name, version, EvidenceTypeEvaluation, ref.Digest); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// ---- migration of existing deployments ----

// TrustMigrationReport lists what MigrateTrustState changed (or would change in a dry run).
type TrustMigrationReport struct {
	DryRun              bool     `json:"dry_run"`
	ScanDemoted         []string `json:"scan_demoted"`
	SignatureDemoted    []string `json:"signature_demoted"`
	TagsRemoved         []string `json:"tags_removed"`
	EvidenceRefs        int      `json:"evidence_refs"`
	VersionsEligible    int      `json:"versions_eligible"`
	VersionsNeedingWork int      `json:"versions_needing_attestation"`
}

// MigrateTrustState brings data created before evidence references existed in line
// with the evidence contract, failing closed. It never invents evidence:
//
//   - a version whose scan_status is "passed" but that has no accepted evidence
//     reference is demoted to "pending" (it must be re-attested with signed evidence);
//   - a version that is "verified" without a recorded verification (signer key) is demoted to "unsigned";
//   - a dist-tag that points at a version that is not verified with an accepted evidence
//     reference is removed.
func (r *Repository) MigrateTrustState(ctx context.Context, dryRun bool, actor string) (*TrustMigrationReport, error) {
	report := &TrustMigrationReport{DryRun: dryRun, ScanDemoted: []string{}, SignatureDemoted: []string{}, TagsRemoved: []string{}}
	err := retryBusy(func() error {
		report.ScanDemoted, report.SignatureDemoted, report.TagsRemoved = []string{}, []string{}, []string{}
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		collect := func(query string, args ...interface{}) ([]string, error) {
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			defer rows.Close()
			var out []string
			for rows.Next() {
				var kind, ns, name, version string
				if err := rows.Scan(&kind, &ns, &name, &version); err != nil {
					return nil, err
				}
				out = append(out, kind+"/"+ns+"/"+name+"@"+version)
			}
			return out, rows.Err()
		}
		noScanRef := `FROM artifact_versions av WHERE av.scan_status = 'passed' AND NOT EXISTS (
			SELECT 1 FROM version_trust vt JOIN evidence_refs er ON er.kind = vt.kind AND er.namespace = vt.namespace AND er.name = vt.name
				AND er.version = vt.version AND er.digest = vt.scan_evidence_ref
			WHERE vt.kind = av.kind AND vt.namespace = av.namespace AND vt.name = av.name AND vt.version = av.version
				AND vt.scan_evidence_ref != '' AND er.status = 'accepted')`
		if report.ScanDemoted, err = collect(`SELECT av.kind, av.namespace, av.name, av.version ` + noScanRef); err != nil {
			return err
		}
		noSigner := `FROM artifact_versions av WHERE av.signature_status = 'verified' AND NOT EXISTS (
			SELECT 1 FROM version_trust vt WHERE vt.kind = av.kind AND vt.namespace = av.namespace AND vt.name = av.name
				AND vt.version = av.version AND vt.signer_key_id != '')`
		if report.SignatureDemoted, err = collect(`SELECT av.kind, av.namespace, av.name, av.version ` + noSigner); err != nil {
			return err
		}
		if !dryRun {
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET scan_status = 'pending' WHERE id IN (SELECT av.id `+noScanRef+`)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET signature_status = 'unsigned' WHERE id IN (SELECT av.id `+noSigner+`)`); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE skill_versions SET signature_status = 'unsigned' WHERE signature_status = 'verified' AND NOT EXISTS (
				SELECT 1 FROM version_trust vt WHERE vt.kind = 'skill' AND vt.namespace = skill_versions.namespace AND vt.name = skill_versions.name
					AND vt.version = skill_versions.version AND vt.signer_key_id != '')`); err != nil {
				return err
			}
		}
		// Tags: after demotion above, a tag target is acceptable only if it is verified, passed and referenced.
		eligible := `av.signature_status = 'verified' AND av.scan_status = 'passed' AND EXISTS (
			SELECT 1 FROM version_trust vt JOIN evidence_refs er ON er.kind = vt.kind AND er.namespace = vt.namespace AND er.name = vt.name
				AND er.version = vt.version AND er.digest = vt.scan_evidence_ref
			WHERE vt.kind = av.kind AND vt.namespace = av.namespace AND vt.name = av.name AND vt.version = av.version
				AND vt.scan_evidence_ref != '' AND er.status = 'accepted')`
		demotedScan := map[string]bool{}
		for _, s := range report.ScanDemoted {
			demotedScan[s] = true
		}
		demotedSig := map[string]bool{}
		for _, s := range report.SignatureDemoted {
			demotedSig[s] = true
		}
		tagRows, err := tx.QueryContext(ctx, `SELECT dt.artifact_id, dt.tag, a.kind, a.namespace, a.name, dt.version,
			CASE WHEN EXISTS (SELECT 1 FROM artifact_versions av WHERE av.artifact_id = dt.artifact_id AND av.version = dt.version AND `+eligible+`) THEN 1 ELSE 0 END
			FROM artifact_dist_tags dt JOIN artifacts a ON a.id = dt.artifact_id`)
		if err != nil {
			return err
		}
		type tagRow struct {
			artifactID                   int64
			tag, kind, ns, name, version string
			ok                           int
		}
		var tags []tagRow
		for tagRows.Next() {
			var t tagRow
			if err := tagRows.Scan(&t.artifactID, &t.tag, &t.kind, &t.ns, &t.name, &t.version, &t.ok); err != nil {
				tagRows.Close()
				return err
			}
			tags = append(tags, t)
		}
		tagRows.Close()
		for _, t := range tags {
			id := t.kind + "/" + t.ns + "/" + t.name + "@" + t.version
			if t.ok == 1 && !demotedScan[id] && !demotedSig[id] {
				continue
			}
			report.TagsRemoved = append(report.TagsRemoved, id+" tag="+t.tag)
			if !dryRun {
				if _, err := tx.ExecContext(ctx, `DELETE FROM artifact_dist_tags WHERE artifact_id = ? AND tag = ?`, t.artifactID, t.tag); err != nil {
					return err
				}
				if t.kind == "skill" {
					if _, err := tx.ExecContext(ctx, `DELETE FROM dist_tags WHERE tag = ? AND skill_id IN (SELECT id FROM skills WHERE namespace = ? AND name = ?)`, t.tag, t.ns, t.name); err != nil {
						return err
					}
				}
			}
		}
		if !dryRun {
			// Legacy skill tags that have no artifact mirror counterpart (or that point elsewhere) are cleaned the same way.
			if _, err := tx.ExecContext(ctx, `DELETE FROM dist_tags WHERE NOT EXISTS (
				SELECT 1 FROM skills s JOIN artifacts a ON a.kind = 'skill' AND a.namespace = s.namespace AND a.name = s.name
				JOIN artifact_versions av ON av.artifact_id = a.id AND av.version = dist_tags.version
				WHERE s.id = dist_tags.skill_id AND `+eligible+`)`); err != nil {
				return err
			}
			for _, id := range report.ScanDemoted {
				_, _ = tx.ExecContext(ctx, `INSERT INTO audit_log (action, namespace, name, version, actor, success, message, created_at) VALUES ('trust.migrate.scan_demoted', '', ?, '', ?, 1, 'passed scan without evidence reference demoted to pending', ?)`, id, actor, time.Now().UTC())
			}
		}
		var refs, eligibleCount, all int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM evidence_refs`).Scan(&refs); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_versions`).Scan(&all); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifact_versions av WHERE `+eligible).Scan(&eligibleCount); err != nil {
			return err
		}
		report.EvidenceRefs, report.VersionsEligible, report.VersionsNeedingWork = refs, eligibleCount, all-eligibleCount
		if dryRun {
			return nil
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return report, nil
}
