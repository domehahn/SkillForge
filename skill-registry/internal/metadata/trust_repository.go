package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/skillforge/skill-registry/internal/trust"
)

// ErrKeyExists is returned when a public key is already registered for a namespace.
var ErrKeyExists = errors.New("trusted key is already registered for this namespace")

// ErrStatusConflict is returned when a compare-and-swap status update finds the row changed concurrently.
var ErrStatusConflict = errors.New("status changed concurrently; retry")

// TrustedKey is a namespace-scoped public key an administrator registered as trusted.
type TrustedKey struct {
	ID           int64      `json:"id"`
	Namespace    string     `json:"namespace"`
	KeyID        string     `json:"key_id"`
	PublicKey    string     `json:"public_key"`
	Usage        string     `json:"usage"`
	Status       string     `json:"status"`
	Description  string     `json:"description,omitempty"`
	NotAfter     *time.Time `json:"not_after,omitempty"`
	CreatedBy    string     `json:"created_by"`
	CreatedAt    time.Time  `json:"created_at"`
	StatusReason string     `json:"status_reason,omitempty"`
	StatusBy     string     `json:"status_by,omitempty"`
	StatusAt     *time.Time `json:"status_at,omitempty"`
	ReplacedBy   string     `json:"replaced_by,omitempty"`
	// OverlapUntil is set when a key is retired by rotation: until then the retired key still
	// verifies NEW submissions (rollover window for CI that has not switched keys yet).
	OverlapUntil *time.Time `json:"overlap_until,omitempty"`
}

// VersionTrust is the server-derived verification record of an artifact version.
// Every field is written only by the verification code paths.
type VersionTrust struct {
	SignerKeyID         string     `json:"signer_key_id,omitempty"`
	SignatureVerifiedAt *time.Time `json:"signature_verified_at,omitempty"`
	SourceRepository    string     `json:"source_repository,omitempty"`
	SourceCommit        string     `json:"source_commit,omitempty"`
	Builder             string     `json:"builder,omitempty"`
	ScanSignerKeyID     string     `json:"scan_signer_key_id,omitempty"`
	ScanVerifiedAt      *time.Time `json:"scan_verified_at,omitempty"`
	ScanIssuedAt        *time.Time `json:"scan_issued_at,omitempty"`
	ScanExpiresAt       *time.Time `json:"scan_expires_at,omitempty"`
	ScanEvidenceDigest  string     `json:"scan_evidence_digest,omitempty"`
	// ScanEvidenceRef / ProvenanceRef are the digests ("sha256:...") of the immutable evidence
	// references the verifier accepted for this version. They are only written by the
	// verification code paths and are what consumers fetch via the digest-bound evidence endpoint.
	ScanEvidenceRef string `json:"scan_evidence_ref,omitempty"`
	ProvenanceRef   string `json:"provenance_ref,omitempty"`
	// ProvenanceRaw carries the exact provenance envelope bytes while a version is being created.
	ProvenanceRaw []byte `json:"-"`
}

