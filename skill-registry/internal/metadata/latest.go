package metadata

import (
	"context"
	"database/sql"

	"github.com/domehahn/sklib/spec"
)

// HighestStable is the highest stable SemVer among versions by SemVer 2.0.0 precedence, or "" if there is none. The "latest" hint and the
// "latest" dist-tag never name a pre-release: a pre-release is reached only by its exact version or by a tag that a publisher set on purpose.
func HighestStable(versions []string) string {
	latest := ""
	for _, v := range versions {
		if !spec.IsStableSemVer(v) {
			continue
		}
		if cmp, err := spec.CompareVersionsSafe(v, latest); latest == "" || (err == nil && cmp > 0) {
			latest = v
		}
	}
	return latest
}

func queryStrings(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
