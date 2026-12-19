package metadata

import "context"

// WithdrawnVersion is a stored version that must not be admitted anywhere: it is yanked, its signature was rejected (signer revoked), or its
// scan evidence failed or was rejected. The revocation relay propagates exactly this set to the admission gate (ADP-E06).
type WithdrawnVersion struct {
	Kind, Namespace, Name, Version string
	DigestSHA256                   string // lowercase hex, no prefix
	Reason                         string
}

// ListWithdrawnVersions lists every withdrawn version of both version tables (skill_versions and artifact_versions), ordered for a stable relay.
func (r *Repository) ListWithdrawnVersions(ctx context.Context) ([]WithdrawnVersion, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT 'skill', namespace, name, version, digest_sha256,
			CASE WHEN COALESCE(yanked, 0) = 1 THEN 'yanked' ELSE 'signature rejected' END
		FROM skill_versions WHERE COALESCE(yanked, 0) = 1 OR signature_status = 'rejected'
		UNION
		SELECT kind, namespace, name, version, digest_sha256,
			CASE WHEN signature_status = 'rejected' THEN 'signature rejected' WHEN scan_status = 'rejected' THEN 'scan evidence rejected' ELSE 'scan failed' END
		FROM artifact_versions WHERE signature_status = 'rejected' OR scan_status IN ('failed', 'rejected')
		ORDER BY 5, 1, 2, 3, 4`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WithdrawnVersion
	for rows.Next() {
		var w WithdrawnVersion
		if err := rows.Scan(&w.Kind, &w.Namespace, &w.Name, &w.Version, &w.DigestSHA256, &w.Reason); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