func migrateServerVerifiedTrust(tx *sql.Tx) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS trusted_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			namespace TEXT NOT NULL,
			key_id TEXT NOT NULL,
			public_key TEXT NOT NULL,
			usage TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'active',
			description TEXT NOT NULL DEFAULT '',
			not_after DATETIME,
			created_by TEXT NOT NULL DEFAULT '',
			created_at DATETIME NOT NULL,
			status_reason TEXT NOT NULL DEFAULT '',
			status_by TEXT NOT NULL DEFAULT '',
			status_at DATETIME,
			replaced_by TEXT NOT NULL DEFAULT '',
			UNIQUE(namespace, key_id)
		)`,
		`CREATE TABLE IF NOT EXISTS version_trust (
			kind TEXT NOT NULL,
			namespace TEXT NOT NULL,
			name TEXT NOT NULL,
			version TEXT NOT NULL,
			signer_key_id TEXT NOT NULL DEFAULT '',
			signature_verified_at DATETIME,
			source_repository TEXT NOT NULL DEFAULT '',
			source_commit TEXT NOT NULL DEFAULT '',
			builder TEXT NOT NULL DEFAULT '',
			scan_key_id TEXT NOT NULL DEFAULT '',
			scan_verified_at DATETIME,
			scan_issued_at DATETIME,
			scan_expires_at DATETIME,
			scan_evidence_digest TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (kind, namespace, name, version)
		)`,
		`ALTER TABLE attestations ADD COLUMN verified INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE attestations ADD COLUMN signer_key_id TEXT NOT NULL DEFAULT ''`,
		// Legacy rows carried statuses a client could set freely. No server-side
		// verification record exists for them, so fail closed: they must be
		// re-verified with signed provenance/evidence before they count again.
		`UPDATE artifact_versions SET signature_status = 'unsigned' WHERE signature_status NOT IN ('unsigned', 'rejected')`,
		`UPDATE artifact_versions SET scan_status = 'pending' WHERE scan_status NOT IN ('pending', 'failed', 'rejected')`,
		`UPDATE skill_versions SET signature_status = 'unsigned' WHERE signature_status IS NULL OR signature_status NOT IN ('unsigned', 'rejected')`,
	}
	for _, stmt := range stmts {
		if _, err := tx.Exec(stmt); err != nil {
			if strings.Contains(err.Error(), "duplicate column name") || strings.Contains(err.Error(), "already exists") {
				continue
			}
			return fmt.Errorf("%s: %w", firstLine(stmt), err)
		}
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i > 0 {
		return s[:i]
	}
	return s
}

// ---- trusted keys ----

const trustedKeyColumns = `id, namespace, key_id, public_key, usage, status, description, not_after, created_by, created_at,
	status_reason, status_by, status_at, replaced_by, overlap_until`

func scanTrustedKey(row interface{ Scan(...interface{}) error }) (*TrustedKey, error) {
	var k TrustedKey
	var notAfter, statusAt, overlap sql.NullTime
	if err := row.Scan(&k.ID, &k.Namespace, &k.KeyID, &k.PublicKey, &k.Usage, &k.Status, &k.Description, &notAfter,
		&k.CreatedBy, &k.CreatedAt, &k.StatusReason, &k.StatusBy, &statusAt, &k.ReplacedBy, &overlap); err != nil {
		return nil, err
	}
	if overlap.Valid {
		t := overlap.Time.UTC()
		k.OverlapUntil = &t
	}
	if notAfter.Valid {
		t := notAfter.Time.UTC()
		k.NotAfter = &t
	}
	if statusAt.Valid {
		t := statusAt.Time.UTC()
		k.StatusAt = &t
	}
	return &k, nil
}

// CreateTrustedKey registers a key. A key id can be registered once per namespace, ever:
// revoked or retired keys are never revived.
func (r *Repository) CreateTrustedKey(ctx context.Context, k *TrustedKey) error {
	return createTrustedKey(ctx, r.db, k)
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
}

func createTrustedKey(ctx context.Context, db execer, k *TrustedKey) error {
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM trusted_keys WHERE namespace = ? AND key_id = ?`, k.Namespace, k.KeyID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return ErrKeyExists
	}
	k.CreatedAt = time.Now().UTC()
	k.Status = trust.KeyStatusActive
	var notAfter interface{}
	if k.NotAfter != nil {
		notAfter = k.NotAfter.UTC()
	}
	return db.QueryRowContext(ctx, `
		INSERT INTO trusted_keys (namespace, key_id, public_key, usage, status, description, not_after, created_by, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id
	`, k.Namespace, k.KeyID, k.PublicKey, k.Usage, k.Status, k.Description, notAfter, k.CreatedBy, k.CreatedAt).Scan(&k.ID)
}

func (r *Repository) GetTrustedKey(ctx context.Context, namespace, keyID string) (*TrustedKey, error) {
	k, err := scanTrustedKey(r.db.QueryRowContext(ctx, `SELECT `+trustedKeyColumns+` FROM trusted_keys WHERE namespace = ? AND key_id = ?`, namespace, keyID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return k, err
}

func (r *Repository) ListTrustedKeys(ctx context.Context, namespace string) ([]TrustedKey, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT `+trustedKeyColumns+` FROM trusted_keys WHERE namespace = ? ORDER BY id`, namespace)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := []TrustedKey{}
	for rows.Next() {
		k, err := scanTrustedKey(rows)
		if err != nil {
			return nil, err
		}
		keys = append(keys, *k)
	}
	return keys, rows.Err()
}

// RevocationImpact reports what a key status change affected.
type RevocationImpact struct {
	SignaturesRejected int64 `json:"signatures_rejected"`
	ScansRejected      int64 `json:"scans_rejected"`
}

// retryBusy re-runs a whole transaction when SQLite reports contention. A
// read-then-write transaction cannot be upgraded after another connection
// committed (SQLITE_BUSY_SNAPSHOT ignores busy_timeout), and the registry
// writes token last-used timestamps concurrently; the transaction is rolled
// back by fn, so a retry is safe.
func retryBusy(fn func() error) error {
	var err error
	for i := 0; i < 10; i++ {
		if err = fn(); err == nil || !isBusy(err) {
			return err
		}
		time.Sleep(time.Duration(10*(i+1)) * time.Millisecond)
	}
	return err
}

func isBusy(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "database is locked") || strings.Contains(msg, "database table is locked") || strings.Contains(msg, "SQLITE_BUSY")
}

// TransitionTrustedKey moves a key through the key state machine in one transaction.
// Revoking additionally rejects every verification the key produced.
func (r *Repository) TransitionTrustedKey(ctx context.Context, namespace, keyID, to, reason, actor, replacedBy string) (*RevocationImpact, error) {
	var impact *RevocationImpact
	err := retryBusy(func() error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if impact, err = transitionKeyTx(ctx, tx, namespace, keyID, to, reason, actor, replacedBy); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}
	return impact, nil
}

func transitionKeyTx(ctx context.Context, tx *sql.Tx, namespace, keyID, to, reason, actor, replacedBy string) (*RevocationImpact, error) {
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM trusted_keys WHERE namespace = ? AND key_id = ?`, namespace, keyID).Scan(&cur); err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("trusted key not found")
		}
		return nil, err
	}
	if err := trust.CheckKeyTransition(cur, to); err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE trusted_keys SET status = ?, status_reason = ?, status_by = ?, status_at = ?, replaced_by = ?
		WHERE namespace = ? AND key_id = ? AND status = ?`, to, reason, actor, time.Now().UTC(), replacedBy, namespace, keyID, cur)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrStatusConflict
	}
	impact := &RevocationImpact{}
	if to != trust.KeyStatusRevoked {
		return impact, nil
	}
	// Cascade: everything this key vouched for stops counting.
	sigRows, err := tx.QueryContext(ctx, `SELECT kind, name, version FROM version_trust WHERE namespace = ? AND signer_key_id = ?`, namespace, keyID)
	if err != nil {
		return nil, err
	}
	type vref struct{ kind, name, version string }
	var sigs, scans []vref
	for sigRows.Next() {
		var v vref
		if err := sigRows.Scan(&v.kind, &v.name, &v.version); err != nil {
			sigRows.Close()
			return nil, err
		}
		sigs = append(sigs, v)
	}
	sigRows.Close()
	scanRows, err := tx.QueryContext(ctx, `SELECT kind, name, version FROM version_trust WHERE namespace = ? AND scan_key_id = ?`, namespace, keyID)
	if err != nil {
		return nil, err
	}
	for scanRows.Next() {
		var v vref
		if err := scanRows.Scan(&v.kind, &v.name, &v.version); err != nil {
			scanRows.Close()
			return nil, err
		}
		scans = append(scans, v)
	}
	scanRows.Close()
	// Evidence this key signed is no longer served to consumers. The envelope stays untouched. Only accepted references move: a superseded one is
	// already terminal (it is never served, and the store refuses to change a non-accepted state), so including it aborted the whole revocation
	// for any key that had signed evidence that was later superseded.
	if _, err := tx.ExecContext(ctx, `UPDATE evidence_refs SET status = 'revoked', status_reason = ? WHERE namespace = ? AND signer_key_id = ? AND status = 'accepted'`,
		"signing key revoked: "+reason, namespace, keyID); err != nil {
		return nil, err
	}
	for _, v := range sigs {
		res, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET signature_status = 'rejected' WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND signature_status = 'verified'`, v.kind, namespace, v.name, v.version)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		impact.SignaturesRejected += n
		if v.kind == "skill" {
			if _, err := tx.ExecContext(ctx, `UPDATE skill_versions SET signature_status = 'rejected' WHERE namespace = ? AND name = ? AND version = ? AND signature_status = 'verified'`, namespace, v.name, v.version); err != nil {
				return nil, err
			}
		}
	}
	for _, v := range scans {
		res, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET scan_status = 'rejected' WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND scan_status = 'passed'`, v.kind, namespace, v.name, v.version)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		impact.ScansRejected += n
	}
	return impact, nil
}

// RotateTrustedKey registers the replacement and retires the old key atomically. A non-nil
// overlapUntil keeps the retired key usable for NEW submissions until then (never past its own
// not_after); verifications that already happened are unaffected either way.
func (r *Repository) RotateTrustedKey(ctx context.Context, namespace, oldKeyID string, replacement *TrustedKey, actor string, overlapUntil *time.Time) error {
	return retryBusy(func() error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := createTrustedKey(ctx, tx, replacement); err != nil {
			return err
		}
		if _, err := transitionKeyTx(ctx, tx, namespace, oldKeyID, trust.KeyStatusRetired, "rotated", actor, replacement.KeyID); err != nil {
			return err
		}
		if overlapUntil != nil {
			until := overlapUntil.UTC()
			var notAfter sql.NullTime
			if err := tx.QueryRowContext(ctx, `SELECT not_after FROM trusted_keys WHERE namespace = ? AND key_id = ?`, namespace, oldKeyID).Scan(&notAfter); err != nil {
				return err
			}
			if notAfter.Valid && notAfter.Time.Before(until) {
				until = notAfter.Time.UTC()
			}
			if _, err := tx.ExecContext(ctx, `UPDATE trusted_keys SET overlap_until = ? WHERE namespace = ? AND key_id = ?`, until, namespace, oldKeyID); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
}

// ---- version trust ----

func (r *Repository) GetVersionTrust(ctx context.Context, kind, namespace, name, version string) (*VersionTrust, error) {
	var t VersionTrust
	var sigAt, scanAt, issued, expires sql.NullTime
	err := r.db.QueryRowContext(ctx, `
		SELECT signer_key_id, signature_verified_at, source_repository, source_commit, builder,
			scan_key_id, scan_verified_at, scan_issued_at, scan_expires_at, scan_evidence_digest,
			scan_evidence_ref, provenance_ref
		FROM version_trust WHERE kind = ? AND namespace = ? AND name = ? AND version = ?
	`, kind, namespace, name, version).Scan(&t.SignerKeyID, &sigAt, &t.SourceRepository, &t.SourceCommit, &t.Builder,
		&t.ScanSignerKeyID, &scanAt, &issued, &expires, &t.ScanEvidenceDigest, &t.ScanEvidenceRef, &t.ProvenanceRef)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	utc := func(n sql.NullTime) *time.Time {
		if !n.Valid {
			return nil
		}
		v := n.Time.UTC()
		return &v
	}
	t.SignatureVerifiedAt, t.ScanVerifiedAt, t.ScanIssuedAt, t.ScanExpiresAt = utc(sigAt), utc(scanAt), utc(issued), utc(expires)
	return &t, nil
}

func upsertProvenanceTrust(ctx context.Context, db execer, kind, namespace, name, version string, res *trust.ProvenanceResult, at time.Time) error {
	_, err := db.ExecContext(ctx, `
		INSERT INTO version_trust (kind, namespace, name, version, signer_key_id, signature_verified_at, source_repository, source_commit, builder)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, namespace, name, version) DO UPDATE SET signer_key_id = excluded.signer_key_id,
			signature_verified_at = excluded.signature_verified_at, source_repository = excluded.source_repository,
			source_commit = excluded.source_commit, builder = excluded.builder
	`, kind, namespace, name, version, res.KeyID, at.UTC(), res.SourceRepository, res.SourceCommit, res.Builder)
	return err
}

// ApplyProvenance records a successful signature verification for an existing version.
// It is the only place that moves signature_status to "verified" after creation.
func (r *Repository) ApplyProvenance(ctx context.Context, kind, namespace, name, version string, res *trust.ProvenanceResult, at time.Time, raw []byte, actor string) error {
	return retryBusy(func() error { return r.applyProvenance(ctx, kind, namespace, name, version, res, at, raw, actor) })
}

func (r *Repository) applyProvenance(ctx context.Context, kind, namespace, name, version string, res *trust.ProvenanceResult, at time.Time, raw []byte, actor string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT signature_status FROM artifact_versions WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		kind, namespace, name, version).Scan(&cur); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("artifact version not found")
		}
		return err
	}
	if err := trust.CheckSignatureTransition(cur, trust.SigVerified); err != nil {
		return err
	}
	out, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET signature_status = 'verified'
		WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND signature_status = ?`, kind, namespace, name, version, cur)
	if err != nil {
		return err
	}
	if n, _ := out.RowsAffected(); n != 1 {
		return ErrStatusConflict
	}
	if kind == "skill" {
		if _, err := tx.ExecContext(ctx, `UPDATE skill_versions SET signature_status = 'verified'
			WHERE namespace = ? AND name = ? AND version = ? AND signature_status = 'unsigned'`, namespace, name, version); err != nil {
			return err
		}
	}
	if err := upsertProvenanceTrust(ctx, tx, kind, namespace, name, version, res, at); err != nil {
		return err
	}
	var digest string
	if err := tx.QueryRowContext(ctx, `SELECT digest_sha256 FROM artifact_versions WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		kind, namespace, name, version).Scan(&digest); err != nil {
		return err
	}
	if err := storeProvenanceRef(ctx, tx, kind, namespace, name, version, digest, res.KeyID, raw, at, actor); err != nil {
		return err
	}
	return tx.Commit()
}

// ApplyScanEvidence records the scan status derived from verified evidence.
// Transitions follow the scan state machine; a refresh of "passed" needs strictly newer evidence.
//
// The accepted envelope is stored as a new immutable evidence reference in the same transaction and
// the version record is pointed at it; the previously accepted reference (if any) is marked superseded
// but never modified or deleted.
func (r *Repository) ApplyScanEvidence(ctx context.Context, kind, namespace, name, version string, res *trust.EvidenceResult, at time.Time, raw []byte, actor string) error {
	return retryBusy(func() error { return r.applyScanEvidence(ctx, kind, namespace, name, version, res, at, raw, actor) })
}

func (r *Repository) applyScanEvidence(ctx context.Context, kind, namespace, name, version string, res *trust.EvidenceResult, at time.Time, raw []byte, actor string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var cur string
	if err := tx.QueryRowContext(ctx, `SELECT scan_status FROM artifact_versions WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		kind, namespace, name, version).Scan(&cur); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("artifact version not found")
		}
		return err
	}
	if err := trust.CheckScanTransition(cur, res.ScanStatus); err != nil {
		return err
	}
	if cur == trust.ScanPassed && res.ScanStatus == trust.ScanPassed {
		var prev sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT scan_issued_at FROM version_trust WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
			kind, namespace, name, version).Scan(&prev); err != nil && err != sql.ErrNoRows {
			return err
		}
		if prev.Valid && !res.IssuedAt.After(prev.Time) {
			return fmt.Errorf("scan evidence is not newer than the evidence already recorded")
		}
	}
	out, err := tx.ExecContext(ctx, `UPDATE artifact_versions SET scan_status = ?
		WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND scan_status = ?`, res.ScanStatus, kind, namespace, name, version, cur)
	if err != nil {
		return err
	}
	if n, _ := out.RowsAffected(); n != 1 {
		return ErrStatusConflict
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO version_trust (kind, namespace, name, version, scan_key_id, scan_verified_at, scan_issued_at, scan_expires_at, scan_evidence_digest)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(kind, namespace, name, version) DO UPDATE SET scan_key_id = excluded.scan_key_id,
			scan_verified_at = excluded.scan_verified_at, scan_issued_at = excluded.scan_issued_at,
			scan_expires_at = excluded.scan_expires_at, scan_evidence_digest = excluded.scan_evidence_digest
	`, kind, namespace, name, version, res.KeyID, at.UTC(), res.IssuedAt.UTC(), res.ExpiresAt.UTC(), res.EvidenceDigest); err != nil {
		return err
	}
	var versionDigest, prevRef string
	if err := tx.QueryRowContext(ctx, `SELECT digest_sha256 FROM artifact_versions WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		kind, namespace, name, version).Scan(&versionDigest); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `SELECT scan_evidence_ref FROM version_trust WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		kind, namespace, name, version).Scan(&prevRef); err != nil {
		return err
	}
	ref, _, err := insertEvidenceRef(ctx, tx, &EvidenceRef{Kind: kind, Namespace: namespace, Name: name, Version: version, Type: EvidenceTypeScan,
		PayloadType: trust.PayloadTypeEvidenceV1, SubjectDigest: versionDigest, SignerKeyID: res.KeyID, AcceptedAt: at, AcceptedBy: actor, Envelope: raw})
	if err != nil {
		return err
	}
	if prevRef != "" && prevRef != ref.Digest {
		if _, err := tx.ExecContext(ctx, `UPDATE evidence_refs SET status = 'superseded', status_reason = ?
			WHERE kind = ? AND namespace = ? AND name = ? AND version = ? AND digest = ? AND status = 'accepted'`,
			"superseded by "+ref.Digest, kind, namespace, name, version, prevRef); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE version_trust SET scan_evidence_ref = ? WHERE kind = ? AND namespace = ? AND name = ? AND version = ?`,
		ref.Digest, kind, namespace, name, version); err != nil {
		return err
	}
	return tx.Commit()
}
